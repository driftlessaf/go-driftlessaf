/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package toolcall

import (
	"context"
	"errors"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
)

func TestResolveFindingWithReply(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		body     any
		combined bool
		fail     bool
		wantErr  bool
	}{
		{name: "combined disposition", body: "Fixed the bounds check.", combined: true},
		{name: "reply is bounded", body: strings.Repeat("a", maxFindingReplyBytes+20), combined: true},
		{name: "body unavailable", body: "Fixed.", wantErr: true},
		{name: "invalid body", body: 42, combined: true, wantErr: true},
		{name: "null body", body: nil, combined: true, wantErr: true},
		{name: "combined callback failure", body: "Fixed.", combined: true, fail: true, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var combinedCalls, bareCalls int
			cb := callbacks.FindingCallbacks{Resolve: func(context.Context, string) error { bareCalls++; return nil }}
			if tc.combined {
				cb.ResolveWithReply = func(_ context.Context, id, body string) error {
					combinedCalls++
					if id != "PRRT_a" {
						t.Errorf("identifier: got = %q, want PRRT_a", id)
					}
					if len(body) > maxFindingReplyBytes {
						t.Errorf("body length: got = %d, want at most %d", len(body), maxFindingReplyBytes)
					}
					if tc.fail {
						return errors.New("thread unavailable")
					}
					return nil
				}
			}
			tool := findingToolDefs[string](cb)["resolve_finding"]
			trace, _ := agenttrace.StartTrace[string](t.Context(), "test")
			response := tool.Handler(t.Context(), ToolCall{ID: "resolve", Name: "resolve_finding", Args: map[string]any{"identifier": "PRRT_a", "body": tc.body}}, trace, nil)
			_, gotErr := response["error"]
			if gotErr != tc.wantErr {
				t.Fatalf("response: got = %v, want error = %t", response, tc.wantErr)
			}
			if bareCalls != 0 {
				t.Errorf("bare resolution calls: got = %d, want 0", bareCalls)
			}
			if !tc.wantErr && (combinedCalls != 1 || response["replied"] != true || response["resolved"] != true) {
				t.Errorf("combined response: got = %v, calls = %d", response, combinedCalls)
			}
		})
	}
}

func TestResolveFindingCapabilities(t *testing.T) {
	tests := []struct {
		name         string
		cb           callbacks.FindingCallbacks
		bodyRequired bool
		hasBody      bool
	}{
		{name: "legacy", cb: callbacks.FindingCallbacks{Resolve: func(context.Context, string) error { return nil }}},
		{name: "combined only", cb: callbacks.FindingCallbacks{ResolveWithReply: func(context.Context, string, string) error { return nil }}, hasBody: true, bodyRequired: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tool, ok := findingToolDefs[string](tc.cb)["resolve_finding"]
			if !ok {
				t.Fatal("resolve_finding not registered")
			}
			var body *Parameter
			for i := range tool.Def.Parameters {
				if tool.Def.Parameters[i].Name == "body" {
					body = &tool.Def.Parameters[i]
				}
			}
			if (body != nil) != tc.hasBody {
				t.Fatalf("body parameter: got = %v, want present = %t", body, tc.hasBody)
			}
			if body != nil && body.Required != tc.bodyRequired {
				t.Errorf("body required: got = %t, want %t", body.Required, tc.bodyRequired)
			}
			trace, _ := agenttrace.StartTrace[string](t.Context(), "test")
			response := tool.Handler(t.Context(), ToolCall{ID: "resolve", Name: "resolve_finding", Args: map[string]any{"identifier": "PRRT_a"}}, trace, nil)
			_, gotErr := response["error"]
			if gotErr != tc.bodyRequired {
				t.Errorf("identifier-only response: got = %v, want error = %t", response, tc.bodyRequired)
			}
		})
	}
}

func TestResolveFindingLegacyDescription(t *testing.T) {
	cb := callbacks.FindingCallbacks{
		Resolve: func(context.Context, string) error { return nil },
		Reply:   func(context.Context, string, string) error { return nil },
	}
	want := "Resolve a finding after addressing the feedback. Only works for review thread findings, not CI checks or review bodies. The resolution is applied once your change has been pushed; a run that pushes no change leaves the thread open. Reply to the finding with reply_to_finding first: a thread is resolved only with that disposition on it."
	if got := findingToolDefs[string](cb)["resolve_finding"].Def.Description; got != want {
		t.Errorf("legacy description: got = %q, want %q", got, want)
	}
}
