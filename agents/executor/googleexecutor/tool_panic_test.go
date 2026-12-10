/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package googleexecutor_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/googleexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/agents/toolcall/googletool"
	"google.golang.org/genai"
)

// submitAndPanicTurnJSON calls submit_result, then a tool whose handler
// panics, in one turn.
const submitAndPanicTurnJSON = `{
	"candidates":[{"content":{"parts":[
		{"functionCall":{"id":"call_submit","name":"submit_result","args":{"answer":"done"}}},
		{"functionCall":{"id":"call_panics","name":"panics","args":{}}}
	]}}],
	"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}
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
	exec, err := googleexecutor.New[errCapRequest, errCapResponse](
		newTestClient(t, srv.URL),
		prompt,
		googleexecutor.WithToolCallConcurrency[errCapRequest, errCapResponse](1),
		googleexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](func() (googletool.SubmitMetadata[errCapResponse], error) {
			return googletool.SubmitMetadata[errCapResponse]{
				Definition: &genai.FunctionDeclaration{Name: "submit_result"},
				Handler: func(_ context.Context, call *genai.FunctionCall, _ *agenttrace.Trace[errCapResponse]) toolcall.SubmitOutcome[errCapResponse] {
					answer, _ := call.Args["answer"].(string)
					return toolcall.SubmitOutcome[errCapResponse]{Accepted: true, Response: errCapResponse{Answer: answer}, ToolResult: map[string]any{"success": true}}
				},
			}, nil
		}),
		googleexecutor.WithResultValidator[errCapRequest, errCapResponse](func(context.Context, errCapResponse, string) ([]callbacks.Finding, error) {
			reviewed = true
			return nil, nil
		}),
		googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = exec.Execute(t.Context(), errCapRequest{}, panicsTools())
	if want := `tool "panics" panicked: boom`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Execute: got err = %v, want one holding %q", err, want)
	}
	if reviewed {
		t.Error("the submission was reviewed after a sibling call panicked")
	}
}

// TestSeedToolPanicFailsTheRun: a seed call whose handler panics fails the run
// with an error naming the tool, and no turn runs. Seed calls run on the
// caller's goroutine, so without the guard the panic would reach the caller of
// Execute.
func TestSeedToolPanicFailsTheRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a turn ran after the seed call panicked")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, submitAndPanicTurnJSON)
	}))
	t.Cleanup(srv.Close)

	prompt, err := promptbuilder.NewPrompt("test prompt")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	exec, err := googleexecutor.New[errCapRequest, errCapResponse](
		newTestClient(t, srv.URL),
		prompt,
		googleexecutor.WithoutCacheControl[errCapRequest, errCapResponse](),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = exec.Execute(t.Context(), errCapRequest{}, panicsTools(),
		&genai.FunctionCall{ID: "call_seed", Name: "panics", Args: map[string]any{}})
	if want := `tool "panics" panicked: boom`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Execute: got err = %v, want one holding %q", err, want)
	}
}

// panicsTools registers one tool, panics, whose handler panics with "boom".
func panicsTools() map[string]googletool.Metadata[errCapResponse] {
	return map[string]googletool.Metadata[errCapResponse]{"panics": googletool.FromTool(toolcall.Tool[errCapResponse]{
		Def: toolcall.Definition{Name: "panics", Description: "panics"},
		Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[errCapResponse], *errCapResponse) map[string]any {
			panic("boom")
		},
	})}
}
