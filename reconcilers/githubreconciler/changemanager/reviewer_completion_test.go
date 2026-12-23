/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"text/template"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"github.com/google/go-github/v88/github"
)

func TestReviewerOwnedCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, owner, repo, login, typename, body        string
		enabled, committed, separate, replyOnly, failed bool
		want                                            []string
	}{
		{name: "combined fixing push", enabled: true, committed: true, want: []string{"reply:PRRT_a"}},
		{name: "combined fix without push", enabled: true},
		{name: "evidence reply without push", enabled: true, replyOnly: true, want: []string{"reply:PRRT_a"}},
		{name: "evidence reply with unrelated push", enabled: true, replyOnly: true, committed: true, want: []string{"reply:PRRT_a"}},
		{name: "separate fixing push", enabled: true, separate: true, committed: true, want: []string{"reply:PRRT_a"}},
		{name: "separate fix without push", enabled: true, separate: true},
		{name: "failed repair", enabled: true, failed: true},
		{name: "default unchanged", committed: true, want: []string{"reply:PRRT_a", "resolve:PRRT_a"}},
		{name: "default without push"},
		{name: "other repository", enabled: true, repo: "stereo", committed: true, want: []string{"reply:PRRT_a", "resolve:PRRT_a"}},
		{name: "other owner", enabled: true, owner: "another-org", committed: true, want: []string{"reply:PRRT_a", "resolve:PRRT_a"}},
		{name: "human feedback", enabled: true, login: "maintainer", typename: "User", committed: true, want: []string{"reply:PRRT_a", "resolve:PRRT_a"}},
		{name: "human feedback without push", enabled: true, login: "maintainer", typename: "User"},
		{name: "other review source", enabled: true, login: "reviewbot", committed: true, want: []string{"reply:PRRT_a", "resolve:PRRT_a"}},
		{name: "same app other feedback", enabled: true, body: "Please regenerate the files.", committed: true, want: []string{"reply:PRRT_a", "resolve:PRRT_a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, repo := cmp.Or(tc.owner, "example-org"), cmp.Or(tc.repo, "repo")
			login, typename := cmp.Or(tc.login, "checks"), cmp.Or(tc.typename, "Bot")
			quoted, err := json.Marshal(cmp.Or(tc.body, "**reviewer/go** · low\n\nCheck the error."))
			if err != nil {
				t.Fatal(err)
			}
			rec := &mutationRecorder{threads: []string{"PRRT_a"}}
			mutations := recordMutations(rec)
			gh, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: handlerRoundTripper{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				r.Body = io.NopCloser(strings.NewReader(string(data)))
				if strings.Contains(string(data), "mutation") {
					mutations.ServeHTTP(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"data":{"repository":{"pullRequests":{"nodes":[{"number":7,"url":"https://github.com/%s/%s/pull/7","mergeable":"MERGEABLE","headRefOid":"head","commits":{"totalCount":1,"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"nodes":[]}}}}]},"reviews":{"nodes":[]},"reviewThreads":{"nodes":[{"id":"PRRT_a","path":"file.go","line":1,"comments":{"nodes":[{"author":{"login":%q,"__typename":%q},"authorAssociation":"MEMBER","body":%s}]}}]}}]}}}}`, owner, repo, login, typename, quoted)
			})}}))
			if err != nil {
				t.Fatal(err)
			}
			opts := []Option[testData]{WithFindingReplies[testData](), WithCombinedFindingResolution[testData](), WithTrustedReviewAuthors[testData]("checks[bot]", "reviewbot[bot]")}
			if tc.enabled {
				opts = append(opts, WithReviewerOwnedCompletion[testData]("example-org", "repo", "checks[bot]"))
			}
			tmpl := template.Must(template.New("pr").Parse("update"))
			cm, err := New[testData]("test-bot", tmpl, tmpl, opts...)
			if err != nil {
				t.Fatal(err)
			}
			s, err := cm.NewSession(t.Context(), gh, &githubreconciler.Resource{Owner: owner, Repo: repo, Ref: "main", Path: "README.md", Type: githubreconciler.ResourceTypePath})
			if err != nil {
				t.Fatal(err)
			}
			cb := s.FindingCallbacks()
			if tc.separate || tc.replyOnly {
				if err := cb.Reply(t.Context(), "PRRT_a", "The caller already handles this; please reassess."); err != nil {
					t.Fatal(err)
				}
				if !tc.replyOnly {
					err = cb.Resolve(t.Context(), "PRRT_a")
				}
			} else {
				err = cb.ResolveWithReply(t.Context(), "PRRT_a", "The caller already handles this; please reassess.")
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(rec.calls) != 0 {
				t.Fatalf("mutations before publication: got = %v, want none", rec.calls)
			}
			if tc.failed {
				s.dropThreadActions(t.Context())
			}
			s.flushThreadActions(t.Context(), tc.committed)
			if !slices.Equal(rec.calls, tc.want) {
				t.Errorf("mutations: got = %v, want %v", rec.calls, tc.want)
			}
		})
	}
}
