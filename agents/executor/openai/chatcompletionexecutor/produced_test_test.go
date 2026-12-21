/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package chatcompletionexecutor_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/openaistool"
	"github.com/google/go-cmp/cmp"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"
)

func TestExecutorRecordsProducedTestIdentities(t *testing.T) {
	results := map[string]map[string]any{
		"created-build": {"test_id": 17, "subject": "build", "status": "running"},
		"created-oracle": {"test_id": 18, "subject": "oracle", "status": "completed", "execution_error": "runner fault",
			"tests": []map[string]any{{"test": "unit", "cell": "a", "status": "failed"}, {"test": "unit", "cell": "b", "status": "error", "fault_phase": "stage"}}},
		"created-cancelled": {"test_id": 19, "subject": "build", "status": "completed", "execution_error": "context canceled"},
		"refused":           {"error": "selection refused"},
		"wait-echo":         {"test_id": 17, "subject": "build", "status": "completed"},
		"kill-echo":         {"test_id": 18, "subject": "oracle", "status": "completed"},
	}
	var calls []map[string]any
	for _, call := range []struct{ id, name string }{
		{"created-build", "run_test"}, {"created-oracle", "run_test"}, {"created-cancelled", "run_test"},
		{"refused", "run_test"}, {"wait-echo", "wait_test"}, {"kill-echo", "kill_test"},
	} {
		calls = append(calls, map[string]any{"id": call.id, "type": "function", "function": map[string]any{
			"name": call.name, "arguments": `{"test_id":999,"reasoning":"requested ID is not execution identity"}`,
		}})
	}
	raw, err := json.Marshal(map[string]any{
		"id": "completion", "object": "chat.completion", "model": "model",
		"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "content": "", "tool_calls": calls}}},
		"usage":   map[string]any{"prompt_tokens": 13, "completion_tokens": 7, "total_tokens": 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		enabled bool
		want    []agenttrace.ProducedTestInvocation
	}{
		{name: "schema rollout disabled by default"},
		{name: "actual handler response not requested IDs or echoes", enabled: true, want: []agenttrace.ProducedTestInvocation{
			{ToolCallID: "created-build", TestID: 17, Subject: "build"},
			{ToolCallID: "created-cancelled", TestID: 19, Subject: "build"},
			{ToolCallID: "created-oracle", TestID: 18, Subject: "oracle"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newValidatingOpenAIServer(t, func(reqNum int, _ []byte) string {
				if reqNum == 1 {
					return string(raw)
				}
				return turn2SubmitJSON
			})
			client := openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("fixture"), option.WithMaxRetries(0))
			prompt, err := promptbuilder.NewPrompt("go")
			if err != nil {
				t.Fatal(err)
			}
			tools := make(map[string]openaistool.Metadata[errCapResponse], 3)
			for _, name := range []string{"run_test", "wait_test", "kill_test"} {
				tools[name] = openaistool.FromTool(toolcall.Tool[errCapResponse]{
					Def: toolcall.Definition{Name: name, Description: name},
					Handler: func(_ context.Context, call toolcall.ToolCall, _ *agenttrace.Trace[errCapResponse], _ *errCapResponse) map[string]any {
						return results[call.ID]
					},
				})
			}
			submit := func() (openaistool.SubmitMetadata[errCapResponse], error) {
				return openaistool.SubmitMetadata[errCapResponse]{
					Definition: openai.ChatCompletionFunctionToolParam{Function: shared.FunctionDefinitionParam{Name: "submit_result"}},
					Handler: func(context.Context, openai.ChatCompletionMessageToolCallUnion, *agenttrace.Trace[errCapResponse]) toolcall.SubmitOutcome[errCapResponse] {
						return toolcall.SubmitOutcome[errCapResponse]{Accepted: true, Response: errCapResponse{Answer: "done"}, ToolResult: map[string]any{"success": true}}
					},
				}, nil
			}
			exec, err := chatcompletionexecutor.New[errCapRequest, errCapResponse](client, prompt,
				chatcompletionexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](submit),
				chatcompletionexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
				chatcompletionexecutor.WithMaxTurns[errCapRequest, errCapResponse](5),
			)
			if err != nil {
				t.Fatal(err)
			}
			tracer := &recordingTracer{}
			ctx := agenttrace.WithTracer[errCapResponse](t.Context(), tracer)
			if tc.enabled {
				ctx = agenttrace.WithTestInvocationRecording(ctx, true)
			}
			if _, err := exec.Execute(ctx, errCapRequest{}, tools); err != nil {
				t.Fatal(err)
			}
			if len(tracer.traces) != 1 || len(tracer.traces[0].Turns) != 2 {
				t.Fatalf("traces: got = %+v, want one two-turn trace", tracer.traces)
			}
			turn := tracer.traces[0].Turns[0]
			if diff := cmp.Diff(tc.want, turn.ProducedTestInvocations); diff != "" {
				t.Errorf("produced identities (-want +got):\n%s", diff)
			}
			if turn.InputTokens != 13 || turn.OutputTokens != 7 {
				t.Errorf("unassigned turn tokens: got = %d/%d, want = 13/7", turn.InputTokens, turn.OutputTokens)
			}
			if len(tracer.traces[0].Turns[1].ProducedTestInvocations) != 0 {
				t.Error("terminal turn inherited another turn's identities")
			}
			encoded, err := json.Marshal(tracer.traces[0])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "runner fault") || strings.Contains(string(encoded), "requested ID is not execution identity") {
				t.Error("identity capture leaked tool payloads")
			}
		})
	}
}
