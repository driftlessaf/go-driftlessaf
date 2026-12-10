/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package claudeexecutor_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/submitresult"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/agents/toolcall/claudetool"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// TestToolPanicFailsTheRun: in a turn of submit and a tool whose handler
// panics, the run fails with an error naming the tool, and the submission is
// not reviewed. The handler runs on a pool goroutine, where a panic nothing
// recovers would end the test binary.
func TestToolPanicFailsTheRun(t *testing.T) {
	srv := newValidatingAnthropicServer(t, func(int, []byte) []string {
		blocks := toolUseBlockSSE(t, 0, "toolu_submit", "submit_result", submitInput("done"))
		blocks = append(blocks, toolUseBlockSSE(t, 1, "toolu_panics", "panics", map[string]any{"reasoning": "r"})...)
		return wrapTurn("msg_01", blocks...)
	})

	reviewed := false

	prompt, err := promptbuilder.NewPrompt("go")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	exec, err := claudeexecutor.New[errCapRequest, errCapResponse](
		anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)),
		prompt,
		claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		claudeexecutor.WithMaxTurns[errCapRequest, errCapResponse](5),
		claudeexecutor.WithToolCallConcurrency[errCapRequest, errCapResponse](1),
		claudeexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](submitresult.ClaudeToolForResponse[errCapResponse]),
		claudeexecutor.WithResultValidator[errCapRequest, errCapResponse](func(context.Context, errCapResponse, string) ([]callbacks.Finding, error) {
			reviewed = true
			return nil, nil
		}),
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
	srv := newValidatingAnthropicServer(t, func(int, []byte) []string {
		t.Error("a turn ran after the seed call panicked")
		return wrapTurn("msg_01", toolUseBlockSSE(t, 0, "toolu_submit", "submit_result", submitInput("done"))...)
	})

	prompt, err := promptbuilder.NewPrompt("go")
	if err != nil {
		t.Fatalf("NewPrompt: %v", err)
	}
	exec, err := claudeexecutor.New[errCapRequest, errCapResponse](
		anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)),
		prompt,
		claudeexecutor.WithRetryConfig[errCapRequest, errCapResponse](fastRetry(0)),
		claudeexecutor.WithMaxTurns[errCapRequest, errCapResponse](5),
		claudeexecutor.WithSubmitResultProvider[errCapRequest, errCapResponse](submitresult.ClaudeToolForResponse[errCapResponse]),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = exec.Execute(t.Context(), errCapRequest{}, panicsTools(),
		anthropic.ToolUseBlock{ID: "toolu_seed", Name: "panics", Input: json.RawMessage(`{"reasoning":"r"}`)})
	if want := `tool "panics" panicked: boom`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Execute: got err = %v, want one holding %q", err, want)
	}
}

// panicsTools registers one tool, panics, whose handler panics with "boom".
func panicsTools() map[string]claudetool.Metadata[errCapResponse] {
	return map[string]claudetool.Metadata[errCapResponse]{"panics": claudetool.FromTool(toolcall.Tool[errCapResponse]{
		Def: toolcall.Definition{Name: "panics", Description: "panics"},
		Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[errCapResponse], *errCapResponse) map[string]any {
			panic("boom")
		},
	})}
}
