/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package chatcompletionexecutor_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/openai/chatcompletionexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/agents/toolcall/openaistool"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"
)

// submitAndPanicTurnJSON calls submit_result, then a tool whose handler
// panics, in one turn.
const submitAndPanicTurnJSON = `{
  "id": "chatcmpl-1",
  "object": "chat.completion",
  "created": 1,
  "model": "test-model",
  "choices": [{
    "index": 0,
    "finish_reason": "tool_calls",
    "message": {
      "role": "assistant",
      "content": "",
      "tool_calls": [
        {"id": "call_submit", "type": "function", "function": {"name": "submit_result", "arguments": "{}"}},
        {"id": "call_panics", "type": "function", "function": {"name": "panics", "arguments": "{}"}}
      ]
    }
  }],
  "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}
}`

// TestToolPanicFailsTheRun: in a turn of submit and a tool whose handler
// panics, the run fails with an error naming the tool, and the submission is
// not reviewed. The handler runs on a pool goroutine, where a panic nothing
// recovers would end the test binary.
func TestToolPanicFailsTheRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, submitAndPanicTurnJSON)
	}))
	t.Cleanup(srv.Close)

	reviewed := false
	prompt, err := promptbuilder.NewPrompt("test prompt")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	exec, err := chatcompletionexecutor.New[errCapRequest, errCapResponse](
		openai.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)),
		prompt,
		chatcompletionexecutor.WithToolCallConcurrency[errCapRequest, errCapResponse](1),
		chatcompletionexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](func() (openaistool.SubmitMetadata[errCapResponse], error) {
			return openaistool.SubmitMetadata[errCapResponse]{
				Definition: openai.ChatCompletionFunctionToolParam{Function: shared.FunctionDefinitionParam{Name: "submit_result"}},
				Handler: func(context.Context, openai.ChatCompletionMessageToolCallUnion, *agenttrace.Trace[errCapResponse]) toolcall.SubmitOutcome[errCapResponse] {
					return toolcall.SubmitOutcome[errCapResponse]{Accepted: true, Response: errCapResponse{Answer: "done"}, ToolResult: map[string]any{"success": true}}
				},
			}, nil
		}),
		chatcompletionexecutor.WithResultValidator[errCapRequest, errCapResponse](func(context.Context, errCapResponse, string) ([]callbacks.Finding, error) {
			reviewed = true
			return nil, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	tools := map[string]openaistool.Metadata[errCapResponse]{"panics": openaistool.FromTool(toolcall.Tool[errCapResponse]{
		Def: toolcall.Definition{Name: "panics", Description: "panics"},
		Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[errCapResponse], *errCapResponse) map[string]any {
			panic("boom")
		},
	})}

	_, err = exec.Execute(t.Context(), errCapRequest{}, tools)
	if want := `tool "panics" panicked: boom`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Execute: got err = %v, want one holding %q", err, want)
	}
	if reviewed {
		t.Error("the submission was reviewed after a sibling call panicked")
	}
}
