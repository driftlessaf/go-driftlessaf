/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package responsesexecutor

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
)

// TestToolPanicFailsTheRun: in a turn of submit and a tool whose handler
// panics, the run fails with an error naming the tool, and the submission is
// not reviewed. The handler runs on a pool goroutine, where a panic nothing
// recovers would end the test binary.
func TestToolPanicFailsTheRun(t *testing.T) {
	reviewed := false
	cfg := config(t)
	cfg.ToolCallConcurrency = 1
	cfg.ResultValidators = []callbacks.ResultValidator[answer]{func(context.Context, answer, string) ([]callbacks.Finding, error) {
		reviewed = true
		return nil, nil
	}}
	e := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		emit(w, submit("s", "done"), call("panics", "panics", `{}`))
	}, cfg)

	tools := map[string]toolcall.Tool[answer]{"panics": {
		Def: toolcall.Definition{Name: "panics", Description: "panics"},
		Handler: func(context.Context, toolcall.ToolCall, *agenttrace.Trace[answer], *answer) map[string]any {
			panic("boom")
		},
	}}

	_, err := e.Execute(t.Context(), request{}, tools)
	if want := `tool "panics" panicked: boom`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Execute: got err = %v, want one holding %q", err, want)
	}
	if reviewed {
		t.Error("the submission was reviewed after a sibling call panicked")
	}
}
