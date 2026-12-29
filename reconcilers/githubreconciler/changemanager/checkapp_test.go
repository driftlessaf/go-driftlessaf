/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-github/v88/github"
)

type identityProvider struct {
	seen []int64
}

var _ CheckAppIdentityProvider = (*identityProvider)(nil)

func (*identityProvider) NeedsCheckAppIdentity(f callbacks.Finding) bool {
	return f.Name == "identified-check"
}

func (*identityProvider) Match(f callbacks.Finding) bool {
	return f.Name == "identified-check" && f.CheckAppID == 42
}

func (p *identityProvider) Logs(_ context.Context, _ *github.Client, _, _ string, f callbacks.Finding) (string, error) {
	p.seen = append(p.seen, f.CheckAppID)
	return "identified log", nil
}

func (p *identityProvider) Rerun(_ context.Context, _ *github.Client, _, _ string, f callbacks.Finding) error {
	p.seen = append(p.seen, f.CheckAppID)
	return nil
}

func TestCheckAppIdentityDispatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		finding     callbacks.Finding
		response    string
		status      int
		noProvider  bool
		wantLookups int
		wantPosts   int
		wantSeen    []int64
		wantError   string
	}{
		{name: "resolved identity reaches both provider methods", response: `{"app":{"id":42}}`, wantLookups: 2, wantSeen: []int64{42, 42}},
		{name: "prefilled identity needs no lookup", finding: callbacks.Finding{CheckAppID: 42}, wantSeen: []int64{42, 42}},
		{name: "null App retains default dispatch", response: `{"app":null}`, wantLookups: 2, wantPosts: 1},
		{name: "null ID retains default dispatch", response: `{"app":{"id":null}}`, wantLookups: 2, wantPosts: 1},
		{name: "missing identity retains default dispatch", response: `{}`, wantLookups: 2, wantPosts: 1},
		{name: "other App retains default dispatch", response: `{"app":{"id":99}}`, wantLookups: 2, wantPosts: 1},
		{name: "other name needs no lookup", finding: callbacks.Finding{Name: "other-check"}, wantPosts: 1},
		{name: "no opt-in needs no lookup", noProvider: true, wantPosts: 1},
		{name: "lookup failure preserves logs and stops retry", response: `{"message":"denied"}`, status: http.StatusForbidden, wantLookups: 2, wantError: "look up owning App"},
		{name: "invalid identifier preserves logs and stops retry", finding: callbacks.Finding{Identifier: "invalid"}, wantError: "parse check run ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookups, posts := 0, 0
			client, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: handlerRoundTripper{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/check-runs/1" {
					lookups++
					if tc.status != 0 {
						w.WriteHeader(tc.status)
					}
					_, _ = fmt.Fprint(w, tc.response)
					return
				}
				if r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/check-runs/1/rerequest" {
					posts++
					_, _ = io.WriteString(w, `{}`)
					return
				}
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
			})}}))
			if err != nil {
				t.Fatal(err)
			}
			f := tc.finding
			f.Kind, f.Details = callbacks.FindingKindCICheck, "existing details"
			if f.Name == "" {
				f.Name = "identified-check"
			}
			if f.Identifier == "" {
				f.Identifier = "1"
			}
			provider := &identityProvider{}
			cm := &CM[testData]{}
			if !tc.noProvider {
				cm.checkProviders = []CheckProvider{provider}
			}
			session := &Session[testData]{manager: cm, client: client, owner: "o", repo: "r", findings: []callbacks.Finding{f}}
			cb := session.FindingCallbacks()
			logs, err := cb.GetLogs(t.Context(), f.Kind, f.Identifier)
			wantLogs := f.Details
			if len(tc.wantSeen) > 0 {
				wantLogs = "identified log"
			}
			if err != nil || logs != wantLogs {
				t.Errorf("logs: got = %q, %v, want = %q, nil", logs, err, wantLogs)
			}
			err = cb.Retry(t.Context(), f.Kind, f.Identifier)
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Errorf("retry error: got = %v, want containing %q", err, tc.wantError)
			}
			if lookups != tc.wantLookups || posts != tc.wantPosts {
				t.Errorf("lookups/posts: got = %d/%d, want = %d/%d", lookups, posts, tc.wantLookups, tc.wantPosts)
			}
			if diff := cmp.Diff(tc.wantSeen, provider.seen); diff != "" {
				t.Errorf("provider App IDs (-want +got):\n%s", diff)
			}
		})
	}
}
