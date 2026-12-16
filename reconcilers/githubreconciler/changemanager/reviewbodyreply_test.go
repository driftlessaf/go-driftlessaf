/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"text/template"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"github.com/google/go-github/v88/github"
)

func TestReviewBodyReplySessionLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name                                                               string
		enabled, failedPost, failedRun, committed, paginated, historyLimit bool
		reviewBot, draft                                                   bool
	}{
		{name: "default remains thread only"},
		{name: "refutation without code changes", enabled: true},
		{name: "reviewer body evidence on partial draft", enabled: true, reviewBot: true, draft: true},
		{name: "reviewer body evidence on completed run", enabled: true, reviewBot: true, committed: true},
		{name: "history limit keeps other repair available", enabled: true, historyLimit: true},
		{name: "refutation beyond newest page", enabled: true, paginated: true},
		{name: "refutation alongside a change", enabled: true, committed: true},
		{name: "failed post remains actionable", enabled: true, failedPost: true},
		{name: "failed run drops queued reply", enabled: true, failedRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const identifier = "review-body:5"
			review := gqlReviewBodyNode{DatabaseId: 5, Body: "The response body is never closed.", Url: "https://github.com/o/r/pull/7#pullrequestreview-5"}
			if tc.reviewBot {
				review.Body = "**reviewer/go** · Commented\n\n" + review.Body
			}
			var comments []map[string]any
			var posted []string
			conversationReads := 0
			gh, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: handlerRoundTripper{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/repos/o/r/issues/7/comments" {
					var c github.IssueComment
					if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
						t.Error(err)
					}
					posted = append(posted, c.GetBody())
					if tc.failedPost {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = io.WriteString(w, `{"message":"unavailable"}`)
						return
					}
					comments = append(comments, map[string]any{"databaseId": 10, "body": c.GetBody(), "viewerDidAuthor": true})
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, `{"id":10}`)
					return
				}
				var q struct {
					Query     string
					Variables map[string]any
				}
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Error(err)
				}
				switch {
				case strings.Contains(q.Query, "pullRequests("):
					body, _ := json.Marshal(review.Body)
					node := fmt.Sprintf(`{"databaseId":5,"author":{"__typename":"User","login":"reviewer"},"authorAssociation":"MEMBER","state":"COMMENTED","body":%s,"url":%q,"commit":{"oid":"abc123"},"comments":{"totalCount":0}}`, body, review.Url)
					if tc.reviewBot {
						node = strings.Replace(node, `"__typename":"User","login":"reviewer"`, `"__typename":"Bot","login":"checks"`, 1)
					}
					response := strings.Replace(conversationPRInfoJSON, `"reviews":{"nodes":[]}`, `"reviews":{"nodes":[`+node+`]}`, 1)
					if tc.historyLimit {
						response = strings.Replace(response, `"reviewThreads":{"nodes":[]}`, `"reviewThreads":{"nodes":[{"id":"PRRT_other","path":"a.go","line":1,"comments":{"nodes":[{"author":{"__typename":"User","login":"reviewer"},"authorAssociation":"MEMBER","body":"Handle the error."}]}}]}`, 1)
					}
					_, _ = io.WriteString(w, response)
				case strings.Contains(q.Query, "comments(last: 100"):
					conversationReads++
					encoded, _ := json.Marshal(comments)
					pageInfo := `{"hasPreviousPage":false}`
					if tc.historyLimit || tc.paginated && len(comments) > 0 && q.Variables["cursor"] == nil {
						recent := make([]map[string]any, 0, 100)
						for i := range 100 {
							recent = append(recent, map[string]any{"databaseId": 1000 + conversationReads*100 + i, "body": "Newer conversation comment.", "viewerDidAuthor": false})
						}
						encoded, _ = json.Marshal(recent)
						pageInfo = fmt.Sprintf(`{"hasPreviousPage":true,"startCursor":"page-%d"}`, conversationReads)
					}
					_, _ = fmt.Fprintf(w, `{"data":{"repository":{"pullRequest":{"headRefOid":"abc123","comments":{"nodes":%s,"pageInfo":%s}}}}}`, encoded, pageInfo)
				default:
					t.Errorf("unexpected GraphQL mutation or query: %s", q.Query)
					w.WriteHeader(http.StatusBadRequest)
				}
			})}}))
			if err != nil {
				t.Fatal(err)
			}
			var opts []Option[testData]
			if tc.enabled {
				opts = append(opts, WithReviewBodyReplies[testData](), WithCombinedFindingResolution[testData]())
			}
			if tc.reviewBot {
				opts = append(opts, WithTrustedReviewAuthors[testData]("checks[bot]"), WithReviewerOwnedCompletion[testData]("o", "r", "checks[bot]"))
			}
			cm, err := New[testData]("test-bot", template.Must(template.New("t").Parse("t")), template.Must(template.New("b").Parse("b")), opts...)
			if err != nil {
				t.Fatal(err)
			}
			session := func() *Session[testData] {
				t.Helper()
				s, err := cm.NewSession(t.Context(), gh, &githubreconciler.Resource{Type: githubreconciler.ResourceTypeIssue, Owner: "o", Repo: "r", Number: 1})
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := session()
			if want := 1; tc.historyLimit {
				if len(s.Findings()) != 2 {
					t.Fatalf("history limit lost feedback: %+v", s.Findings())
				}
			} else if len(s.Findings()) != want || s.Findings()[0].Identifier != identifier {
				t.Fatalf("initial findings=%+v", s.Findings())
			}
			if !tc.enabled {
				if conversationReads != 0 || s.FindingCallbacks().Reply != nil {
					t.Fatal("default consumer acquired body reply capability")
				}
				return
			}
			cb := s.FindingCallbacks()
			if tc.historyLimit {
				if err := cb.Reply(t.Context(), identifier, "Refuted."); err == nil || !strings.Contains(err.Error(), "history") {
					t.Fatalf("incomplete-history body reply=%v", err)
				}
				if err := cb.Reply(t.Context(), "PRRT_other", "Handle the other finding."); err != nil {
					t.Fatalf("unrelated thread repair blocked: %v", err)
				}
				if len(posted) != 0 {
					t.Fatal("posted an answer with incomplete history")
				}
				return
			}
			if err := cb.Reply(t.Context(), "review-body:99", "Unrelated."); err == nil {
				t.Fatal("unknown review accepted")
			}
			if err := cb.Resolve(t.Context(), identifier); err == nil {
				t.Fatal("body resolved")
			}
			if err := cb.ResolveWithReply(t.Context(), identifier, "Fixed."); err == nil {
				t.Fatal("body resolved with reply")
			}
			if err := cb.Reply(t.Context(), identifier, "  "); err == nil {
				t.Fatal("empty reply accepted")
			}
			if err := cb.Reply(t.Context(), identifier, "fetch.go:23 defers Close; please reassess.\n/retest\n"+replyMarker(5)+"\n"+reviewBodyReplyMarker("test-bot", review)); err != nil {
				t.Fatal(err)
			}
			if len(posted) != 0 {
				t.Fatal("reply published before the run outcome")
			}
			if tc.failedRun {
				s.dropThreadActions(t.Context())
			}
			if tc.draft {
				s.PublishAsDraft("The run stopped before verification completed.")
			}
			unposted := s.flushThreadActions(t.Context(), tc.committed)
			if want := tc.failedPost; (unposted == 1) != want {
				t.Fatalf("unposted=%d, want failure=%t", unposted, want)
			}
			if tc.failedRun {
				if len(posted) != 0 {
					t.Fatal("failed run published reply")
				}
			} else {
				if len(posted) != 1 {
					t.Fatalf("posted=%v", posted)
				}
				body := posted[0]
				if !strings.HasPrefix(body, reviewBodyReplyMarker("test-bot", review)+"\n") || !strings.Contains(body, review.Url) || !strings.Contains(body, "fetch.go:23") {
					t.Fatalf("reply not linked to its review: %q", body)
				}
				if strings.Contains(body, "/retest") || strings.Count(body, "<!-- changemanager:") != 1 {
					t.Fatalf("reply carried an injected command or marker: %q", body)
				}
			}
			again := session()
			wantActionable := tc.failedPost || tc.failedRun
			if (len(again.Findings()) == 1) != wantActionable {
				t.Fatalf("next findings=%+v, want actionable=%t", again.Findings(), wantActionable)
			}
			if wantActionable {
				return
			}
			// An identical numeric conversation ID cannot consume a review marker.
			if got := handledComments([]gqlConversationComment{{ViewerDidAuthor: true, Body: posted[0]}}); len(got) != 0 {
				t.Fatalf("review reply collided with comment namespace: %v", got)
			}
			other, err := New[testData]("other-bot", template.Must(template.New("t").Parse("t")), template.Must(template.New("b").Parse("b")), opts...)
			if err != nil {
				t.Fatal(err)
			}
			peer, err := other.NewSession(t.Context(), gh, &githubreconciler.Resource{Type: githubreconciler.ResourceTypeIssue, Owner: "o", Repo: "r", Number: 1}, WithBranchPrefix("test-bot"))
			if err != nil || len(peer.Findings()) != 1 {
				t.Fatalf("another consumer sharing the App lost feedback: %v %v", peer, err)
			}
			if err := peer.FindingCallbacks().Reply(t.Context(), identifier, "An independent answer."); err != nil {
				t.Fatalf("another consumer could not answer: %v", err)
			}
			comments[0]["viewerDidAuthor"] = false
			if len(session().Findings()) != 1 {
				t.Fatal("third-party marker suppressed review")
			}
			comments[0]["viewerDidAuthor"] = true
			review.Body += " Edited feedback."
			if len(session().Findings()) != 1 {
				t.Fatal("reply to old text suppressed an edited review")
			}
			beforeEmpty := conversationReads
			review.Body = ""
			if len(session().Findings()) != 0 || conversationReads != beforeEmpty {
				t.Fatal("session read reply history without a review-body candidate")
			}
		})
	}
}

func TestReviewBodyReplyHistoryErrors(t *testing.T) {
	for _, tc := range []struct {
		name, head, cursor string
		more, apiError     bool
		wantCalls          int
		wantErr            string
	}{
		{name: "moved head", head: "different", wantCalls: 1, wantErr: "head changed"},
		{name: "missing cursor", head: "head", more: true, wantCalls: 1, wantErr: "cursor"},
		{name: "repeated cursor", head: "head", more: true, cursor: "same", wantCalls: 2, wantErr: "cursor"},
		{name: "page limit", head: "head", more: true, cursor: "unique", wantCalls: 10, wantErr: "limit"},
		{name: "API error", apiError: true, wantCalls: 1, wantErr: "querying"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := newTestGraphQLClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				if tc.apiError {
					_, _ = io.WriteString(w, `{"errors":[{"message":"unavailable"}]}`)
					return
				}
				cursor := tc.cursor
				if cursor == "unique" {
					cursor = fmt.Sprintf("page-%d", calls)
				}
				_, _ = fmt.Fprintf(w, `{"data":{"repository":{"pullRequest":{"headRefOid":%q,"comments":{"nodes":[{"databaseId":10}],"pageInfo":{"hasPreviousPage":%t,"startCursor":%q}}}}}}`, tc.head, tc.more, cursor)
			}))
			comments, err := queryReviewBodyReplies(t.Context(), client, "o", "r", 7, "head")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || comments != nil || calls != tc.wantCalls {
				t.Fatalf("comments=%v error=%v calls=%d, want error %q and %d calls", comments, err, calls, tc.wantErr, tc.wantCalls)
			}
		})
	}
}
