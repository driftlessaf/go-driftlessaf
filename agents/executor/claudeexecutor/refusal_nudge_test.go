/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package claudeexecutor_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall/claudetool"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// refusalTurn is the SSE event sequence for a turn Anthropic's safety
// classifier refused: message_start carries stop_reason null as usual, but
// message_delta reports stop_reason "refusal" with stop_details naming the
// policy category, and content is empty throughout.
var refusalTurn = []string{
	`{"type":"message_start","message":{"id":"msg_01","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
	`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"matched a cyber policy pattern"}},"usage":{"output_tokens":0}}`,
	`{"type":"message_stop"}`,
}

// answerTurn is a normal final answer the fallback JSON parser accepts.
var answerTurn = []string{
	`{"type":"message_start","message":{"id":"msg_02","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5","stop_reason":null,"usage":{"input_tokens":20,"output_tokens":5}}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"answer\":\"42\"}"}}`,
	`{"type":"content_block_stop","index":0}`,
	`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
	`{"type":"message_stop"}`,
}

func newExecTestClient(t *testing.T, turnsByRequest func(n int) []string) (anthropic.Client, func() [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var requests [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, body)
		n := len(requests)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseBody(t, turnsByRequest(n)))
	}))
	t.Cleanup(srv.Close)

	client := anthropic.NewClient(
		option.WithBaseURL(srv.URL),
		option.WithAPIKey("test"),
		option.WithMaxRetries(0),
	)
	return client, func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return requests
	}
}

// TestRefusalWithoutNudgeFailsImmediately pins the default (WithRefusalNudge
// not set): a refused turn fails the run on the first refusal, and the error
// is a *claudeexecutor.RefusalError carrying Anthropic's category — not the
// generic "no content in Claude's response" string a refusal used to produce
// indistinguishably from any other empty completion.
func TestRefusalWithoutNudgeFailsImmediately(t *testing.T) {
	client, requests := newExecTestClient(t, func(int) []string { return refusalTurn })

	prompt, err := promptbuilder.NewPrompt("hello")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	exec, err := claudeexecutor.New[errCapRequest, errCapResponse](
		client,
		prompt,
		claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		claudeexecutor.WithMaxTurns[errCapRequest, errCapResponse](3),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, execErr := exec.Execute(t.Context(), errCapRequest{}, nil)
	if execErr == nil {
		t.Fatal("Execute: got nil error, want a RefusalError")
	}
	refErr, ok := errors.AsType[*claudeexecutor.RefusalError](execErr)
	if !ok {
		t.Fatalf("Execute error: got %v (%T), want *claudeexecutor.RefusalError", execErr, execErr)
	}
	if got, want := refErr.Category, "cyber"; got != want {
		t.Errorf("RefusalError.Category: got = %q, want = %q", got, want)
	}
	if refErr.Explanation == "" {
		t.Error("RefusalError.Explanation: got empty, want Anthropic's explanation text preserved")
	}

	if got := len(requests()); got != 1 {
		t.Errorf("HTTP requests: got = %d, want = 1 (no retry without WithRefusalNudge)", got)
	}
}

// TestRefusalNudgeRetriesThenSucceeds pins the WithRefusalNudge recovery
// path: a refused first turn is retried with a nudge instead of failing the
// run, and a normal second turn then completes it. It also pins the request
// shape sent on retry: a placeholder assistant turn (never message.ToParam()
// on an empty-content message, which is itself an invalid request) followed
// by a user-role nudge naming the category — preserving the API's required
// role alternation.
func TestRefusalNudgeRetriesThenSucceeds(t *testing.T) {
	client, requests := newExecTestClient(t, func(n int) []string {
		if n == 1 {
			return refusalTurn
		}
		return answerTurn
	})

	prompt, err := promptbuilder.NewPrompt("hello")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	exec, err := claudeexecutor.New[errCapRequest, errCapResponse](
		client,
		prompt,
		claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		claudeexecutor.WithMaxTurns[errCapRequest, errCapResponse](3),
		claudeexecutor.WithRefusalNudge[errCapRequest, errCapResponse](1),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	tracer := &recordingTracer{}
	resp, execErr := exec.Execute(agenttrace.WithTracer[errCapResponse](t.Context(), tracer), errCapRequest{}, nil)
	if execErr != nil {
		t.Fatalf("Execute: %v", execErr)
	}
	if got, want := resp.Answer, "42"; got != want {
		t.Errorf("answer: got = %q, want = %q", got, want)
	}

	reqs := requests()
	if got := len(reqs); got != 2 {
		t.Fatalf("HTTP requests: got = %d, want = 2 (one refusal, one retry)", got)
	}

	// The refusal the nudge recovered from stays on its turn, which did not
	// fail, so the trace still counts it.
	if len(tracer.traces) != 1 || len(tracer.traces[0].Turns) != 2 {
		t.Fatalf("trace turns: got %d traces, want one with 2 turns", len(tracer.traces))
	}
	refused := tracer.traces[0].Turns[0]
	if refused.Failed || len(refused.Errors) != 1 || !strings.Contains(refused.Errors[0], "category: cyber") || !strings.Contains(refused.Errors[0], "retried with a nudge") {
		t.Errorf("the refused turn: got failed = %t, errors = %q, want the refusal and its nudge recorded on a turn that did not fail", refused.Failed, refused.Errors)
	}

	msgs := requestMessages(t, reqs[1])
	if len(msgs) < 3 {
		t.Fatalf("second request messages: got = %d, want >= 3 (initial user, placeholder assistant, nudge user)", len(msgs))
	}
	// Roles must strictly alternate; verify the two turns the retry appended.
	placeholder := msgs[len(msgs)-2]
	nudge := msgs[len(msgs)-1]
	if placeholder.Role != "assistant" {
		t.Errorf("second-to-last message role: got = %q, want = %q", placeholder.Role, "assistant")
	}
	if nudge.Role != "user" {
		t.Errorf("last message role: got = %q, want = %q", nudge.Role, "user")
	}
	var nudgeText string
	for _, cb := range nudge.Content {
		if cb.Type == "text" {
			nudgeText = cb.Text
		}
	}
	if !strings.Contains(nudgeText, "cyber") {
		t.Errorf("nudge text: got = %q, want it to name the refusal category %q", nudgeText, "cyber")
	}
	if strings.Contains(nudgeText, "matched a cyber policy pattern") {
		t.Error("nudge text echoes Anthropic's explanation verbatim; it must not surface classifier-triggering detail back into the conversation")
	}
}

// TestRefusalOnFinalTurnReturnsTypedError pins the interaction between the
// nudge and the turn budget: a refusal on the conversation's final turn must
// fail as a *RefusalError, not schedule a retry the loop has no turn left to
// send — which would surface as the generic "exceeded maximum conversation
// turns" error and lose the typed-error guarantee.
func TestRefusalOnFinalTurnReturnsTypedError(t *testing.T) {
	client, requests := newExecTestClient(t, func(int) []string { return refusalTurn })

	prompt, err := promptbuilder.NewPrompt("hello")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	exec, err := claudeexecutor.New[errCapRequest, errCapResponse](
		client,
		prompt,
		claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		claudeexecutor.WithMaxTurns[errCapRequest, errCapResponse](1),
		claudeexecutor.WithRefusalNudge[errCapRequest, errCapResponse](1),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, execErr := exec.Execute(t.Context(), errCapRequest{}, nil)
	if execErr == nil {
		t.Fatal("Execute: got nil error, want a RefusalError")
	}
	refErr, ok := errors.AsType[*claudeexecutor.RefusalError](execErr)
	if !ok {
		t.Fatalf("Execute error: got %v (%T), want *claudeexecutor.RefusalError", execErr, execErr)
	}
	if got, want := refErr.Category, "cyber"; got != want {
		t.Errorf("RefusalError.Category: got = %q, want = %q", got, want)
	}

	// No retry can be scheduled with zero turns remaining, so exactly one
	// request reaches the API.
	if got := len(requests()); got != 1 {
		t.Errorf("HTTP requests: got = %d, want = 1 (no retry on the final turn)", got)
	}
}

// lookupTurn is a turn that calls the lookup tool: a turn that completes
// without a refusal, between refusals.
func lookupTurn(n int) []string {
	return []string{
		fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_%d","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":1}}}`, n),
		fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_%d","name":"lookup","input":{}}}`, n),
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
		`{"type":"message_stop"}`,
	}
}

// TestRefusalNudgeCountsConsecutiveRefusals pins that the nudge bound is
// over refusals in a row, not over the conversation: a long run that is
// refused now and then, and recovers each time, keeps going, while refusals
// the nudge does not clear still exhaust the bound. A cumulative count ended
// a healthy conversation on an unlucky nth refusal hours in.
func TestRefusalNudgeCountsConsecutiveRefusals(t *testing.T) {
	for _, tc := range []struct {
		name         string
		turns        []string // r: refused, l: lookup tool call, a: final answer
		wantAnswer   bool
		wantRequests int
	}{
		{name: "recovered refusals do not accumulate", turns: []string{"r", "l", "r", "l", "r", "a"}, wantAnswer: true, wantRequests: 6},
		{name: "refusals in a row exhaust the bound", turns: []string{"r", "l", "r", "r"}, wantRequests: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := newExecTestClient(t, func(n int) []string {
				if n > len(tc.turns) {
					t.Errorf("request %d: the script has %d turns", n, len(tc.turns))
					return answerTurn
				}
				switch tc.turns[n-1] {
				case "r":
					return refusalTurn
				case "l":
					return lookupTurn(n)
				default:
					return answerTurn
				}
			})
			prompt, err := promptbuilder.NewPrompt("hello")
			if err != nil {
				t.Fatalf("NewPrompt: %v", err)
			}
			exec, err := claudeexecutor.New[errCapRequest, errCapResponse](
				client,
				prompt,
				claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
				claudeexecutor.WithMaxTurns[errCapRequest, errCapResponse](10),
				claudeexecutor.WithRefusalNudge[errCapRequest, errCapResponse](1),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			resp, execErr := exec.Execute(t.Context(), errCapRequest{}, map[string]claudetool.Metadata[errCapResponse]{
				"lookup": {
					Definition: anthropic.ToolParam{Name: "lookup", InputSchema: anthropic.ToolInputSchemaParam{Type: "object"}},
					Handler: func(context.Context, anthropic.ToolUseBlock, *agenttrace.Trace[errCapResponse], *errCapResponse) map[string]any {
						return map[string]any{"result": "synthetic evidence"}
					},
				},
			})
			if tc.wantAnswer {
				if execErr != nil || resp.Answer != "42" {
					t.Fatalf("Execute: resp = %+v, err = %v, want the answer after three recovered refusals", resp, execErr)
				}
			} else {
				if _, ok := errors.AsType[*claudeexecutor.RefusalError](execErr); !ok {
					t.Fatalf("Execute error: got %v (%T), want *claudeexecutor.RefusalError", execErr, execErr)
				}
			}
			if got := len(requests()); got != tc.wantRequests {
				t.Errorf("HTTP requests: got = %d, want = %d", got, tc.wantRequests)
			}
		})
	}
}
