/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package claudeexecutor_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/checkpoint"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/submitresult"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/claudetool"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/google/go-cmp/cmp"
)

func TestExecutorRecordsProducedTestInvocations(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enabled     bool
		concurrency int
	}{
		{name: "default off sequential", concurrency: 1},
		{name: "default off concurrent", concurrency: 4},
		{name: "enabled sequential", enabled: true, concurrency: 1},
		{name: "enabled concurrent", enabled: true, concurrency: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			results := map[string]map[string]any{
				"seed-created":  {"test_id": 7, "subject": "build", "status": "completed"},
				"created-build": {"test_id": 17, "subject": "build", "status": "running"},
				"created-oracle": {"test_id": 18, "subject": "oracle", "status": "completed", "execution_error": "runner fault",
					"tests": []map[string]any{{"test": "unit", "cell": "a", "status": "failed"}, {"test": "unit", "cell": "b", "status": "error"}}},
				"created-resumed": {"test_id": 19, "subject": "build", "status": "completed"},
				"refused":         {"error": "selection refused"},
				"wait-first":      {"test_id": 17, "subject": "build", "status": "running"},
				"wait-before-ask": {"test_id": 17, "subject": "build", "status": "completed"},
				"kill-before-ask": {"test_id": 18, "subject": "oracle", "status": "completed"},
				"wait-resumed":    {"test_id": 18, "subject": "oracle", "status": "completed"},
				"kill-resumed":    {"test_id": 19, "subject": "build", "status": "completed"},
			}
			var mu sync.Mutex
			calls := make(map[string]int, len(results))
			tools := make(map[string]claudetool.Metadata[errCapResponse], 3)
			for _, name := range []string{"run_test", "wait_test", "kill_test"} {
				tools[name] = claudetool.FromTool(toolcall.Tool[errCapResponse]{
					Def: toolcall.Definition{Name: name, Description: name, AfterSiblings: name == "run_test"},
					Handler: func(_ context.Context, call toolcall.ToolCall, _ *agenttrace.Trace[errCapResponse], _ *errCapResponse) map[string]any {
						mu.Lock()
						calls[call.ID]++
						mu.Unlock()
						return results[call.ID]
					},
				})
			}
			block := func(index int, id, name string) []string {
				return toolUseBlockSSE(t, index, id, name, map[string]any{"reasoning": "requested ID is not execution identity", "test_id": 999})
			}
			srv := newValidatingAnthropicServer(t, func(n int, _ []byte) []string {
				var blocks []string
				switch n {
				case 1:
					for i, call := range []struct{ id, name string }{{"created-build", "run_test"}, {"created-oracle", "run_test"}, {"refused", "run_test"}, {"wait-first", "wait_test"}} {
						blocks = append(blocks, block(i, call.id, call.name)...)
					}
				case 2:
					blocks = append(blocks, block(0, "wait-before-ask", "wait_test")...)
					blocks = append(blocks, block(1, "kill-before-ask", "kill_test")...)
					blocks = append(blocks, toolUseBlockSSE(t, 2, "ask", askAFriendToolName, map[string]any{"question": "continue?"})...)
				case 3:
					for i, call := range []struct{ id, name string }{{"created-resumed", "run_test"}, {"wait-resumed", "wait_test"}, {"kill-resumed", "kill_test"}} {
						blocks = append(blocks, block(i, call.id, call.name)...)
					}
				case 4:
					blocks = toolUseBlockSSE(t, 0, "submit", "submit_result", submitInput("done"))
				default:
					t.Errorf("unexpected provider request %d", n)
				}
				return wrapTurn(fmt.Sprintf("msg_%d", n), blocks...)
			})
			exec, err := claudeexecutor.New[errCapRequest, errCapResponse](
				anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)),
				promptbuilder.MustNewPrompt("go"),
				claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
				claudeexecutor.WithMaxTurns[errCapRequest, errCapResponse](8),
				claudeexecutor.WithToolCallConcurrency[errCapRequest, errCapResponse](tc.concurrency),
				claudeexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](submitresult.ClaudeToolForResponse[errCapResponse]),
				claudeexecutor.WithSuspendTool[errCapRequest, errCapResponse](askAFriendProvider()),
			)
			if err != nil {
				t.Fatal(err)
			}
			tracer := &recordingTracer{}
			ctx := agenttrace.WithTracer[errCapResponse](t.Context(), tracer)
			ctx = agenttrace.WithPayloadsEnabled(ctx, false)
			if tc.enabled {
				ctx = agenttrace.WithTestInvocationRecording(ctx, true)
			}
			_, err = exec.Execute(ctx, errCapRequest{}, tools, anthropic.ToolUseBlock{ID: "seed-created", Name: "run_test", Input: json.RawMessage(`{"reasoning":"seed"}`)})
			susp, ok := checkpoint.AsSuspension(err)
			if !ok {
				t.Fatalf("Execute: got %v, want suspension", err)
			}
			outcome, err := exec.(claudeexecutor.Resumer[errCapRequest, errCapResponse]).Resume(ctx, susp.Envelope, map[string]string{"ask": "continue"}, tools)
			if err != nil || outcome.Answer != "done" {
				t.Fatalf("Resume: got %+v, %v; want done, nil", outcome, err)
			}
			if len(tracer.traces) != 2 {
				t.Fatalf("traces: got %d, want 2", len(tracer.traces))
			}
			for id := range results {
				if calls[id] != 1 {
					t.Errorf("handler %q ran %d times, want 1", id, calls[id])
				}
			}
			if len(calls) != len(results) {
				t.Errorf("handler calls: got %v, want only fixture calls", calls)
			}
			want := map[int][]agenttrace.ProducedTestInvocation{}
			if tc.enabled {
				want[0] = []agenttrace.ProducedTestInvocation{{ToolCallID: "created-build", TestID: 17, Subject: "build"}, {ToolCallID: "created-oracle", TestID: 18, Subject: "oracle"}}
				want[2] = []agenttrace.ProducedTestInvocation{{ToolCallID: "created-resumed", TestID: 19, Subject: "build"}}
			}
			seen := make(map[int]struct{}, 4)
			var input, output int64
			for _, trace := range tracer.traces {
				for _, turn := range trace.Turns {
					if diff := cmp.Diff(want[turn.Index], turn.ProducedTestInvocations); diff != "" {
						t.Errorf("originating turn %d (-want +got):\n%s", turn.Index, diff)
					}
					if _, ok := seen[turn.Index]; ok {
						t.Errorf("turn %d recorded twice", turn.Index)
					}
					seen[turn.Index] = struct{}{}
					input += turn.InputTokens
					output += turn.OutputTokens
				}
				encoded, err := json.Marshal(trace)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(encoded), "runner fault") || strings.Contains(string(encoded), "requested ID is not execution identity") {
					t.Error("identity capture leaked tool payloads")
				}
				var exported struct {
					Turns []map[string]json.RawMessage `json:"turns"`
				}
				if err := json.Unmarshal(encoded, &exported); err != nil {
					t.Fatal(err)
				}
				for _, turn := range exported.Turns {
					var index int
					if err := json.Unmarshal(turn["index"], &index); err != nil {
						t.Fatal(err)
					}
					raw, present := turn["produced_test_invocations"]
					if present != (len(want[index]) > 0) {
						t.Errorf("turn %d association key present=%t", index, present)
					}
					var associations []agenttrace.ProducedTestInvocation
					if present {
						if err := json.Unmarshal(raw, &associations); err != nil {
							t.Fatal(err)
						}
					}
					if diff := cmp.Diff(want[index], associations); diff != "" {
						t.Errorf("exported turn %d (-want +got):\n%s", index, diff)
					}
				}
			}
			if len(seen) != 4 || input != 40 || output != 4 {
				t.Errorf("turns=%v tokens=%d/%d, want turns 0-3 and tokens 40/4", seen, input, output)
			}
		})
	}
}
