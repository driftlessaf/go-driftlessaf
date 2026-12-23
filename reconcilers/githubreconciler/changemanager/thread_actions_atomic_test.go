/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
)

func TestResolveWithReplyPublication(t *testing.T) {
	tests := []struct {
		name, identifier, body    string
		committed, owned, wantErr bool
		want                      []string
	}{
		{name: "published fix", identifier: "PRRT_a", body: "Fixed the bound.", committed: true, want: []string{"reply:PRRT_a", "resolve:PRRT_a"}},
		{name: "no commit", identifier: "PRRT_a", body: "Fixed the bound."},
		{name: "reviewer-owned published fix", identifier: "PRRT_a", body: "Fixed the bound.", owned: true, committed: true, want: []string{"reply:PRRT_a"}},
		{name: "reviewer-owned no commit", identifier: "PRRT_a", body: "Fixed the bound.", owned: true},
		{name: "unknown thread", identifier: "PRRT_foreign", body: "Fixed.", committed: true, wantErr: true},
		{name: "review body", identifier: reviewBodyIdentifierPrefix + "1", body: "Fixed.", committed: true, wantErr: true},
		{name: "conversation", identifier: conversationIdentifierPrefix + "1", body: "Fixed.", committed: true, wantErr: true},
		{name: "CI check", identifier: "ci", body: "Fixed.", committed: true, wantErr: true},
		{name: "mention-only disposition", identifier: "PRRT_a", body: "@maintainer Fixed the bound.", committed: true, wantErr: true},
		{name: "empty disposition", identifier: "PRRT_a", body: " \x00 ", committed: true, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := &mutationRecorder{threads: []string{"PRRT_a"}}
			s := &Session[testData]{manager: &CM[testData]{findingReplies: true, combinedFindingResolution: true}, gqlClient: newTestGraphQLClient(t, recordMutations(rec)), findings: []callbacks.Finding{
				{Kind: callbacks.FindingKindReview, Identifier: "PRRT_a"},
				{Kind: callbacks.FindingKindReview, Identifier: reviewBodyIdentifierPrefix + "1"},
				{Kind: callbacks.FindingKindReview, Identifier: conversationIdentifierPrefix + "1"},
				{Kind: callbacks.FindingKindCICheck, Identifier: "ci"},
			}}
			if tc.owned {
				s.reviewerOwnedThreads = map[string]struct{}{"PRRT_a": {}}
			}
			provider := toolcall.NewFindingToolsProvider(toolcall.NewEmptyToolsProvider[string]())
			tools, err := provider.Tools(t.Context(), toolcall.NewFindingTools(toolcall.EmptyTools{}, s.FindingCallbacks()))
			if err != nil {
				t.Fatal(err)
			}
			trace, _ := agenttrace.StartTrace[string](t.Context(), "test")
			response := tools["resolve_finding"].Handler(t.Context(), toolcall.ToolCall{ID: "fix", Name: "resolve_finding", Args: map[string]any{"identifier": tc.identifier, "body": tc.body}}, trace, nil)
			_, gotErr := response["error"]
			if gotErr != tc.wantErr {
				t.Fatalf("response: got = %v, want error = %t", response, tc.wantErr)
			}
			if len(rec.calls) != 0 {
				t.Fatalf("mutations before publication: %v", rec.calls)
			}
			s.flushThreadActions(t.Context(), tc.committed)
			if !slices.Equal(rec.calls, tc.want) {
				t.Errorf("mutations: got = %v, want %v", rec.calls, tc.want)
			}
		})
	}
}

func TestResolveWithReplyConcurrentRetries(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(fmt.Sprintf("reviewer owned %t", owned), func(t *testing.T) {
			rec := &mutationRecorder{threads: []string{"PRRT_a"}}
			s := &Session[testData]{manager: &CM[testData]{findingReplies: true, combinedFindingResolution: true}, gqlClient: newTestGraphQLClient(t, recordMutations(rec)), findings: []callbacks.Finding{{Kind: callbacks.FindingKindReview, Identifier: "PRRT_a"}}}
			if owned {
				s.reviewerOwnedThreads = map[string]struct{}{"PRRT_a": {}}
			}
			cb := s.FindingCallbacks()
			var wg sync.WaitGroup
			t.Cleanup(wg.Wait)
			errs := make(chan error, 16)
			for range 16 {
				wg.Go(func() { errs <- cb.ResolveWithReply(t.Context(), "PRRT_a", "Fixed the bound.") })
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatal(err)
				}
			}
			if len(rec.calls) != 0 {
				t.Fatalf("mutations before publication: got = %v, want none", rec.calls)
			}
			s.flushThreadActions(t.Context(), true)
			want := []string{"reply:PRRT_a"}
			if !owned {
				want = append(want, "resolve:PRRT_a")
			}
			if !slices.Equal(rec.calls, want) {
				t.Errorf("mutations: got = %v, want %v", rec.calls, want)
			}
		})
	}
}

func TestFindingResolutionToolOptIn(t *testing.T) {
	tests := []struct {
		name                string
		options             []Option[testData]
		wantReply, wantBody bool
	}{
		{name: "default"},
		{name: "legacy replies", options: []Option[testData]{WithFindingReplies[testData]()}, wantReply: true},
		{name: "combined requires replies", options: []Option[testData]{WithCombinedFindingResolution[testData]()}},
		{name: "combined replies", options: []Option[testData]{WithFindingReplies[testData](), WithCombinedFindingResolution[testData]()}, wantReply: true, wantBody: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cm := &CM[testData]{}
			for _, option := range tc.options {
				option(cm)
			}
			session := &Session[testData]{manager: cm}
			provider := toolcall.NewFindingToolsProvider(toolcall.NewEmptyToolsProvider[string]())
			tools, err := provider.Tools(t.Context(), toolcall.NewFindingTools(toolcall.EmptyTools{}, session.FindingCallbacks()))
			if err != nil {
				t.Fatal(err)
			}
			_, hasReply := tools["reply_to_finding"]
			if hasReply != tc.wantReply {
				t.Errorf("reply_to_finding: got present = %t, want %t", hasReply, tc.wantReply)
			}
			hasBody := false
			for _, parameter := range tools["resolve_finding"].Def.Parameters {
				if parameter.Name == "body" {
					hasBody = true
				}
			}
			if hasBody != tc.wantBody {
				t.Errorf("resolve_finding: got body = %t, want %t", hasBody, tc.wantBody)
			}
		})
	}
}
