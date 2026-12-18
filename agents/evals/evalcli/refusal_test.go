/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
	"chainguard.dev/driftlessaf/agents/evals/experiment/refusal"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
	"chainguard.dev/driftlessaf/agents/executor/retry"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
)

// refusalRequest is a minimal Bindable with a fixed prompt.
type refusalRequest struct{}

func (refusalRequest) Bind(p *promptbuilder.Prompt) (*promptbuilder.Prompt, error) {
	return p, nil
}

type refusalResponse struct {
	Answer string `json:"answer"`
}

// writeSSE writes one streamed Anthropic Messages response.
func writeSSE(w http.ResponseWriter, events []string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range events {
		var typed struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal([]byte(event), &typed)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typed.Type, event)
	}
}

// A classifier decline is an HTTP 200 whose message_delta carries stop_reason
// "refusal" and a stop_details category. Driven through the real Claude
// executor, it must reach the summary as a no-refusal score of 0 that names
// the category, next to a no-errors failure, while an answered case scores 1.
func TestRunScoresRefusalFromClaudeResponse(t *testing.T) {
	t.Parallel()

	refused := []string{
		`{"type":"message_start","message":{"id":"msg_refused","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"matched a cyber policy pattern"}},"usage":{"output_tokens":0}}`,
		`{"type":"message_stop"}`,
	}
	answered := []string{
		`{"type":"message_start","message":{"id":"msg_answered","type":"message","role":"assistant","content":[],"model":"claude-opus-5-5","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"answer\":\"42\"}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		`{"type":"message_stop"}`,
	}
	// Cases run one at a time, and a refusal ends its run after one request,
	// so the first request belongs to the refused case.
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			writeSSE(w, refused)
			return
		}
		writeSSE(w, answered)
	}))
	t.Cleanup(server.Close)

	prompt, err := promptbuilder.NewPrompt("Answer the question.")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	executor, err := claudeexecutor.New[refusalRequest, refusalResponse](
		anthropic.NewClient(
			option.WithoutEnvironmentDefaults(),
			option.WithAPIKey("test-token"),
			option.WithBaseURL(server.URL),
			option.WithMaxRetries(0),
			option.WithHTTPClient(server.Client()),
		),
		prompt,
		claudeexecutor.WithRetryConfig[refusalRequest, refusalResponse](retry.RetryConfig{BaseBackoff: time.Microsecond, MaxBackoff: time.Microsecond}),
		claudeexecutor.WithMaxTurns[refusalRequest, refusalResponse](2),
	)
	if err != nil {
		t.Fatalf("claudeexecutor.New: %v", err)
	}

	const experimentName = "refusal-test"
	refusedInput, answeredInput := "refused", "answered"
	store := &experiment.TraceStore[refusalResponse]{}
	dir := t.TempDir()
	err = Run(t.Context(), RunConfig[*string, refusalResponse]{
		ExperimentName: experimentName,
		Backend:        "file",
		OutputDir:      dir,
		Cases: []experiment.Case[*string, refusalResponse]{
			{Name: refusedInput, Input: &refusedInput},
			{Name: answeredInput, Input: &answeredInput},
		},
		Task: func(ctx context.Context, input *string) (refusalResponse, error) {
			ctx = experiment.PrepareCaseContext(ctx, experimentName, *input, store, input)
			// Hide the typed error from the task result, so the score can only
			// come from the trace the executor recorded.
			out, err := executor.Execute(ctx, refusalRequest{}, nil)
			if err != nil {
				return out, errors.New("agent failed")
			}
			return out, nil
		},
		Scorers: []experiment.Scorer[*string, refusalResponse]{
			experiment.FromCallback[*string]("no-errors", evals.NoErrors[refusalResponse](), store),
		},
		Info: &RunInfo[refusalResponse]{Store: store},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	paths, err := filepath.Glob(filepath.Join(dir, "eval-results-*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("summaries in %s: got = %v (err %v), want exactly one", dir, paths, err)
	}
	summary, err := filesink.ReadSummary(paths[0])
	if err != nil {
		t.Fatalf("ReadSummary: %v", err)
	}

	got := make(map[string]map[string]float64, len(summary.Cases))
	for _, c := range summary.Cases {
		got[c.Name] = c.Scores
	}
	want := map[string]map[string]float64{
		refusedInput:  {refusal.NoRefusalName: 0, "no-errors": 0},
		answeredInput: {refusal.NoRefusalName: 1, "no-errors": 1},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("scores (-want, +got):\n%s", diff)
	}
	if got, want := summary.Comments[refusedInput][refusal.NoRefusalName], "refusal category=cyber: matched a cyber policy pattern"; got != want {
		t.Errorf("refused comment: got = %q, want = %q", got, want)
	}
}

// A CLI that registers its own no-refusal scorer keeps it, and Run adds no
// second one.
func TestWithNoRefusalKeepsRegisteredScorer(t *testing.T) {
	t.Parallel()

	own := funcScorer{name: refusal.NoRefusalName, value: 1}
	other := funcScorer{name: "quality", value: 1}
	if got := withNoRefusal([]experiment.Scorer[string, string]{other, own}, nil); len(got) != 2 {
		t.Errorf("scorers: got = %d, want = 2", len(got))
	}

	registered := make([]experiment.Scorer[string, string], 1, 4)
	registered[0] = other
	got := withNoRefusal(registered, &RunInfo[string]{Store: &experiment.TraceStore[string]{}})
	if len(got) != 2 || got[1].Name() != refusal.NoRefusalName {
		t.Fatalf("scorers: got = %v, want quality then %s", got, refusal.NoRefusalName)
	}
	if registered[:2][1] != nil {
		t.Error("withNoRefusal wrote into the caller's backing array")
	}
}
