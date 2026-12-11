/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package responsesexecutor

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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/effort"
	agentexecutor "chainguard.dev/driftlessaf/agents/executor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-cmp/cmp"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type request struct{}

func (request) Bind(p *promptbuilder.Prompt) (*promptbuilder.Prompt, error) { return p, nil }

type answer struct {
	Text string `json:"text" jsonschema:"minLength=1"`
}

func config(t *testing.T) Config[answer] {
	t.Helper()
	p, err := promptbuilder.NewPrompt("Synthetic task: inspect fixture, then submit.")
	if err != nil {
		t.Fatal(err)
	}
	return Config[answer]{Model: "fixture-model", Attribution: agenttrace.Attribution{ProviderName: "aws.bedrock", System: "aws.bedrock", LogicalModel: "gpt-5.6-sol", Protocol: "openai-responses"}, UserPrompt: p, MaxTurns: 5, MaxTokens: 123, Effort: effort.XHigh}
}

func call(id, name, args string) map[string]any {
	return map[string]any{"id": "fc_" + id, "type": "function_call", "call_id": id, "name": name, "arguments": args, "status": "completed"}
}
func submit(id, text string) map[string]any {
	b, _ := json.Marshal(map[string]any{"reasoning": "finished fixture", "result": map[string]any{"text": text}})
	return call(id, "submit_result", string(b))
}

// Emit real Responses SSE shapes through the SDK's HTTP decoder. The completed
// event carries the authoritative output, including native reasoning state.
func emit(w http.ResponseWriter, items ...map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"in_progress\"}}\n\n")
	for i, item := range items {
		if item["type"] == "function_call" {
			args := item["arguments"].(string)
			for _, delta := range []string{args[:len(args)/2], args[len(args)/2:]} {
				b, _ := json.Marshal(map[string]any{"type": "response.function_call_arguments.delta", "item_id": item["id"], "output_index": i, "delta": delta})
				_, _ = fmt.Fprintf(w, "event: response.function_call_arguments.delta\ndata: %s\n\n", b)
			}
		}
	}
	b, _ := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{
		"id": "resp_fixture", "status": "completed", "output": items, "usage": map[string]any{"input_tokens": 100, "output_tokens": 30, "total_tokens": 130, "input_tokens_details": map[string]any{"cached_tokens": 20, "cache_write_tokens": 50}, "output_tokens_details": map[string]any{"reasoning_tokens": 10}},
	}})
	_, _ = fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", b)
}

func serve(t *testing.T, h http.HandlerFunc, cfg Config[answer]) Interface[request, answer] {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	e, err := New[request](responses.NewResponseService(option.WithBaseURL(s.URL), option.WithHTTPClient(s.Client())), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestNativeContinuation(t *testing.T) {
	t.Parallel()
	var requests []map[string]any
	e := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("path=%s", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		requests = append(requests, body)
		if len(requests) == 1 {
			emit(w, map[string]any{"id": "rs_fixture", "type": "reasoning", "summary": []any{}, "encrypted_content": "opaque-state"}, call("read", "read_fixture", `{"reasoning":"inspect"}`))
			return
		}
		emit(w, submit("submit", "done"))
	}, config(t))
	var toolCalls int
	tools := map[string]toolcall.Tool[answer]{"read_fixture": {Def: toolcall.Definition{Name: "read_fixture", InputSchemaDefs: map[string]*toolcall.Schema{"Fixture": {Type: "string"}}, InputSchemaExtensions: map[string]any{"x-fixture": true}}, Handler: func(_ context.Context, _ toolcall.ToolCall, _ *agenttrace.Trace[answer], _ *answer) map[string]any {
		toolCalls++
		return map[string]any{"fixture": "safe"}
	}}}
	got, err := e.Execute(t.Context(), request{}, tools)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(answer{Text: "done"}, got); diff != "" {
		t.Fatal(diff)
	}
	if len(requests) != 2 || toolCalls != 1 {
		t.Fatalf("requests=%d tool calls=%d", len(requests), toolCalls)
	}
	for _, r := range requests {
		if r["store"] != false || r["stream"] != true || r["max_output_tokens"] != float64(123) {
			t.Errorf("incorrect request flags: %v", r)
		}
		for _, key := range []string{"messages", "previous_response_id", "temperature", "max_tokens"} {
			if _, ok := r[key]; ok {
				t.Errorf("unexpected %s", key)
			}
		}
		if diff := cmp.Diff(map[string]any{"effort": "xhigh"}, r["reasoning"]); diff != "" {
			t.Error(diff)
		}
		// Ordinary tool turns and the terminal turn both require a call.
		if r["tool_choice"] != "required" {
			t.Errorf("tool_choice: got = %v, want = required", r["tool_choice"])
		}
	}
	items := requests[1]["input"].([]any)
	if len(items) != 4 {
		t.Fatalf("continuation items=%d, want 4", len(items))
	}
	if items[1].(map[string]any)["encrypted_content"] != "opaque-state" {
		t.Error("reasoning state not preserved")
	}
	if items[3].(map[string]any)["call_id"] != "read" || items[3].(map[string]any)["type"] != "function_call_output" {
		t.Error("native tool output missing")
	}
	def := requests[0]["tools"].([]any)[1].(map[string]any)["parameters"].(map[string]any)
	if def["$defs"] == nil || def["x-fixture"] != true {
		t.Error("tool schema extensions dropped")
	}
}

func TestToolChoice(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		logicalModel string
		// wantChoice nil means the field is omitted: the provider default, auto.
		wantChoice   any
		wantRequests int
		wantErr      string
	}{
		{name: "OpenAI route requires a call", logicalModel: "gpt-5.6-sol", wantChoice: "required", wantRequests: 1},
		{name: "xAI route requires a call", logicalModel: "xai/grok-4.7", wantChoice: "required", wantRequests: 1},
		{name: "automatic-only model keeps the default", logicalModel: "claude-sonnet-5-5", wantRequests: 3, wantErr: "three consecutive unusable turns"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config(t)
			cfg.Attribution.LogicalModel = tt.logicalModel
			var bodies []map[string]any
			// The fake honors tool_choice: it answers in prose unless a call
			// is required, which is what Grok on Vertex does under auto.
			e := serve(t, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				bodies = append(bodies, body)
				id := fmt.Sprint(len(bodies))
				if body["tool_choice"] == "required" {
					emit(w, submit(id, "done"))
					return
				}
				emit(w, map[string]any{"id": "msg_" + id, "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "The token is in this sentence.", "annotations": []any{}}}})
			}, cfg)
			got, err := e.Execute(t.Context(), request{}, nil)
			if tt.wantErr == "" {
				if err != nil || got.Text != "done" {
					t.Fatalf("Execute: got = %+v, %v, want = accepted submission", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Execute error: got = %v, want containing %q", err, tt.wantErr)
			}
			if len(bodies) != tt.wantRequests {
				t.Fatalf("requests: got = %d, want = %d", len(bodies), tt.wantRequests)
			}
			for i, body := range bodies {
				if got := body["tool_choice"]; got != tt.wantChoice {
					t.Errorf("request %d tool_choice: got = %v, want = %v", i, got, tt.wantChoice)
				}
				if i == 0 {
					continue
				}
				// Each text-only turn is followed by the continuation nudge.
				items := body["input"].([]any)
				last := items[len(items)-1].(map[string]any)
				if content, _ := last["content"].(string); last["role"] != "user" || !strings.Contains(content, "terminal tool") {
					t.Errorf("request %d last input item: got = %v, want = continuation nudge", i, last)
				}
			}
		})
	}
}

func TestReasoningEffortWireAndEvidence(t *testing.T) {
	t.Parallel()
	for _, level := range []effort.Level{"", effort.Low, effort.Medium, effort.High, effort.XHigh, effort.Max} {
		t.Run(string(level), func(t *testing.T) {
			t.Parallel()
			cfg := config(t)
			cfg.Effort = level
			reported := level
			if reported == "" {
				reported = effort.Medium
			}
			e := serve(t, func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Reasoning *struct {
						Effort string `json:"effort"`
					} `json:"reasoning"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				if level == "" {
					if body.Reasoning != nil {
						t.Errorf("reasoning: got = %+v, want = omitted", body.Reasoning)
					}
				} else if body.Reasoning == nil || body.Reasoning.Effort != string(level) {
					t.Errorf("reasoning: got = %+v, want = %q without clamping", body.Reasoning, level)
				}
				emitEffort(w, string(reported))
			}, cfg)
			tracer := new(recordingTracer)
			if _, err := e.Execute(agenttrace.WithTracer[answer](t.Context(), tracer), request{}, nil); err != nil {
				t.Fatal(err)
			}
			want := []reasoningEffortEvidence{{Turn: 0, Requested: level, Reported: reported}}
			if diff := cmp.Diff(want, tracer.trace.Metadata["responses_reasoning_effort"]); diff != "" {
				t.Errorf("structural effort evidence (-want, +got):\n%s", diff)
			}
		})
	}
}

// Only the documented response reasoning metadata varies; output and usage
// use the same completed SSE contract as emit.
func emitEffort(w http.ResponseWriter, reported string) {
	w.Header().Set("Content-Type", "text/event-stream")
	b, _ := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{
		"id": "resp_effort", "status": "completed", "reasoning": map[string]any{"effort": reported},
		"output": []any{submit("s", "done")}, "usage": map[string]any{"input_tokens": 100, "output_tokens": 30},
	}})
	_, _ = fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", b)
}

func TestReasoningEffortMismatch(t *testing.T) {
	t.Parallel()
	for _, reported := range []string{"high", "none", "minimal"} {
		t.Run(reported, func(t *testing.T) {
			t.Parallel()
			cfg := config(t)
			cfg.Effort = effort.XHigh
			e := serve(t, func(w http.ResponseWriter, _ *http.Request) { emitEffort(w, reported) }, cfg)
			tracer := new(recordingTracer)
			got, err := e.Execute(agenttrace.WithTracer[answer](t.Context(), tracer), request{}, nil)
			if err == nil || !strings.Contains(err.Error(), "reasoning effort mismatch") || got.Text != "" {
				t.Fatalf("Execute: got = %+v, %v, want = no accepted result and effort mismatch", got, err)
			}
			if !tracer.trace.Turns[0].Failed || tracer.trace.Turns[0].OutputTokens != 30 {
				t.Errorf("mismatched turn: got = %+v, want = failed with usage preserved", tracer.trace.Turns[0])
			}
		})
	}
}

func TestInvalidArgumentsAndRejectedSubmissionRecover(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{`{"unterminated":`, `[]`, `null`, `"string"`, `{}`} {
		t.Run(bad, func(t *testing.T) {
			t.Parallel()
			var n int
			e := serve(t, func(w http.ResponseWriter, r *http.Request) {
				n++
				if n == 1 {
					emit(w, call("bad", "submit_result", bad))
					return
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				items := body["input"].([]any)
				if items[len(items)-1].(map[string]any)["type"] != "function_call_output" {
					t.Error("missing correction output")
				}
				emit(w, submit("valid", "fixed"))
			}, config(t))
			got, err := e.Execute(t.Context(), request{}, nil)
			if err != nil || got.Text != "fixed" || n != 2 {
				t.Fatalf("got=%v err=%v requests=%d", got, err, n)
			}
		})
	}
}

func TestTerminalWaitsForTools(t *testing.T) {
	t.Parallel()
	for _, concurrency := range []int{1, 4} {
		t.Run(fmt.Sprint(concurrency), func(t *testing.T) {
			t.Parallel()
			var done atomic.Int32
			cfg := config(t)
			cfg.ToolCallConcurrency = concurrency
			cfg.ResultValidators = []callbacks.ResultValidator[answer]{func(context.Context, answer, string) ([]callbacks.Finding, error) {
				if done.Load() != 2 {
					return nil, errors.New("validator ran before tools joined")
				}
				return nil, nil
			}}
			e := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				emit(w, submit("s", "done"), call("one", "work", `{}`), call("two", "work", `{}`))
			}, cfg)
			tools := map[string]toolcall.Tool[answer]{"work": {Def: toolcall.Definition{Name: "work"}, Handler: func(_ context.Context, _ toolcall.ToolCall, _ *agenttrace.Trace[answer], result *answer) map[string]any {
				result.Text = "must not become final"
				done.Add(1)
				return map[string]any{"ok": true}
			}}}
			got, err := e.Execute(t.Context(), request{}, tools)
			if err != nil || got.Text != "done" {
				t.Fatalf("got=%v err=%v", got, err)
			}
		})
	}
}

func TestMalformedStreamsNeverExecuteTools(t *testing.T) {
	t.Parallel()
	for _, data := range []string{
		`{"type":"response.function_call_arguments.delta","delta":"{broken"}`,
		`{"type":"response.incomplete","response":{"status":"incomplete"}}`,
		`{"type":"response.completed","response":{"id":"r","status":"in_progress"}}`,
		`{"type":"response.completed","response":{"id":"r","status":"completed"}}`,
		`{"type":"response.unrecognized"}`,
		`not-json`,
	} {
		t.Run(data, func(t *testing.T) {
			t.Parallel()
			n := 0
			e := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				n++
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			}, config(t))
			_, err := e.Execute(t.Context(), request{}, nil)
			if err == nil || n != 1 {
				t.Fatalf("err=%v requests=%d", err, n)
			}
		})
	}
}

func TestBoundedRecoveryAndDuplicateIDs(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"refusal", "unknown-tool", "invalid-json", "duplicate-id", "schema"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			n := 0
			e := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				n++
				id := fmt.Sprint(n)
				switch kind {
				case "refusal":
					emit(w, map[string]any{"id": "m" + id, "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "refusal", "refusal": "cannot comply"}}})
				case "unknown-tool":
					emit(w, call(id, "unknown", `{}`))
				case "invalid-json":
					emit(w, call(id, "submit_result", `[]`))
				case "schema":
					emit(w, submit(id, ""))
				case "duplicate-id":
					emit(w, submit("same", "ok"), submit("same", "ok"))
				}
			}, config(t))
			_, err := e.Execute(t.Context(), request{}, nil)
			want := 3
			if kind == "duplicate-id" {
				want = 1
			}
			if err == nil || n != want {
				t.Fatalf("err=%v requests=%d, want %d", err, n, want)
			}
		})
	}
}

func TestHTTPRetryAndErrorRedaction(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Parallel()
			n := 0
			e := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				n++
				if n == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"error":{"message":"secret-canary","type":"invalid_request_error"}}`)
					return
				}
				emit(w, submit("s", "done"))
			}, config(t))
			_, err := e.Execute(t.Context(), request{}, nil)
			if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
				if err != nil || n != 2 {
					t.Fatalf("err=%v requests=%d", err, n)
				}
			} else if err == nil || n != 1 || strings.Contains(err.Error(), "secret-canary") {
				t.Fatalf("err=%v requests=%d", err, n)
			}
		})
	}
}

func TestCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	e := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		cancel()
		<-r.Context().Done()
	}, config(t))
	_, err := e.Execute(ctx, request{}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
}

func TestRequestDeadlines(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                                                  string
		requestTimeout, executionTimeout, callerTimeout, want time.Duration
	}{
		{name: "default inherits execution", want: 30 * time.Minute},
		{name: "longer execution", executionTimeout: 45 * time.Minute, want: 45 * time.Minute},
		{name: "explicit request", requestTimeout: 15 * time.Minute, want: 15 * time.Minute},
		{name: "execution wins", requestTimeout: time.Hour, executionTimeout: 20 * time.Minute, want: 20 * time.Minute},
		{name: "caller wins", callerTimeout: time.Minute, want: time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { emit(w, submit("done", "complete")) }))
			defer server.Close()
			cfg := config(t)
			cfg.RequestTimeout = tt.requestTimeout
			cfg.ExecutionTimeout = tt.executionTimeout
			observed := false
			service := responses.NewResponseService(option.WithBaseURL(server.URL), option.WithHTTPClient(server.Client()), option.WithMiddleware(func(r *http.Request, next option.MiddlewareNext) (*http.Response, error) {
				observed = true
				deadline, ok := r.Context().Deadline()
				if remaining := time.Until(deadline); !ok || remaining > tt.want || remaining < tt.want-time.Second {
					t.Errorf("deadline remaining: got = %v, want approximately %v", remaining, tt.want)
				}
				return next(r)
			}))
			e, err := New[request](service, cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if tt.callerTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.callerTimeout)
				defer cancel()
			}
			if _, err := e.Execute(ctx, request{}, nil); err != nil {
				t.Fatal(err)
			}
			if !observed {
				t.Fatal("request middleware was not invoked")
			}
		})
	}
}

func TestTimeoutDoesNotReplayPartialStream(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"request", "execution", "caller"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			cfg := config(t)
			ctx := t.Context()
			switch kind {
			case "request":
				cfg.RequestTimeout = time.Second
			case "execution":
				cfg.ExecutionTimeout = time.Second
			case "caller":
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			var requests atomic.Int32
			e := serve(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"partial\",\"status\":\"in_progress\"}}\n\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}, cfg)
			if _, err := e.Execute(ctx, request{}, nil); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("error: got = %v, want DeadlineExceeded", err)
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("requests: got = %d, want 1", got)
			}
		})
	}
}

func TestNegativeTimeouts(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"request", "execution"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			cfg := config(t)
			if kind == "request" {
				cfg.RequestTimeout = -time.Second
			} else {
				cfg.ExecutionTimeout = -time.Second
			}
			if _, err := New[request](responses.ResponseService{}, cfg); err == nil {
				t.Fatal("negative timeout accepted")
			}
		})
	}
}

func TestBoundedBody(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, input, want string
		wantErr           bool
	}{
		{name: "below limit", input: "ab", want: "ab"},
		{name: "exact limit", input: "abc", want: "abc"},
		{name: "above limit", input: "abcd", want: "abc", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := &boundedBody{ReadCloser: io.NopCloser(strings.NewReader(tt.input)), remaining: 3}
			b, err := io.ReadAll(r)
			if (err != nil) != tt.wantErr || string(b) != tt.want {
				t.Fatalf("body/error: got = %q/%v, want = %q/error %v", b, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestTurnMetricsOnLoopExit(t *testing.T) {
	// The global meter provider must not be changed by parallel tests.
	for _, tt := range []struct {
		name               string
		status, maxTurns   int
		accepted, canceled bool
		wantTurns          int64
		wantLimit          int64
	}{
		{name: "accepted", accepted: true, maxTurns: 5, wantTurns: 1},
		{name: "provider failure", status: http.StatusBadRequest, maxTurns: 5, wantTurns: 1},
		{name: "retry exhausted", status: http.StatusServiceUnavailable, maxTurns: 5, wantTurns: 1},
		{name: "unusable turns", maxTurns: 5, wantTurns: 3},
		{name: "maximum turns", maxTurns: 2, wantTurns: 2, wantLimit: 1},
		{name: "already canceled", canceled: true, maxTurns: 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			previous := otel.GetMeterProvider()
			otel.SetMeterProvider(provider)
			defer otel.SetMeterProvider(previous)
			defer func() {
				if err := provider.Shutdown(t.Context()); err != nil {
					t.Error(err)
				}
			}()
			cfg := config(t)
			cfg.MaxTurns = tt.maxTurns
			e := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				switch {
				case tt.status != 0:
					http.Error(w, "fixture failure", tt.status)
				case tt.accepted:
					emit(w, submit("done", "complete"))
				default:
					emit(w)
				}
			}, cfg)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.canceled {
				cancel()
			}
			_, err := e.Execute(ctx, request{}, nil)
			if (err == nil) != tt.accepted {
				t.Fatalf("error: got = %v, want success = %v", err, tt.accepted)
			}
			var data metricdata.ResourceMetrics
			if err := reader.Collect(t.Context(), &data); err != nil {
				t.Fatal(err)
			}
			var count uint64
			var turns, limit int64
			for _, scope := range data.ScopeMetrics {
				for _, metric := range scope.Metrics {
					switch metric.Name {
					case "genai.agent.turns":
						for _, point := range metric.Data.(metricdata.Histogram[int64]).DataPoints {
							count += point.Count
							turns += point.Sum
						}
					case "genai.agent.turn_limit_exceeded":
						for _, point := range metric.Data.(metricdata.Sum[int64]).DataPoints {
							limit += point.Value
						}
					}
				}
			}
			if count != 1 || turns != tt.wantTurns || limit != tt.wantLimit {
				t.Errorf("turn metrics: got = (%d, %d, %d), want = (1, %d, %d)", count, turns, limit, tt.wantTurns, tt.wantLimit)
			}
		})
	}
}

// TestMaxTurnsWrapsSentinel pins that a run whose every turn is usable but
// never submits ends with ErrMaxTurns: callers branch on it with errors.Is.
func TestMaxTurnsWrapsSentinel(t *testing.T) {
	t.Parallel()
	const maxTurns = 2
	var requests atomic.Int32
	cfg := config(t)
	cfg.MaxTurns = maxTurns
	e := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		n := requests.Add(1)
		emit(w, call(fmt.Sprint("work_", n), "work", `{"reasoning":"keep digging"}`))
	}, cfg)
	tools := map[string]toolcall.Tool[answer]{"work": {Def: toolcall.Definition{Name: "work"}, Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[answer], *answer) map[string]any {
		return map[string]any{"ok": true}
	}}}
	_, err := e.Execute(t.Context(), request{}, tools)
	if !errors.Is(err, agentexecutor.ErrMaxTurns) {
		t.Fatalf("error: got = %v, want one wrapping ErrMaxTurns", err)
	}
	if got, want := err.Error(), fmt.Sprintf("agent exceeded maximum conversation turns (%d)", maxTurns); got != want {
		t.Errorf("error text: got = %q, want = %q", got, want)
	}
	if got := requests.Load(); got != maxTurns {
		t.Errorf("provider requests: got = %d, want = %d", got, maxTurns)
	}
}

// recordingTracer keeps the last trace it records, and counts them.
type recordingTracer struct {
	trace *agenttrace.Trace[answer]
	count int
}

func (r *recordingTracer) NewTrace(ctx context.Context, prompt string, opts ...agenttrace.StartTraceOption) *agenttrace.Trace[answer] {
	return agenttrace.NewDefaultTracer[answer](ctx).NewTrace(ctx, prompt, opts...)
}
func (r *recordingTracer) RecordTrace(trace *agenttrace.Trace[answer]) {
	r.trace = trace
	r.count++
}

func TestTraceUsageAttributionAndOpaqueRedaction(t *testing.T) {
	t.Parallel()
	e := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		emit(w, map[string]any{"type": "reasoning", "id": "r", "summary": []any{}, "encrypted_content": "private-canary"}, submit("s", "done"))
	}, config(t))
	tracer := new(recordingTracer)
	_, err := e.Execute(agenttrace.WithTracer[answer](t.Context(), tracer), request{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tracer.trace == nil || len(tracer.trace.Turns) != 1 {
		t.Fatal("missing turn trace")
	}
	turn := tracer.trace.Turns[0]
	if turn.InputTokens != 100 || turn.OutputTokens != 30 || turn.ReasoningTokens != 10 || turn.CacheReadTokens != 20 || turn.CacheCreationTokens != 50 || turn.Protocol != "openai-responses" || turn.Provider != "aws.bedrock" {
		t.Fatalf("turn=%+v", turn)
	}
	payload, err := safePayload(map[string]any{"input": []any{map[string]any{"type": "reasoning", "encrypted_content": "private-canary"}}, "text": "visible"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "private-canary") || !strings.Contains(string(b), "visible") {
		t.Fatalf("payload=%s", b)
	}
}

func TestInvalidConfiguration(t *testing.T) {
	t.Parallel()
	for _, edit := range []func(*Config[answer]){
		func(c *Config[answer]) { c.UserPrompt = nil }, func(c *Config[answer]) { c.Model = " " },
		func(c *Config[answer]) { c.Attribution.ProviderName = "" }, func(c *Config[answer]) { c.Attribution.Protocol = "openai-chat-completions" },
		func(c *Config[answer]) { c.MaxTurns = -1 }, func(c *Config[answer]) { c.MaxTokens = -1 }, func(c *Config[answer]) { c.ToolCallConcurrency = -1 },
		func(c *Config[answer]) { c.Effort = "invalid" }, func(c *Config[answer]) { c.ResultValidators = []callbacks.ResultValidator[answer]{nil} },
		func(c *Config[answer]) { c.Submit.OmitPayloadFields = []string{"unknown"} },
	} {
		cfg := config(t)
		edit(&cfg)
		if _, err := New[request](responses.ResponseService{}, cfg); err == nil {
			t.Error("invalid config accepted")
		}
	}
}

func TestValidatorFailureAbortsWithoutContinuation(t *testing.T) {
	t.Parallel()
	cfg := config(t)
	want := errors.New("fixture validator failed")
	cfg.ResultValidators = []callbacks.ResultValidator[answer]{func(context.Context, answer, string) ([]callbacks.Finding, error) { return nil, want }}
	n := 0
	e := serve(t, func(w http.ResponseWriter, _ *http.Request) { n++; emit(w, submit("s", "done")) }, cfg)
	_, err := e.Execute(t.Context(), request{}, nil)
	if !errors.Is(err, want) || n != 1 {
		t.Fatalf("err=%v requests=%d", err, n)
	}
}

func emitEvents(w http.ResponseWriter, types ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, typ := range types {
		_, _ = fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q}\n\n", typ, typ)
	}
}

// Providers stream event types openai-go does not decode yet; an unknown
// incremental event must not fail a turn that ends in a valid completion. Each
// unknown type is logged once, truncated to 128 bytes, and only the first 8
// distinct types in a stream are logged. Types openai-go decodes, such as the
// reasoning-text events gpt-5.5-cyber-preview sends, are not logged.
func TestUnknownStreamEventsAreConsumed(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 200)
	e := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		emitEvents(w, "response.queued", "response.created",
			"response.reasoning_text.delta", "response.reasoning_text.delta", "response.reasoning_text.done",
			"response.output_text.annotation.added", "response.custom_tool_call_input.delta", "response.web_search_call.searching",
			"response.bogus_keepalive", "response.bogus_keepalive", long,
			"response.bogus_0", "response.bogus_1", "response.bogus_2", "response.bogus_3", "response.bogus_4", "response.bogus_5", "response.bogus_6")
		emitEffort(w, "xhigh")
	}, config(t))
	logs := new(bytes.Buffer)
	ctx := clog.WithLogger(t.Context(), clog.New(slog.NewJSONHandler(logs, nil)))
	if _, err := e.Execute(ctx, request{}, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	got := map[string]int{}
	for line := range strings.Lines(logs.String()) {
		var rec struct{ Msg, Type string }
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec.Msg == "Consuming unknown Responses stream event type" {
			got[rec.Type]++
		}
	}
	want := map[string]int{
		"response.bogus_keepalive": 1, long[:128]: 1,
		"response.bogus_0": 1, "response.bogus_1": 1, "response.bogus_2": 1, "response.bogus_3": 1,
		"response.bogus_4": 1, "response.bogus_5": 1,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("unknown event logs (-want, +got):\n%s", diff)
	}
}

// Consuming unknown events never stands in for a completion: a stream of only
// unknown events fails the turn.
func TestOnlyUnknownStreamEventsFail(t *testing.T) {
	t.Parallel()
	e := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		emitEvents(w, "response.bogus_delta", "response.bogus_keepalive")
	}, config(t))
	if _, err := e.Execute(t.Context(), request{}, nil); err == nil || !strings.Contains(err.Error(), "ended without a completed response") {
		t.Fatalf("Execute: got = %v, want = stream ended without a completed response", err)
	}
}
