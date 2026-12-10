/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"text/template"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"github.com/google/go-github/v88/github"
)

// Exercise the real session query and collector: a full newest page of
// untrusted reviews must not hide a trusted concern on an earlier page.
func TestNewSessionReviewBodyPagination(t *testing.T) {
	for _, suites := range []bool{false, true} {
		t.Run(fmt.Sprintf("suites=%t", suites), func(t *testing.T) {
			for _, tc := range []struct {
				name, wantErr, nextHead                    string
				noPrevious, missingCursor, repeatedCursor  bool
				queryError, missingPR, exhausted, longBody bool
				wantRequests                               int
				defaultManager                             bool
			}{
				{name: "finding behind 100 untrusted reviews", wantRequests: 2},
				{name: "long older review remains readable", longBody: true, wantRequests: 2},
				{name: "complete first page needs no request", noPrevious: true, wantRequests: 1},
				{name: "query failure is fatal", queryError: true, wantErr: "not accessible", wantRequests: 2},
				{name: "head changed during pagination", nextHead: "new-head", wantErr: "head changed", wantRequests: 2},
				{name: "pull request disappeared", missingPR: true, wantErr: "unavailable", wantRequests: 2},
				{name: "missing cursor is fatal", missingCursor: true, wantErr: "cursor", wantRequests: 1},
				{name: "repeated cursor is fatal", repeatedCursor: true, wantErr: "cursor", wantRequests: 2},
				{name: "page limit is fatal", exhausted: true, wantErr: "page limit", wantRequests: 10},
				{name: "default manager keeps newest-page behavior", defaultManager: true, wantRequests: 1},
				{name: "default manager ignores oversized history", defaultManager: true, exhausted: true, wantRequests: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					requests := 0
					concern := "`script` lost its executable bit."
					if tc.longBody {
						concern = strings.Repeat("x", maxQuotedBodyBytes) + concern
					}
					body, err := json.Marshal("**reviewer/security** · Commented\n\n" + concern + "\n\n<!-- checks:summary:v1:finding -->\n")
					if err != nil {
						t.Fatal(err)
					}
					gh, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: handlerRoundTripper{handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						requests++
						if req.Method != http.MethodPost || req.URL.Path != "/graphql" {
							t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
						}
						var q struct {
							Query     string
							Variables struct {
								Owner, Repo, Cursor string
								Number              int
							}
						}
						if err := json.NewDecoder(req.Body).Decode(&q); err != nil {
							t.Fatal(err)
						}
						if requests == 1 {
							if !strings.Contains(q.Query, "hasPreviousPage") || !strings.Contains(q.Query, "startCursor") {
								t.Error("initial query omits backward pagination state")
							}
							cursor := "page-1"
							if tc.missingCursor {
								cursor = ""
							}
							untrusted := make([]string, 0, 100)
							for i := range 100 {
								head := "head"
								if i == 99 {
									// A review of an older commit can be submitted after
									// a current-head review; it is no safe stopping point.
									head = "old-head"
								}
								untrusted = append(untrusted, fmt.Sprintf(`{"databaseId":%d,"author":{"login":"drive-by","__typename":"User"},"authorAssociation":"NONE","state":"COMMENTED","body":"Nit.","commit":{"oid":%q}}`, 100+i, head))
							}
							// Like GitHub, return only fields the query selects.
							pageInfo := `{"hasNextPage":false,"endCursor":""}`
							if strings.Contains(q.Query, "hasPreviousPage") {
								pageInfo = fmt.Sprintf(`{"hasPreviousPage":%t,"startCursor":%q}`, !tc.noPrevious, cursor)
							}
							fmt.Fprintf(w, `{"data":{"repository":{"pullRequests":{"nodes":[{"number":60,"url":"https://github.com/owner/repo/pull/60","mergeable":"MERGEABLE","headRefOid":"head","commits":{"totalCount":2,"nodes":[{"commit":{}}]},"reviews":{"pageInfo":%s,"nodes":[%s]}}]}}}}`, pageInfo, strings.Join(untrusted, ","))
							return
						}
						if !strings.Contains(q.Query, "reviews(last: 100, before: $cursor)") {
							t.Errorf("unexpected pagination query: %s", q.Query)
						}
						if q.Variables.Owner != "owner" || q.Variables.Repo != "repo" || q.Variables.Number != 60 || q.Variables.Cursor != fmt.Sprintf("page-%d", requests-1) {
							t.Errorf("pagination variables: got = %+v", q.Variables)
						}
						if tc.queryError {
							fmt.Fprint(w, `{"errors":[{"message":"Resource not accessible"}]}`)
							return
						}
						if tc.missingPR {
							fmt.Fprint(w, `{"data":{"repository":{"pullRequest":null}}}`)
							return
						}
						head, cursor := tc.nextHead, fmt.Sprintf("page-%d", requests)
						if head == "" {
							head = "head"
						}
						if tc.repeatedCursor {
							cursor = q.Variables.Cursor
						}
						fmt.Fprintf(w, `{"data":{"repository":{"pullRequest":{"headRefOid":%q,"reviews":{"pageInfo":{"hasPreviousPage":%t,"startCursor":%q},"nodes":[{"databaseId":1,"author":{"login":"chainguard","__typename":"Bot"},"authorAssociation":"NONE","state":"COMMENTED","body":%s,"commit":{"oid":"head"}}]}}}}}`, head, tc.exhausted || tc.repeatedCursor, cursor, body)
					})}}))
					if err != nil {
						t.Fatal(err)
					}
					var opts []Option[testData]
					if !tc.defaultManager {
						opts = append(opts, WithFindingsIteration[testData](), WithCompleteReviewBodies[testData](), WithTrustedReviewAuthors[testData]("chainguard[bot]"), WithFullReviewBodyLogs[testData]())
					}
					if suites {
						opts = append(opts, WithCheckSuites[testData]())
					}
					tmpl := template.Must(template.New("pr").Parse("update"))
					cm, err := New[testData]("skillup", tmpl, tmpl, opts...)
					if err != nil {
						t.Fatal(err)
					}
					session, err := cm.NewSession(t.Context(), gh, &githubreconciler.Resource{Owner: "owner", Repo: "repo", Ref: "main", Path: "README.md", Type: githubreconciler.ResourceTypePath}, WithoutGlobalStatus())
					if requests != tc.wantRequests {
						t.Errorf("requests: got = %d, want = %d", requests, tc.wantRequests)
					}
					if tc.wantErr != "" {
						if err == nil || !strings.Contains(err.Error(), tc.wantErr) || session != nil {
							t.Errorf("NewSession: got = (%v, %v), want no session and %q error", session, err, tc.wantErr)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if tc.noPrevious || tc.defaultManager {
						if session.State().HasFindings() || session.HasUnresolvedReviews() {
							t.Error("untrusted reviews became findings")
						}
						return
					}
					if got := session.Findings(); len(got) != 1 || got[0].Identifier != "review-body:1" || !session.State().HasFindings() || !session.HasUnresolvedReviews() {
						t.Fatalf("older-page finding lost: %+v", got)
					}
					logs, err := session.FindingCallbacks().GetLogs(t.Context(), callbacks.FindingKindReview, "review-body:1")
					if err != nil || !strings.Contains(logs, "lost its executable bit") {
						t.Errorf("older review logs: got = (%q, %v), want the concern", logs, err)
					}
				})
			}
		})
	}
}
