/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package judge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/effort"
	agentexecutor "chainguard.dev/driftlessaf/agents/executor"
	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/executor/retry"
	"chainguard.dev/driftlessaf/agents/metaagent"
	"chainguard.dev/driftlessaf/agents/modelrouter"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-cmp/cmp"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

const (
	openAILogicalModel  = "gpt-6.1-terra"
	openAIProviderModel = "openai-deployment-7"
)

// openAIJudgeRequest is the part of a Chat Completions or Responses request
// the tests inspect. A pointer field is nil when the request omits it.
type openAIJudgeRequest struct {
	Model string `json:"model"`

	// Chat Completions fields.
	MaxCompletionTokens *int64               `json:"max_completion_tokens"`
	MaxTokens           *int64               `json:"max_tokens"`
	Temperature         *float64             `json:"temperature"`
	ReasoningEffort     *string              `json:"reasoning_effort"`
	Messages            []openAIJudgeMessage `json:"messages"`

	// Responses fields.
	Instructions    string                `json:"instructions"`
	Input           []openAIJudgeMessage  `json:"input"`
	MaxOutputTokens *int64                `json:"max_output_tokens"`
	Reasoning       *openAIJudgeReasoning `json:"reasoning"`

	Tools []openAIJudgeTool `json:"tools"`
}

// openAIJudgeMessage is a Chat Completions message or a Responses input item.
type openAIJudgeMessage struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	// Output is the result a Responses function_call_output item carries.
	Output json.RawMessage `json:"output"`
}

type openAIJudgeReasoning struct {
	Effort string `json:"effort"`
}

// openAIJudgeTool is a tool definition. Chat Completions nests the name and
// parameters under function; Responses carries them at the top level.
type openAIJudgeTool struct {
	Name       string         `json:"name"`
	Parameters map[string]any `json:"parameters"`
	Function   struct {
		Name       string         `json:"name"`
		Parameters map[string]any `json:"parameters"`
	} `json:"function"`
}

// definition returns the tool's name and parameters on either protocol.
func (tool openAIJudgeTool) definition() (string, map[string]any) {
	if tool.Function.Name != "" {
		return tool.Function.Name, tool.Function.Parameters
	}
	return tool.Name, tool.Parameters
}

// text returns the concatenated string content of the messages and input
// items with role.
func (r openAIJudgeRequest) text(role string) string {
	var sb strings.Builder
	for _, message := range slices.Concat(r.Messages, r.Input) {
		var content string
		if message.Role == role && json.Unmarshal(message.Content, &content) == nil {
			sb.WriteString(content)
		}
	}
	return sb.String()
}

// system returns the system prompt: the Chat Completions system messages or
// the Responses instructions.
func (r openAIJudgeRequest) system() string {
	return r.Instructions + r.text("system")
}

// toolResults returns what the request sends back for earlier tool calls:
// Chat Completions tool messages and Responses function_call_output items.
func (r openAIJudgeRequest) toolResults() string {
	var sb strings.Builder
	for _, message := range slices.Concat(r.Messages, r.Input) {
		var result string
		switch {
		case message.Role == "tool":
			_ = json.Unmarshal(message.Content, &result)
		case message.Type == "function_call_output":
			_ = json.Unmarshal(message.Output, &result)
		}
		sb.WriteString(result)
	}
	return sb.String()
}

// openAIReply writes the answer to request n, counted from 1.
type openAIReply func(w http.ResponseWriter, n int)

// openAIJudgeServer stands in for an OpenAI endpoint. It answers request n
// with replies[n-1], repeating the last reply once they run out, and records
// every request it decodes.
type openAIJudgeServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []openAIJudgeRequest
}

func newOpenAIJudgeServer(t *testing.T, replies ...openAIReply) *openAIJudgeServer {
	t.Helper()
	s := &openAIJudgeServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request openAIJudgeRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decoding request body: %v", err)
		}
		s.mu.Lock()
		s.requests = append(s.requests, request)
		n := len(s.requests)
		s.mu.Unlock()
		if len(replies) == 0 {
			t.Errorf("provider request %d sent, want none", n)
			http.Error(w, "no reply", http.StatusInternalServerError)
			return
		}
		replies[min(n, len(replies))-1](w, n)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *openAIJudgeServer) recorded() []openAIJudgeRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// openAIToolCallReply answers a Chat Completions request with a
// submit_result call carrying arguments.
func openAIToolCallReply(arguments string) openAIReply {
	return func(w http.ResponseWriter, _ int) {
		writeOpenAICompletion(w, map[string]any{
			"role": "assistant",
			"tool_calls": []map[string]any{{
				"id":       "call_judge",
				"type":     "function",
				"function": map[string]any{"name": submitToolName, "arguments": arguments},
			}},
		}, "tool_calls")
	}
}

// openAITextReply answers a Chat Completions request with assistant text
// instead of a tool call.
func openAITextReply(text string) openAIReply {
	return func(w http.ResponseWriter, _ int) {
		writeOpenAICompletion(w, map[string]any{"role": "assistant", "content": text}, "stop")
	}
}

// openAIErrorReply answers with a provider error of the given status.
func openAIErrorReply(status int) openAIReply {
	return func(w http.ResponseWriter, _ int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":{"message":"synthetic provider error","type":"server_error"}}`)
	}
}

func writeOpenAICompletion(w http.ResponseWriter, message map[string]any, finishReason string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "chatcmpl-judge",
		"object":  "chat.completion",
		"created": 1,
		"model":   openAIProviderModel,
		"choices": []map[string]any{{"index": 0, "message": message, "finish_reason": finishReason}},
		"usage":   map[string]any{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
	})
}

// responsesToolCallReply answers a Responses request with a submit_result
// call carrying arguments. Each request's call has its own ID: the executor
// rejects a call ID the conversation already holds.
func responsesToolCallReply(arguments string) openAIReply {
	return func(w http.ResponseWriter, n int) {
		event, err := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{
			"id":     fmt.Sprintf("resp_judge_%d", n),
			"object": "response",
			"status": "completed",
			"model":  openAIProviderModel,
			"output": []map[string]any{{
				"type":      "function_call",
				"id":        fmt.Sprintf("fc_judge_%d", n),
				"call_id":   fmt.Sprintf("call_judge_%d", n),
				"name":      submitToolName,
				"arguments": arguments,
				"status":    "completed",
			}},
			"usage": map[string]any{"input_tokens": 3, "output_tokens": 2, "total_tokens": 5},
		}})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", event)
	}
}

// judgementArguments is a complete submit_result payload.
func judgementArguments(mode JudgmentMode, score float64) string {
	return fmt.Sprintf(`{"mode":%q,"score":%v,"reasoning":"route verified","suggestions":["name the missing step"]}`, mode, score)
}

func wantJudgement(mode JudgmentMode, score float64) *Judgement {
	return &Judgement{Mode: mode, Score: score, Reasoning: "route verified", Suggestions: []string{"name the missing step"}}
}

// openAIProtocol is an OpenAI protocol a routed judge serves, with the
// replies and adapter of its stand-in endpoint.
type openAIProtocol struct {
	protocol modelrouter.Protocol
	// submit answers with a submit_result call carrying arguments.
	submit func(arguments string) openAIReply
	// adapters registers an adapter for provider that counts its calls in
	// calls and binds a client of server.
	adapters func(t *testing.T, provider modelrouter.Provider, server *httptest.Server, calls *atomic.Int64) metaagent.AdapterRegistries
}

// chatCompletionsWith is the Chat Completions protocol on bindings that cap
// output with tokenLimit.
func chatCompletionsWith(tokenLimit chatcompletionexecutor.TokenLimitParameter) openAIProtocol {
	return openAIProtocol{
		protocol: modelrouter.ProtocolOpenAIChatCompletions,
		submit:   openAIToolCallReply,
		adapters: func(t *testing.T, provider modelrouter.Provider, server *httptest.Server, calls *atomic.Int64) metaagent.AdapterRegistries {
			t.Helper()
			client := openai.NewClient(
				option.WithBaseURL(server.URL),
				option.WithAPIKey("explicit-route-token"),
				option.WithHTTPClient(server.Client()),
				option.WithMaxRetries(0),
			)
			return metaagent.AdapterRegistries{OpenAIChatCompletions: mustOpenAIJudgeAdapters(t, metaagent.OpenAIChatCompletionsRegistration{
				Provider: provider,
				Adapter: func(_ context.Context, plan modelrouter.Plan) (metaagent.OpenAIChatCompletionsBinding, error) {
					calls.Add(1)
					return metaagent.NewOpenAIChatCompletionsBinding(plan, client, tokenLimit, map[string]string{"workload": "judge", "region": "us-east-1"})
				},
			})}
		},
	}
}

var (
	chatCompletionsProtocol = chatCompletionsWith(chatcompletionexecutor.TokenLimitMaxCompletionTokens)

	responsesProtocol = openAIProtocol{
		protocol: modelrouter.ProtocolOpenAIResponses,
		submit:   responsesToolCallReply,
		adapters: func(t *testing.T, provider modelrouter.Provider, server *httptest.Server, calls *atomic.Int64) metaagent.AdapterRegistries {
			t.Helper()
			service := responses.NewResponseService(
				option.WithBaseURL(server.URL),
				option.WithHTTPClient(server.Client()),
				option.WithMaxRetries(0),
			)
			registry, err := metaagent.NewOpenAIResponsesAdapterRegistry(metaagent.OpenAIResponsesRegistration{
				Provider: provider,
				Adapter: func(_ context.Context, plan modelrouter.Plan) (metaagent.OpenAIResponsesBinding, error) {
					calls.Add(1)
					return metaagent.NewOpenAIResponsesBinding(plan, service, map[string]string{"workload": "judge", "region": "us-east-1"})
				},
			})
			if err != nil {
				t.Fatalf("metaagent.NewOpenAIResponsesAdapterRegistry: %v", err)
			}
			return metaagent.AdapterRegistries{OpenAIResponses: registry}
		},
	}
)

// openAIProtocols are the protocols every OpenAI judge test covers.
func openAIProtocols() []openAIProtocol {
	return []openAIProtocol{chatCompletionsProtocol, responsesProtocol}
}

// openAIJudgeRoute is a route on protocol that declares every effort.
func openAIJudgeRoute(protocol modelrouter.Protocol) modelrouter.Route {
	selection := modelrouter.Selection{Provider: modelrouter.ProviderOpenAI, LogicalModel: openAILogicalModel}
	route := judgeTestRoute(selection, protocol, openAIProviderModel)
	route.Capabilities.Efforts = allEfforts
	return route
}

// newOpenAIRoutedJudge builds a routed judge on route whose adapter binds a
// client of server on p's protocol.
func newOpenAIRoutedJudge(t *testing.T, p openAIProtocol, server *httptest.Server, route modelrouter.Route, opts ...Option) (Interface, error) {
	t.Helper()
	router := mustJudgeRouter(t, []modelrouter.Route{route}, p.adapters(t, route.Selection.Provider, server, new(atomic.Int64)))
	return NewRouted(t.Context(), router, route.Selection, opts...)
}

func mustOpenAIRoutedJudge(t *testing.T, p openAIProtocol, server *httptest.Server) Interface {
	t.Helper()
	judgeInstance, err := newOpenAIRoutedJudge(t, p, server, openAIJudgeRoute(p.protocol))
	if err != nil {
		t.Fatalf("NewRouted: %v", err)
	}
	return judgeInstance
}

func judgeModeRequest(mode JudgmentMode) *Request {
	for _, request := range judgeModeRequests() {
		if request.Mode == mode {
			return request
		}
	}
	return nil
}

func TestRoutedOpenAIPreservesModesAndRouteIdentity(t *testing.T) {
	t.Parallel()

	for _, p := range openAIProtocols() {
		t.Run(string(p.protocol), func(t *testing.T) {
			t.Parallel()

			requests := judgeModeRequests()
			requests[0].ReferenceAnswer = "openai-dynamic-reference"
			requests[0].ActualAnswer = "openai-dynamic-actual"
			requests[1].ReferenceAnswer = "openai-dynamic-foo"
			requests[1].ActualAnswer = "openai-dynamic-bar"
			requests[2].ActualAnswer = "openai-dynamic-standalone"
			scores := []float64{0.9, -0.4, 0.6}
			wantPromptMarkers := []string{
				"evaluating a response against a reference answer",
				"evaluating two responses to determine which one better",
				"evaluating a response to determine how well it meets",
			}
			wantUserMarkers := [][]string{
				{"<golden_answer>openai-dynamic-reference</golden_answer>", "<actual_response>openai-dynamic-actual</actual_response>"},
				{"<foo>openai-dynamic-foo</foo>", "<bar>openai-dynamic-bar</bar>"},
				{"<response>openai-dynamic-standalone</response>"},
			}
			replies := make([]openAIReply, 0, len(requests))
			for i, request := range requests {
				replies = append(replies, p.submit(judgementArguments(request.Mode, scores[i])))
			}
			server := newOpenAIJudgeServer(t, replies...)
			judgeInstance := mustOpenAIRoutedJudge(t, p, server.Server)

			var traces []*agenttrace.Trace[*Judgement]
			ctx := agenttrace.WithTracer(t.Context(), agenttrace.ByCode(func(trace *agenttrace.Trace[*Judgement]) {
				traces = append(traces, trace)
			}))
			for i, request := range requests {
				got, err := judgeInstance.Judge(ctx, request)
				if err != nil {
					t.Fatalf("Judge(%q): %v", request.Mode, err)
				}
				if diff := cmp.Diff(wantJudgement(request.Mode, scores[i]), got); diff != "" {
					t.Errorf("Judge(%q) judgement (-want, +got):\n%s", request.Mode, diff)
				}
			}

			sent := server.recorded()
			if got, want := len(sent), len(requests); got != want {
				t.Fatalf("provider requests: got = %d, want = %d", got, want)
			}
			for i, request := range sent {
				mode := requests[i].Mode
				if request.Model != openAIProviderModel {
					t.Errorf("mode %q wire model: got = %q, want = %q", mode, request.Model, openAIProviderModel)
				}
				system := request.system()
				if !strings.Contains(system, wantPromptMarkers[i]) || !strings.Contains(system, jsonContract) {
					t.Errorf("mode %q system prompt does not carry its rubric: %q", mode, system)
				}
				if !strings.HasSuffix(system, "Return this JSON object as the arguments of one submit_result tool call. Do not write it as text.") {
					t.Errorf("mode %q system prompt does not end with the submit directive: %q", mode, system)
				}
				user := request.text("user")
				for _, marker := range wantUserMarkers[i] {
					if !strings.Contains(user, marker) {
						t.Errorf("mode %q user prompt is missing %q: %q", mode, marker, user)
					}
				}
				if !strings.HasSuffix(user, "</criterion>\n\n"+submitReminder) || strings.Contains(user, outputReminder) {
					t.Errorf("mode %q user prompt does not close with the submit reminder alone: %q", mode, user)
				}
				if strings.Contains(system, "openai-dynamic-") {
					t.Errorf("mode %q system prompt contains request data: %q", mode, system)
				}
				for _, stableMarker := range []string{"<task>", "<instructions>", "<output_format>"} {
					if strings.Contains(user, stableMarker) {
						t.Errorf("mode %q user prompt contains stable instruction %q", mode, stableMarker)
					}
				}
				if len(request.Tools) != 1 {
					t.Errorf("mode %q tools: got = %+v, want only %s", mode, request.Tools, submitToolName)
					continue
				}
				name, parameters := request.Tools[0].definition()
				if name != submitToolName {
					t.Errorf("mode %q tool name: got = %q, want = %q", mode, name, submitToolName)
				}
				assertJudgeResponseSchema(t, parameters)
			}

			assertJudgeRouteTraces(t, traces, openAIProviderModel, "example.openai", "example.openai", openAILogicalModel, p.protocol)
			for i, trace := range traces {
				if got, want := trace.Turns[0].ServingLocation, "us-east-1"; got != want {
					t.Errorf("trace %d serving location: got = %q, want = %q", i, got, want)
				}
				// The judge's own structural evals hold on a trace that returned
				// its judgement through the submit tool.
				for name, eval := range Evals(requests[i].Mode) {
					observer := &mockObserver{}
					eval(observer, trace)
					if len(observer.failures) > 0 {
						t.Errorf("trace %d eval %q failures: %v", i, name, observer.failures)
					}
				}
			}
		})
	}
}

func TestRoutedOpenAIFailsCleanlyOnMalformedReplies(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		replies []openAIReply
		// wantErr is nil when the judgement succeeds.
		wantErr      error
		wantRequests int
		// wantCorrection is text the second request's last message carries.
		wantCorrection string
	}{{
		name:           "prose reply, then a judgement",
		replies:        []openAIReply{openAITextReply("The response looks correct."), openAIToolCallReply(judgementArguments(GoldenMode, 0.8))},
		wantRequests:   2,
		wantCorrection: "You must call the submit_result tool",
	}, {
		name:           "prose replies only",
		replies:        []openAIReply{openAITextReply("The response looks correct.")},
		wantErr:        agentexecutor.ErrMaxTurns,
		wantRequests:   openAIMaxTurns,
		wantCorrection: "You must call the submit_result tool",
	}, {
		name:           "arguments that are not JSON",
		replies:        []openAIReply{openAIToolCallReply(`{"mode":"golden","score":`)},
		wantErr:        agentexecutor.ErrMaxTurns,
		wantRequests:   openAIMaxTurns,
		wantCorrection: "invalid JSON arguments",
	}, {
		name:           "a judgement without a score",
		replies:        []openAIReply{openAIToolCallReply(`{"mode":"golden","reasoning":"route verified","suggestions":[]}`)},
		wantErr:        agentexecutor.ErrMaxTurns,
		wantRequests:   openAIMaxTurns,
		wantCorrection: "missing required parameters score",
	}, {
		name: "a judgement without a score, then a complete one",
		replies: []openAIReply{
			openAIToolCallReply(`{"mode":"golden","reasoning":"route verified","suggestions":[]}`),
			openAIToolCallReply(judgementArguments(GoldenMode, 0.8)),
		},
		wantRequests:   2,
		wantCorrection: "missing required parameters score",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := newOpenAIJudgeServer(t, tc.replies...)
			got, err := mustOpenAIRoutedJudge(t, chatCompletionsProtocol, server.Server).Judge(t.Context(), judgeModeRequest(GoldenMode))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || got != nil {
					t.Errorf("Judge: got = (%v, %v), want = (nil, %v)", got, err, tc.wantErr)
				}
			} else if err != nil {
				t.Errorf("Judge: %v", err)
			} else if diff := cmp.Diff(wantJudgement(GoldenMode, 0.8), got); diff != "" {
				t.Errorf("judgement (-want, +got):\n%s", diff)
			}
			sent := server.recorded()
			if len(sent) != tc.wantRequests {
				t.Fatalf("provider requests: got = %d, want = %d", len(sent), tc.wantRequests)
			}
			last := sent[1].Messages[len(sent[1].Messages)-1]
			if !strings.Contains(string(last.Content), tc.wantCorrection) {
				t.Errorf("second request's last message: got = %s, want it to contain %q", last.Content, tc.wantCorrection)
			}
		})
	}
}

func TestRoutedOpenAIHoldsTheScoreToTheModeRange(t *testing.T) {
	t.Parallel()

	for _, p := range openAIProtocols() {
		for _, tc := range []struct {
			name      string
			mode      JudgmentMode
			arguments []string
			// wantScore is the score of the judgement returned unless wantFailure.
			wantScore float64
			// wantFailure is whether the judgement returns an error.
			wantFailure  bool
			wantRequests int
			// wantFinding is text the rejection sent back to the model carries.
			wantFinding string
		}{{
			name:         "golden score above the range, then in range",
			mode:         GoldenMode,
			arguments:    []string{judgementArguments(GoldenMode, 1.5), judgementArguments(GoldenMode, 0.8)},
			wantScore:    0.8,
			wantRequests: 2,
			wantFinding:  "score 1.50 is out of range [0, 1] for golden mode",
		}, {
			name:         "standalone score below the range, then in range",
			mode:         StandaloneMode,
			arguments:    []string{judgementArguments(StandaloneMode, -0.2), judgementArguments(StandaloneMode, 0.4)},
			wantScore:    0.4,
			wantRequests: 2,
			wantFinding:  "score -0.20 is out of range [0, 1] for standalone mode",
		}, {
			name:         "negative benchmark score",
			mode:         BenchmarkMode,
			arguments:    []string{judgementArguments(BenchmarkMode, -0.7)},
			wantScore:    -0.7,
			wantRequests: 1,
		}, {
			name:         "benchmark score below the range, then in range",
			mode:         BenchmarkMode,
			arguments:    []string{judgementArguments(BenchmarkMode, -1.2), judgementArguments(BenchmarkMode, -0.7)},
			wantScore:    -0.7,
			wantRequests: 2,
			wantFinding:  "score -1.20 is out of range [-1, 1] for benchmark mode",
		}, {
			name:         "another mode, then the request's mode",
			mode:         GoldenMode,
			arguments:    []string{judgementArguments(BenchmarkMode, 0.8), judgementArguments(GoldenMode, 0.8)},
			wantScore:    0.8,
			wantRequests: 2,
			wantFinding:  "mode benchmark does not match expected golden",
		}, {
			name:         "golden score always above the range",
			mode:         GoldenMode,
			arguments:    []string{judgementArguments(GoldenMode, 1.5)},
			wantFailure:  true,
			wantRequests: openAIMaxTurns,
			wantFinding:  "score 1.50 is out of range [0, 1] for golden mode",
		}} {
			t.Run(string(p.protocol)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				replies := make([]openAIReply, 0, len(tc.arguments))
				for _, arguments := range tc.arguments {
					replies = append(replies, p.submit(arguments))
				}
				server := newOpenAIJudgeServer(t, replies...)
				got, err := mustOpenAIRoutedJudge(t, p, server.Server).Judge(t.Context(), judgeModeRequest(tc.mode))
				if tc.wantFailure {
					if err == nil || got != nil {
						t.Errorf("Judge: got = (%v, %v), want = (nil, an error)", got, err)
					}
				} else if err != nil {
					t.Errorf("Judge: %v", err)
				} else if diff := cmp.Diff(wantJudgement(tc.mode, tc.wantScore), got); diff != "" {
					t.Errorf("judgement (-want, +got):\n%s", diff)
				}
				sent := server.recorded()
				if len(sent) != tc.wantRequests {
					t.Fatalf("provider requests: got = %d, want = %d", len(sent), tc.wantRequests)
				}
				if tc.wantFinding == "" {
					return
				}
				if rejection := sent[1].toolResults(); !strings.Contains(rejection, tc.wantFinding) {
					t.Errorf("rejection sent to the model: got = %q, want it to contain %q", rejection, tc.wantFinding)
				}
			})
		}
	}
}

func TestRoutedOpenAIRecoversFromRetryableErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		replies []openAIReply
		judge   func(context.Context, Interface, *Request) (*Judgement, error)
	}{{
		// The executor retries a rate limit inside one judgement.
		name:    "rate limit",
		replies: []openAIReply{openAIErrorReply(http.StatusTooManyRequests), openAIToolCallReply(judgementArguments(StandaloneMode, 0.6))},
		judge: func(ctx context.Context, j Interface, request *Request) (*Judgement, error) {
			return j.Judge(ctx, request)
		},
	}, {
		// The executor fails the judgement at once; Retry runs it again.
		name:    "failed judgement",
		replies: []openAIReply{openAIErrorReply(http.StatusBadRequest), openAIToolCallReply(judgementArguments(StandaloneMode, 0.6))},
		judge: func(ctx context.Context, j Interface, request *Request) (*Judgement, error) {
			return RetryWithConfig(ctx, j, request, retry.RetryConfig{MaxRetries: 2})
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := newOpenAIJudgeServer(t, tc.replies...)
			got, err := tc.judge(t.Context(), mustOpenAIRoutedJudge(t, chatCompletionsProtocol, server.Server), judgeModeRequest(StandaloneMode))
			if err != nil {
				t.Fatalf("judge: %v", err)
			}
			if diff := cmp.Diff(wantJudgement(StandaloneMode, 0.6), got); diff != "" {
				t.Errorf("judgement (-want, +got):\n%s", diff)
			}
			if got, want := len(server.recorded()), 2; got != want {
				t.Errorf("provider requests: got = %d, want = %d", got, want)
			}
		})
	}
}

func TestRoutedOpenAISendsEffortMaxTokensAndSampling(t *testing.T) {
	t.Parallel()

	// sent is what a request carries for each setting; nil means omitted.
	type sent struct {
		ReasoningEffort     *string
		Reasoning           *openAIJudgeReasoning
		MaxCompletionTokens *int64
		MaxTokens           *int64
		MaxOutputTokens     *int64
		Temperature         *float64
	}
	for _, tc := range []struct {
		name       string
		protocol   openAIProtocol
		opts       []Option
		noSampling bool
		want       sent
	}{{
		name:     "chat completions defaults",
		protocol: chatCompletionsProtocol,
		want:     sent{MaxCompletionTokens: new(int64(8192)), Temperature: new(0.2)},
	}, {
		name:     "chat completions low effort",
		protocol: chatCompletionsProtocol,
		opts:     []Option{WithEffort(effort.Low)},
		want:     sent{ReasoningEffort: new("low"), MaxCompletionTokens: new(int64(8192)), Temperature: new(0.2)},
	}, {
		name:     "chat completions max effort sends high",
		protocol: chatCompletionsProtocol,
		opts:     []Option{WithEffort(effort.Max)},
		want:     sent{ReasoningEffort: new("high"), MaxCompletionTokens: new(int64(8192)), Temperature: new(0.2)},
	}, {
		name:     "chat completions max_tokens binding",
		protocol: chatCompletionsWith(chatcompletionexecutor.TokenLimitMaxTokens),
		want:     sent{MaxTokens: new(int64(8192)), Temperature: new(0.2)},
	}, {
		name:       "chat completions route without sampling parameters",
		protocol:   chatCompletionsProtocol,
		noSampling: true,
		want:       sent{MaxCompletionTokens: new(int64(8192))},
	}, {
		name:     "responses defaults",
		protocol: responsesProtocol,
		want:     sent{MaxOutputTokens: new(int64(8192))},
	}, {
		name:     "responses low effort",
		protocol: responsesProtocol,
		opts:     []Option{WithEffort(effort.Low)},
		want:     sent{Reasoning: &openAIJudgeReasoning{Effort: "low"}, MaxOutputTokens: new(int64(8192))},
	}, {
		name:     "responses max effort sends max",
		protocol: responsesProtocol,
		opts:     []Option{WithEffort(effort.Max)},
		want:     sent{Reasoning: &openAIJudgeReasoning{Effort: "max"}, MaxOutputTokens: new(int64(8192))},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := newOpenAIJudgeServer(t, tc.protocol.submit(judgementArguments(StandaloneMode, 0.6)))
			route := openAIJudgeRoute(tc.protocol.protocol)
			route.Capabilities.SamplingParameters = !tc.noSampling
			judgeInstance, err := newOpenAIRoutedJudge(t, tc.protocol, server.Server, route, tc.opts...)
			if err != nil {
				t.Fatalf("NewRouted: %v", err)
			}
			if _, err := judgeInstance.Judge(t.Context(), judgeModeRequest(StandaloneMode)); err != nil {
				t.Fatalf("Judge: %v", err)
			}
			requests := server.recorded()
			if len(requests) != 1 {
				t.Fatalf("provider requests: got = %d, want = 1", len(requests))
			}
			got := sent{
				ReasoningEffort:     requests[0].ReasoningEffort,
				Reasoning:           requests[0].Reasoning,
				MaxCompletionTokens: requests[0].MaxCompletionTokens,
				MaxTokens:           requests[0].MaxTokens,
				MaxOutputTokens:     requests[0].MaxOutputTokens,
				Temperature:         requests[0].Temperature,
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("request settings (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestNewRoutedOpenAIRequiresToolCallingBeforeAdapter(t *testing.T) {
	t.Parallel()

	for _, p := range openAIProtocols() {
		for _, tc := range []struct {
			name   string
			narrow func(*modelrouter.Capabilities)
		}{{
			name:   "tool calling",
			narrow: func(c *modelrouter.Capabilities) { c.ToolCalling = false },
		}, {
			name:   "terminal submission",
			narrow: func(c *modelrouter.Capabilities) { c.TerminalSubmission = false },
		}, {
			name:   "maximum output tokens",
			narrow: func(c *modelrouter.Capabilities) { c.MaximumOutputTokens = false },
		}} {
			t.Run(string(p.protocol)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				route := openAIJudgeRoute(p.protocol)
				tc.narrow(&route.Capabilities)
				var adapterCalls atomic.Int64
				router := mustJudgeRouter(t, []modelrouter.Route{route}, p.adapters(t, route.Selection.Provider, newOpenAIJudgeServer(t).Server, &adapterCalls))
				if _, err := NewRouted(t.Context(), router, route.Selection); !errors.Is(err, modelrouter.ErrUnsupportedCapability) {
					t.Errorf("NewRouted error: got = %v, want = %v", err, modelrouter.ErrUnsupportedCapability)
				}
				if got := adapterCalls.Load(); got != 0 {
					t.Errorf("adapter calls: got = %d, want = 0", got)
				}
			})
		}
	}
}

func TestRoutedOpenAIKeepsTheSubmittedJudgementOutOfLogs(t *testing.T) {
	t.Parallel()

	const reasoning = "reasoning-that-quotes-the-answer-8231"
	arguments := fmt.Sprintf(`{"mode":%q,"score":0.6,"reasoning":%q,"suggestions":[]}`, StandaloneMode, reasoning)
	for _, p := range openAIProtocols() {
		t.Run(string(p.protocol), func(t *testing.T) {
			t.Parallel()
			server := newOpenAIJudgeServer(t, p.submit(arguments))
			var logs bytes.Buffer
			ctx := clog.WithLogger(t.Context(), clog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
			got, err := mustOpenAIRoutedJudge(t, p, server.Server).Judge(ctx, judgeModeRequest(StandaloneMode))
			if err != nil {
				t.Fatalf("Judge: %v", err)
			}
			if got.Reasoning != reasoning {
				t.Errorf("judgement reasoning: got = %q, want = %q", got.Reasoning, reasoning)
			}
			if strings.Contains(logs.String(), reasoning) {
				t.Errorf("logs carry the submitted reasoning:\n%s", logs.String())
			}
		})
	}
}

func TestJudgementValidator(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		mode      JudgmentMode
		judgement *Judgement
		want      []string
	}{{
		name:      "valid golden judgement",
		mode:      GoldenMode,
		judgement: wantJudgement(GoldenMode, 1),
	}, {
		name:      "valid benchmark judgement",
		mode:      BenchmarkMode,
		judgement: wantJudgement(BenchmarkMode, -1),
	}, {
		name:      "golden score above the range",
		mode:      GoldenMode,
		judgement: wantJudgement(GoldenMode, 1.01),
		want:      []string{"score"},
	}, {
		name:      "wrong mode and score",
		mode:      StandaloneMode,
		judgement: wantJudgement(BenchmarkMode, -0.5),
		want:      []string{"mode", "score"},
	}, {
		name: "no judgement",
		mode: GoldenMode,
		want: []string{"judgement"},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			findings, err := judgementValidator(tc.mode)(t.Context(), tc.judgement, "")
			if err != nil {
				t.Fatalf("judgementValidator: %v", err)
			}
			var got []string
			for _, finding := range findings {
				if finding.Kind != callbacks.FindingKindReview || finding.Details == "" {
					t.Errorf("finding %+v: want a review finding with details", finding)
				}
				got = append(got, finding.Identifier)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("finding identifiers (-want, +got):\n%s", diff)
			}
		})
	}
}
