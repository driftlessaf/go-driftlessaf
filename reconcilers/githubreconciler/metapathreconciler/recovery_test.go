/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"text/template"
	"time"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/changemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/clonemanager"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/google/go-github/v88/github"
)

func TestMissingRequiredChecks(t *testing.T) {
	for _, tc := range []struct {
		name, runs, statuses   string
		want                   []string
		held, readError, paged bool
		observeAll, noRequired bool
	}{
		{name: "optional protected check holds comparison recovery", noRequired: true, observeAll: true, runs: `[{"name":"plan","status":"completed","conclusion":"action_required"}]`, statuses: `[]`, held: true},
		{name: "legacy pending status holds fully registered comparison recovery", observeAll: true, runs: `[{"name":"classic","app":{"id":15368},"status":"completed","conclusion":"success"},{"name":"ruleset","app":{"id":42},"status":"completed","conclusion":"success"}]`, statuses: `[{"context":"other","state":"pending"}]`, held: true},
		{name: "classic and ruleset checks absent", runs: `[]`, statuses: `[]`, want: []string{"classic", "ruleset"}},
		{name: "all registered", runs: `[{"name":"classic","app":{"id":15368},"status":"completed","conclusion":"success"},{"name":"ruleset","app":{"id":42},"status":"completed","conclusion":"failure"}]`, statuses: `[]`},
		{name: "wrong publisher", runs: `[{"name":"classic","app":{"id":99},"status":"completed"}]`, statuses: `[]`, want: []string{"classic", "ruleset"}},
		{name: "legacy status prevents speculative refresh", runs: `[]`, statuses: `[{"context":"classic","state":"success"}]`, want: []string{"ruleset"}},
		{name: "human plan approval", runs: `[{"name":"ruleset","app":{"id":42},"status":"completed","conclusion":"action_required"}]`, statuses: `[]`, want: []string{"classic"}, held: true},
		{name: "active checks", runs: `[{"name":"ruleset","app":{"id":42},"status":"in_progress"}]`, statuses: `[]`, want: []string{"classic"}, held: true},
		{name: "pending legacy status", runs: `[]`, statuses: `[{"context":"classic","state":"pending"}]`, want: []string{"ruleset"}, held: true},
		{name: "superseded pending status", runs: `[]`, statuses: `[{"context":"classic","state":"success"},{"context":"classic","state":"pending"}]`, want: []string{"ruleset"}},
		{name: "unreadable rules abort", readError: true},
		{name: "required rules and checks after first page", runs: `[{"name":"classic","app":{"id":15368},"status":"completed"},{"name":"ruleset","app":{"id":42},"status":"completed"}]`, statuses: `[]`, paged: true},
		{name: "legacy statuses after first page", runs: `[]`, statuses: `[{"context":"classic","state":"success"},{"context":"ruleset","state":"success"}]`, paged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /repos/owner/repo/branches/main", func(w http.ResponseWriter, _ *http.Request) {
				if tc.noRequired {
					io.WriteString(w, `{}`)
					return
				}
				_, _ = io.WriteString(w, `{"protection":{"required_status_checks":{"checks":[{"context":"classic","app_id":15368}]}}}`)
			})
			mux.HandleFunc("GET /repos/owner/repo/rules/branches/main", func(w http.ResponseWriter, req *http.Request) {
				if tc.noRequired {
					io.WriteString(w, `[]`)
					return
				}
				if tc.readError {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if tc.paged && req.URL.Query().Get("page") != "2" {
					w.Header().Set("Link", `<https://api.github.com/repos/owner/repo/rules/branches/main?page=2>; rel="next"`)
					_, _ = io.WriteString(w, `[]`)
					return
				}
				_, _ = io.WriteString(w, `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"ruleset","integration_id":42}]}}]`)
			})
			mux.HandleFunc("GET /repos/owner/repo/commits/head/check-runs", func(w http.ResponseWriter, req *http.Request) {
				if tc.paged && req.URL.Query().Get("page") != "2" {
					w.Header().Set("Link", `<https://api.github.com/repos/owner/repo/commits/head/check-runs?page=2>; rel="next"`)
					_, _ = io.WriteString(w, `{"check_runs":[]}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"check_runs":%s}`, tc.runs)
			})
			mux.HandleFunc("GET /repos/owner/repo/commits/head/statuses", func(w http.ResponseWriter, req *http.Request) {
				if tc.paged && req.URL.Query().Get("page") != "2" {
					w.Header().Set("Link", `<https://api.github.com/repos/owner/repo/commits/head/statuses?page=2>; rel="next"`)
					_, _ = io.WriteString(w, `[]`)
					return
				}
				_, _ = io.WriteString(w, tc.statuses)
			})
			gh, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: handlerTransport{handler: mux}}))
			if err != nil {
				t.Fatal(err)
			}
			got, held, err := missingRequiredChecks(t.Context(), gh, "owner", "repo", "main", "head", tc.observeAll)
			if (err != nil) != tc.readError || !slices.Equal(got, tc.want) || held != tc.held {
				t.Fatalf("got %v, held %t, %v; want %v, held %t, error %t", got, held, err, tc.want, tc.held, tc.readError)
			}
		})
	}
}

func TestMissingChecksDoNotReadAsGreen(t *testing.T) {
	for _, tc := range []struct {
		name, runs, message    string
		finalRuns              string
		reviewBudget           bool
		exhausted              bool
		wantReady, wantRequeue bool
		spareBudget, oldHead   bool
		initialDraft           bool
		wantLimit              bool
		ciFindings, greenCI    bool
	}{
		{name: "missing checks wait for initial CI", runs: `[]`, wantRequeue: true},
		{name: "fresh failed CI proceeds to repair", runs: `[{"name":"failed","status":"completed","conclusion":"failure"}]`, ciFindings: true},
		{name: "failed CI repairs while a plan is held", runs: `[{"name":"failed","status":"completed","conclusion":"failure"},{"name":"plan","status":"completed","conclusion":"action_required"}]`, ciFindings: true},
		{name: "expired refresh with failed CI proceeds to repair", runs: `[{"name":"failed","status":"completed","conclusion":"failure"}]`, message: clonemanager.RefreshCommitMessage + "\n\nRefresh-Base: 1111111111111111111111111111111111111111", oldHead: true, ciFindings: true},
		{name: "draft is a hold before recovery reads", runs: `[]`, initialDraft: true},
		{name: "green draft does not advertise readiness", runs: `[{"name":"build","status":"completed","conclusion":"success"}]`, initialDraft: true, greenCI: true},
		{name: "completed checks remain green", runs: `[{"name":"build","status":"completed","conclusion":"success"}]`, wantReady: true, greenCI: true},
		{name: "human approval hold", runs: `[{"name":"plan","status":"completed","conclusion":"action_required"}]`},
		{name: "fresh refresh head waits for CI", runs: `[]`, message: clonemanager.RefreshCommitMessage, wantRequeue: true},
		{name: "expired refresh head is not refreshed again", runs: `[]`, message: clonemanager.RefreshCommitMessage + "\n\nRefresh-Base: 1111111111111111111111111111111111111111", oldHead: true},
		{name: "CI arriving before push stops recovery", runs: `[]`, finalRuns: `[{"name":"build","status":"in_progress"}]`, wantRequeue: true},
		{name: "plan hold arriving before push stops recovery", runs: `[]`, finalRuns: `[{"name":"plan","status":"completed","conclusion":"action_required"}]`, wantRequeue: true},
		{name: "completed CI arriving before push stops recovery", runs: `[]`, finalRuns: `[{"name":"build","status":"completed","conclusion":"success"}]`, wantRequeue: true},
		{name: "new review keeps its budget renewal", runs: `[]`, reviewBudget: true},
		{name: "body-only review precedes maintenance with budget left", runs: `[]`, reviewBudget: true, spareBudget: true},
		{name: "last allowed commit waits for initial CI", runs: `[]`, exhausted: true, wantRequeue: true},
		{name: "expired exhausted head holds without refresh", runs: `[]`, exhausted: true, oldHead: true, wantLimit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var labels []string
			recoveryReads := 0
			late := false
			mux := http.NewServeMux()
			mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, _ *http.Request) {
				reviews := `[]`
				commitData := `{}`
				if tc.greenCI {
					commitData = `{"statusCheckRollup":{"contexts":{"nodes":[{"__typename":"CheckRun","databaseId":1,"name":"build","status":"COMPLETED","conclusion":"SUCCESS"}]}}}`
				}
				if tc.ciFindings {
					commitData = `{"statusCheckRollup":{"contexts":{"nodes":[{"__typename":"CheckRun","databaseId":1,"name":"failed","status":"COMPLETED","conclusion":"FAILURE"}]}}}`
				}
				if tc.reviewBudget {
					reviews = `[{"databaseId":1,"author":{"__typename":"User","login":"reviewer"},"authorAssociation":"MEMBER","state":"CHANGES_REQUESTED","body":"Add regression tests.","commit":{"oid":"head"}}]`
				}
				_, _ = fmt.Fprintf(w, `{"data":{"repository":{"pullRequests":{"nodes":[{"number":60,"mergeable":"MERGEABLE","headRefOid":"head","isDraft":%t,"commits":{"totalCount":1,"nodes":[{"commit":%s}]},"reviews":{"nodes":%s}}]}}}}`, tc.initialDraft, commitData, reviews)
			})
			mux.HandleFunc("GET /repos/owner/repo/branches/main", func(w http.ResponseWriter, _ *http.Request) {
				recoveryReads++
				contexts := []string{"build"}
				if tc.ciFindings {
					contexts = append(contexts, "failed")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"protection": map[string]any{"required_status_checks": map[string]any{"contexts": contexts}}})
			})
			mux.HandleFunc("GET /repos/owner/repo/rules/branches/main", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `[]`)
			})
			mux.HandleFunc("GET /repos/owner/repo/commits/head/check-runs", func(w http.ResponseWriter, _ *http.Request) {
				runs := tc.runs
				if late {
					runs = tc.finalRuns
				}
				_, _ = fmt.Fprintf(w, `{"check_runs":%s}`, runs)
			})
			mux.HandleFunc("GET /repos/owner/repo/commits/head/statuses", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `[]`)
			})
			mux.HandleFunc("GET /repos/owner/repo/commits/head", func(w http.ResponseWriter, _ *http.Request) {
				when := time.Now().UTC()
				if tc.reviewBudget || tc.oldHead {
					when = when.Add(-2 * time.Hour)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]any{"message": tc.message, "committer": map[string]any{"date": when.Format(time.RFC3339)}}})
			})
			mux.HandleFunc("POST /repos/owner/repo/issues/60/labels", func(w http.ResponseWriter, req *http.Request) {
				if err := json.NewDecoder(req.Body).Decode(&labels); err != nil {
					t.Fatal(err)
				}
				_, _ = io.WriteString(w, `[]`)
			})
			mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
				t.Errorf("unexpected request: %s %s", req.Method, req.URL)
				w.WriteHeader(http.StatusNotFound)
			})
			gh, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: handlerTransport{handler: mux}}))
			if err != nil {
				t.Fatal(err)
			}
			tmpl := template.Must(template.New("t").Parse("t"))
			var opts []changemanager.Option[PRData[*testRequest]]
			if tc.reviewBudget || tc.exhausted {
				maxCommits := 1
				if tc.spareBudget {
					maxCommits = 10
				}
				opts = append(opts, changemanager.WithMaxCommits[PRData[*testRequest]](maxCommits), changemanager.WithDynamicCommitBudget[PRData[*testRequest]](), changemanager.WithFindingsIteration[PRData[*testRequest]]())
			}
			if tc.ciFindings {
				opts = append(opts, changemanager.WithFindingsIteration[PRData[*testRequest]]())
			}
			cm, err := changemanager.New[PRData[*testRequest]]("test-identity", tmpl, tmpl, opts...)
			if err != nil {
				t.Fatal(err)
			}
			r := &PRReconciler[*testRequest, *testResult, testCallbacks]{changeManager: cm, missingCheckRecoveryAfter: time.Hour}
			r.identity = "test-identity"
			if tc.reviewBudget || tc.ciFindings {
				session, err := cm.NewSession(t.Context(), gh, pathResource("mod/go.mod"))
				if err != nil {
					t.Fatal(err)
				}
				if tc.reviewBudget && (session.State().HitMaxCommits() == tc.spareBudget || !session.HasUnresolvedReviews()) {
					t.Fatal("fixture has the wrong budget or no actionable human review")
				}
				if tc.ciFindings && (!session.State().HasFindings() || session.HasUnresolvedReviews()) {
					t.Fatal("fixture must have CI findings without review findings")
				}
				if handled, err := r.recoverMissingChecks(t.Context(), pathResource("mod/go.mod"), session, gh); handled || err != nil {
					t.Fatalf("recovery intercepted normal review repair: handled %t, %v", handled, err)
				}
				return
			}
			err = r.reconcilePath(t.Context(), pathResource("mod/go.mod"), gh)
			if tc.initialDraft && recoveryReads != 0 {
				t.Fatal("draft performed recovery reads")
			}
			_, _, requeued := workqueue.GetRequeueOptions(err)
			if requeued != tc.wantRequeue || (err != nil && !requeued) {
				t.Fatalf("reconcile: %v, want requeue %t", err, tc.wantRequeue)
			}
			if got := slices.Contains(labels, "test-identity/ready-for-review"); got != tc.wantReady {
				t.Fatalf("ready label %t, want %t", got, tc.wantReady)
			}
			if got := slices.Contains(labels, "test-identity/turn-limit"); got != tc.wantLimit {
				t.Fatalf("turn-limit label %t, want %t", got, tc.wantLimit)
			}
			if tc.finalRuns != "" {
				session, err := cm.NewSession(t.Context(), gh, pathResource("mod/go.mod"))
				if err != nil {
					t.Fatal(err)
				}
				late = true
				err = r.checkRecoveryReady(t.Context(), pathResource("mod/go.mod"), session, gh, false, session.CommitCount())
				if _, _, ok := workqueue.GetRequeueOptions(err); !ok {
					t.Fatalf("final CI change must stop publication: %v", err)
				}
			}
		})
	}
}
