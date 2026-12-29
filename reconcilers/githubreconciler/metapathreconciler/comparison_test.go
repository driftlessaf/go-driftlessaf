/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"text/template"
	"time"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/changemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/clonemanager"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/google/go-github/v88/github"
)

func TestRecoveryComparisonGuard(t *testing.T) {
	const (
		head = "1111111111111111111111111111111111111111"
		base = "2222222222222222222222222222222222222222"
		old  = "3333333333333333333333333333333333333333"
	)
	for _, tc := range []struct {
		name                                      string
		sessionCount, restCount                   int
		snapshot, mergeBase                       string
		hold                                      string
		message, readError, refreshBase           string
		parentCount                               int
		skipComparison                            bool
		initialLimit, wantLimit                   bool
		wantDelay                                 time.Duration
		wantError                                 bool
		missingCommits, recoveryDisabled          bool
		noFindings, initialDraft, noPR, wantReady bool
	}{
		{name: "ordinary merge uses normal turn-limit handling", sessionCount: 10, restCount: 10, snapshot: old, message: "Merge main into feature", skipComparison: true, wantLimit: true},
		{name: "single-parent head uses normal handling", sessionCount: 10, restCount: 10, snapshot: old, parentCount: 1, skipComparison: true, wantLimit: true},
		{name: "octopus head uses normal handling", sessionCount: 10, restCount: 10, snapshot: old, parentCount: 3, skipComparison: true, wantLimit: true},
		{name: "unreadable head stops decisions", sessionCount: 10, readError: "head", wantError: true},
		{name: "unreadable PR stops decisions", sessionCount: 10, readError: "pr", wantError: true},
		{name: "invalid PR base stops decisions", sessionCount: 10, restCount: 10, snapshot: "invalid", wantError: true},
		{name: "invalid imported base stops decisions", sessionCount: 10, restCount: 10, snapshot: old, refreshBase: "invalid", wantError: true},
		{name: "invalid comparison merge base stops decisions", sessionCount: 10, restCount: 10, snapshot: old, mergeBase: "invalid", wantError: true},
		{name: "green under budget reaches readiness without a comparison read", sessionCount: 4, restCount: 4, snapshot: old, noFindings: true, wantReady: true},
		{name: "turn limit without findings still guards the comparison", sessionCount: 10, restCount: 10, snapshot: old, mergeBase: old, noFindings: true, wantDelay: time.Hour},
		{name: "draft refresh holds stale counts before enforcing the budget", sessionCount: 9213, restCount: 9213, snapshot: old, mergeBase: old, initialDraft: true, wantDelay: time.Hour},
		{name: "fresh draft keeps its normal repair budget", sessionCount: 10, restCount: 10, snapshot: base, initialDraft: true, wantLimit: true},
		{name: "ordinary draft retains normal budget handling", sessionCount: 10, restCount: 10, snapshot: old, initialDraft: true, message: "Merge main into feature", skipComparison: true, wantLimit: true},
		{name: "existing turn limit is preserved", sessionCount: 10, restCount: 10, snapshot: base, initialLimit: true},
		{name: "absent PR does not inspect the head", noPR: true},
		{name: "missing REST count remains unknown even with a zero session count", sessionCount: 0, restCount: 0, snapshot: base, missingCommits: true, wantDelay: time.Minute},
		{name: "recovery remains opt in", sessionCount: 10, restCount: 10, snapshot: base, recoveryDisabled: true, wantLimit: true},
		{name: "stale comparison does not consume the repair budget", sessionCount: 9213, restCount: 9213, snapshot: old, mergeBase: old, wantDelay: time.Hour},
		{name: "concurrent comparison refresh discards stale session", sessionCount: 9213, restCount: 4, snapshot: base, wantDelay: time.Minute},
		{name: "actual repair limit remains exhausted", sessionCount: 10, restCount: 10, snapshot: base, wantLimit: true},
		{name: "a newer comparison contains the refresh base", sessionCount: 10, restCount: 10, snapshot: old, mergeBase: base, wantLimit: true},
		{name: "unreadable comparison stops iteration", sessionCount: 9213, restCount: 9213, snapshot: old, wantError: true},
		{name: "late draft conversion still validates stale counts", sessionCount: 9213, restCount: 9213, snapshot: old, mergeBase: old, hold: "draft", wantDelay: time.Hour},
		{name: "retarget is untouched", sessionCount: 9213, restCount: 9213, snapshot: old, hold: "retarget"},
		{name: "takeover is untouched", sessionCount: 9213, restCount: 9213, snapshot: old, hold: "skip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready, addedLimit := false, false
			mux := http.NewServeMux()
			mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, _ *http.Request) {
				nodes := `[]`
				if !tc.noPR {
					conclusion := "FAILURE"
					if tc.noFindings {
						conclusion = "SUCCESS"
					}
					labels := `[]`
					if tc.initialLimit {
						labels = `[{"name":"test-identity/turn-limit"}]`
					}
					nodes = fmt.Sprintf(`[{"number":60,"mergeable":"MERGEABLE","headRefOid":%q,"isDraft":%t,"labels":{"nodes":%s},"commits":{"totalCount":%d,"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"nodes":[{"__typename":"CheckRun","databaseId":1,"name":"build","status":"COMPLETED","conclusion":%q}]}}}}]}}]`, head, tc.initialDraft, labels, tc.sessionCount, conclusion)
				}
				fmt.Fprintf(w, `{"data":{"repository":{"pullRequests":{"nodes":%s}}}}`, nodes)
			})
			mux.HandleFunc("GET /repos/owner/repo/commits/"+head, func(w http.ResponseWriter, _ *http.Request) {
				if tc.recoveryDisabled || tc.noPR || tc.wantReady {
					t.Error("inactive comparison guard read the head commit")
				}
				if tc.readError == "head" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				message, importedBase := clonemanager.RefreshCommitMessage, base
				if tc.refreshBase != "" {
					importedBase = tc.refreshBase
				}
				parents := []*github.Commit{{SHA: new(importedBase)}, {SHA: new(old)}}
				if tc.message != "" {
					message = tc.message
					parents = []*github.Commit{{SHA: new("4444444444444444444444444444444444444444")}, {SHA: new(base)}}
				}
				switch tc.parentCount {
				case 1:
					parents = parents[:1]
				case 3:
					parents = append(parents, &github.Commit{SHA: new("4444444444444444444444444444444444444444")})
				}
				_ = json.NewEncoder(w).Encode(&github.RepositoryCommit{Commit: &github.Commit{Message: new(message)}, Parents: parents})
			})
			mux.HandleFunc("GET /repos/owner/repo/pulls/60", func(w http.ResponseWriter, _ *http.Request) {
				if tc.skipComparison {
					t.Error("non-maintenance head triggered a PR comparison read")
				}
				if tc.readError == "pr" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				pr := &github.PullRequest{State: new("open"), Draft: new(tc.initialDraft), Commits: new(tc.restCount), Head: &github.PullRequestBranch{Ref: new("test-identity/mod/go.mod"), SHA: new(head), Repo: &github.Repository{FullName: new("owner/repo")}}, Base: &github.PullRequestBranch{Ref: new("main"), SHA: new(tc.snapshot)}}
				if tc.initialLimit {
					pr.Labels = []*github.Label{{Name: new("test-identity/turn-limit")}}
				}
				if tc.missingCommits {
					pr.Commits = nil
				}
				switch tc.hold {
				case "draft":
					pr.Draft = new(true)
				case "retarget":
					pr.Base.Ref = new("release")
				case "skip":
					pr.Labels = []*github.Label{{Name: new("skip:test-identity")}}
				}
				_ = json.NewEncoder(w).Encode(pr)
			})
			mux.HandleFunc("GET /repos/owner/repo/compare/{comparison}", func(w http.ResponseWriter, _ *http.Request) {
				if tc.skipComparison {
					t.Error("non-maintenance head triggered a comparison")
				}
				if tc.mergeBase == "" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				fmt.Fprintf(w, `{"merge_base_commit":{"sha":%q}}`, tc.mergeBase)
			})
			mux.HandleFunc("GET /repos/owner/repo/branches/main", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"protection":{"required_status_checks":{"contexts":["build"]}}}`)
			})
			mux.HandleFunc("GET /repos/owner/repo/rules/branches/main", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[]`) })
			mux.HandleFunc("GET /repos/owner/repo/commits/"+head+"/check-runs", func(w http.ResponseWriter, _ *http.Request) {
				conclusion := "failure"
				if tc.noFindings {
					conclusion = "success"
				}
				fmt.Fprintf(w, `{"check_runs":[{"name":"build","status":"completed","conclusion":%q}]}`, conclusion)
			})
			mux.HandleFunc("GET /repos/owner/repo/commits/"+head+"/statuses", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[]`) })
			mux.HandleFunc("POST /repos/owner/repo/issues/60/labels", func(w http.ResponseWriter, req *http.Request) {
				var labels []string
				if err := json.NewDecoder(req.Body).Decode(&labels); err != nil {
					t.Fatal(err)
				}
				if len(labels) != 1 {
					t.Fatalf("unexpected labels: %v", labels)
				}
				switch labels[0] {
				case "test-identity/ready-for-review":
					if !tc.wantReady {
						t.Fatalf("unexpected readiness label: %v", labels)
					}
					ready = true
				case "test-identity/turn-limit":
					if !tc.wantLimit {
						t.Fatalf("unexpected turn-limit label: %v", labels)
					}
					addedLimit = true
				default:
					t.Fatalf("unexpected labels: %v", labels)
				}
				fmt.Fprint(w, `[]`)
			})
			mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
				t.Errorf("guard attempted an unexpected operation: %s %s", req.Method, req.URL)
				w.WriteHeader(http.StatusNotFound)
			})
			gh, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: handlerTransport{handler: mux}}))
			if err != nil {
				t.Fatal(err)
			}
			tmpl := template.Must(template.New("t").Parse("t"))
			cm, err := changemanager.New[PRData[*testRequest]]("test-identity", tmpl, tmpl, changemanager.WithMaxCommits[PRData[*testRequest]](10), changemanager.WithFindingsIteration[PRData[*testRequest]]())
			if err != nil {
				t.Fatal(err)
			}
			r := &PRReconciler[*testRequest, *testResult, testCallbacks]{changeManager: cm, missingCheckRecoveryAfter: time.Hour}
			r.identity = "test-identity"
			if tc.recoveryDisabled {
				r.missingCheckRecoveryAfter = 0
			}
			if tc.noPR {
				session, sessionErr := cm.NewSession(t.Context(), gh, pathResource("mod/go.mod"))
				if sessionErr != nil {
					t.Fatal(sessionErr)
				}
				err = r.checkRefreshedComparison(t.Context(), pathResource("mod/go.mod"), session, gh)
			} else {
				err = r.reconcilePath(t.Context(), pathResource("mod/go.mod"), gh)
			}
			if addedLimit != tc.wantLimit {
				t.Fatalf("turn-limit label added=%t, want %t", addedLimit, tc.wantLimit)
			}
			if ready != tc.wantReady {
				t.Fatalf("readiness label added=%t, want %t", ready, tc.wantReady)
			}
			delay, _, requeue := workqueue.GetRequeueOptions(err)
			if tc.wantError != (err != nil && !requeue) || requeue != (tc.wantDelay > 0) || delay != tc.wantDelay {
				t.Fatalf("got %v (delay %v), want error=%t delay=%v", err, delay, tc.wantError, tc.wantDelay)
			}
		})
	}
}
