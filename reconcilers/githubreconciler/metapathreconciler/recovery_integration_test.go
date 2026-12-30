/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/changemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/clonemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/gitsign"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/gitsign/gitsigntest"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/chainguard-dev/clog"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/go-github/v88/github"
	"golang.org/x/oauth2"
)

func TestMissingCIRecoveryRejectsBaseRevalidation(t *testing.T) {
	_, err := NewPR[*testRequest, *testResult, testCallbacks](t.Context(), "test-identity", &recordingAnalyzer{}, nil, nil, nil, nil, nil, WithMissingCheckRecovery(time.Hour), WithBaseRevalidation())
	if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("incompatible recovery options: %v", err)
	}
}

func TestReconcileMissingCIRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, hold                                        string
		foreign, crossRepo, moveAtLease, lateCI, lateHold bool
		moveOnRepair                                      bool
		lateReview                                        bool
		latePending                                       bool
		legacy                                            bool
		legacyFresh, alreadyCurrent                       bool
		wantDelay                                         time.Duration
		lateLimit, initialLimit, noFix                    bool
		gaveUp                                            bool
		wantLimitAfterPush                                bool
		noRequired, pendingStatus                         bool
		mixedCI, wantBudgetLog                            bool
		budget                                            int
		wantLeases                                        int
		wantPush                                          bool
	}{
		{name: "refresh then repair against the actual base", wantLeases: 1, wantPush: true},
		{name: "legacy inflated comparison refreshes within actual budget", legacy: true, wantLeases: 1, wantPush: true},
		{name: "expired legacy consistent head converts once to trailer format", legacy: true, legacyFresh: true, wantLeases: 1, wantPush: true},
		{name: "missing CI head containing main waits for a newer base", legacy: true, legacyFresh: true, alreadyCurrent: true, wantDelay: time.Hour},
		{name: "optional protected plan holds comparison refresh", legacy: true, noRequired: true, lateCI: true},
		{name: "pending legacy status holds comparison refresh", legacy: true, pendingStatus: true, lateCI: true},
		{name: "two-commit refresh fits exact remaining budget", budget: 4, wantLeases: 1, wantPush: true, wantLimitAfterPush: true},
		{name: "two-commit refresh cannot overspend one remaining commit", budget: 3, wantDelay: time.Hour, wantBudgetLog: true},
		{name: "mixed failed and missing CI uses last commit for repair", budget: 3, mixedCI: true, wantBudgetLog: true, wantLeases: 1},
		{name: "late turn-limit hold prevents publication", lateLimit: true, wantLeases: 1},
		{name: "existing turn limit is preserved", initialLimit: true},
		{name: "fix mode disabled prevents publication", noFix: true},
		{name: "gave-up status permits missing-CI recovery", gaveUp: true, wantLeases: 1, wantPush: true},
		{name: "compare to repair lease race", moveOnRepair: true, wantLeases: 1, wantPush: true},
		{name: "foreign author", foreign: true},
		{name: "cross-repository PR", crossRepo: true},
		{name: "draft", hold: "draft"},
		{name: "assignee", hold: "assignee"},
		{name: "skip label", hold: "skip"},
		{name: "fork head", hold: "fork"},
		{name: "moved API head", hold: "head"},
		{name: "moved leased head", moveAtLease: true, wantLeases: 1},
		{name: "plan hold during merge", lateCI: true, wantLeases: 1},
		{name: "takeover during merge", lateHold: true, wantLeases: 1},
		{name: "review body arriving during merge", lateReview: true, wantLeases: 1},
		{name: "pending CI first seen in final session", latePending: true, wantLeases: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initDefaultBranchRepo(t)
			wt, err := repo.Worktree()
			if err != nil {
				t.Fatal(err)
			}
			dir := wt.Filesystem.Root()
			t.Cleanup(clonemanager.SetRepoURLForTesting(func(*githubreconciler.Resource) string { return "file://" + dir }))
			initial, err := repo.Head()
			if err != nil {
				t.Fatal(err)
			}
			const path = "mod/go.mod"
			branch := "test-identity/" + githubreconciler.PathToBranchSuffix(path)
			if err := wt.Checkout(&gogit.CheckoutOptions{Create: true, Branch: plumbing.NewBranchReferenceName(branch)}); err != nil {
				t.Fatal(err)
			}
			commit := func(path, contents string) plumbing.Hash {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, path), []byte(contents), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, err := wt.Add(path); err != nil {
					t.Fatal(err)
				}
				h, err := wt.Commit(contents, &gogit.CommitOptions{Author: &object.Signature{Name: "original", Email: "original@example.com", When: time.Now().Add(-2 * time.Hour)}})
				if err != nil {
					t.Fatal(err)
				}
				return h
			}
			commit(path, "module example.com/updated\n")
			head := commit("review-fix.txt", "preserve the review repair\n")
			if err := wt.Checkout(&gogit.CheckoutOptions{Branch: plumbing.NewBranchReferenceName("main")}); err != nil {
				t.Fatal(err)
			}
			prior := commit("base-one.txt", "main changed\n")
			if tc.legacy {
				for i := range 12 {
					prior = commit("base-one.txt", fmt.Sprintf("main %d\n", i))
				}
			}
			base := commit("base-two.txt", "main changed again\n")
			if tc.legacy {
				if tc.alreadyCurrent {
					prior = base
				}
				tree, err := exec.CommandContext(t.Context(), "git", "-C", dir, "merge-tree", "--write-tree", "--merge-base="+initial.Hash().String(), prior.String(), head.String()).Output()
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), "git", "-C", dir, "-c", "user.name=fixture", "-c", "user.email=fixture@example.com", "-c", "commit.gpgsign=false", "commit-tree", strings.TrimSpace(string(tree)), "-p", prior.String(), "-p", head.String(), "-m", clonemanager.RefreshCommitMessage)
				when := time.Now().Add(-2 * time.Hour).Format(time.RFC3339)
				cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+when, "GIT_COMMITTER_DATE="+when)
				out, err := cmd.Output()
				if err != nil {
					t.Fatal(err)
				}
				head = plumbing.NewHash(strings.TrimSpace(string(out)))
				if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), head)); err != nil {
					t.Fatal(err)
				}
			}
			apiHead := head
			repair, comparisonRefreshed := false, tc.legacyFresh
			var movedRepair plumbing.Hash
			commitCount := func() int {
				t.Helper()
				comparisonBase := initial.Hash()
				if comparisonRefreshed {
					comparisonBase = base
				}
				out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "rev-list", "--count", comparisonBase.String()+".."+apiHead.String()).Output()
				if err != nil {
					t.Fatal(err)
				}
				count, err := strconv.Atoi(strings.TrimSpace(string(out)))
				if err != nil {
					t.Fatal(err)
				}
				return count
			}
			leases, prReads, checks := 0, 0, 0
			sessionReads := 0
			meta := clonemanager.NewMeta(t.Context(), func(context.Context, string, string) (oauth2.TokenSource, error) {
				leases++
				if tc.moveAtLease {
					if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), base)); err != nil {
						t.Fatal(err)
					}
				}
				return clonemanager.StaticTokenSource(""), nil
			}, "test-identity", gitsigntest.New(t, "test-identity@chainguard.dev", gitsign.GoogleIssuer), clonemanager.WithGitCLI())
			limitWritten := false
			mux := http.NewServeMux()
			mux.HandleFunc("POST /repos/owner/repo/issues/60/labels", func(w http.ResponseWriter, req *http.Request) {
				var labels []string
				if err := json.NewDecoder(req.Body).Decode(&labels); err != nil {
					t.Fatal(err)
				}
				if !tc.wantLimitAfterPush || !slices.Equal(labels, []string{"test-identity/turn-limit"}) {
					t.Fatalf("unexpected labels: %v", labels)
				}
				limitWritten = true
				io.WriteString(w, `[]`)
			})
			mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, req *http.Request) {
				var q struct{ Query string }
				if err := json.NewDecoder(req.Body).Decode(&q); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(q.Query, "pullRequest(") {
					fmt.Fprintf(w, `{"data":{"repository":{"pullRequest":{"viewerDidAuthor":%t,"isCrossRepository":%t}}}}`, !tc.foreign, tc.crossRepo)
					return
				}
				count, contexts := commitCount(), `[]`
				sessionReads++
				reviews := `[]`
				labels := `[]`
				if tc.gaveUp {
					labels = `[{"name":"test-identity/too-hard-need-human"}]`
				}
				if tc.initialLimit {
					labels = `[{"name":"test-identity/turn-limit"}]`
				}
				if tc.lateReview && sessionReads > 1 {
					reviews = fmt.Sprintf(`[{"databaseId":1,"author":{"__typename":"User","login":"reviewer"},"authorAssociation":"MEMBER","state":"CHANGES_REQUESTED","body":"Add regression tests.","commit":{"oid":%q}}]`, apiHead.String())
				}
				if tc.latePending && sessionReads > 1 {
					contexts = `[{"__typename":"CheckRun","databaseId":1,"name":"build","status":"IN_PROGRESS"}]`
				}
				if repair || tc.mixedCI {
					contexts = `[{"__typename":"CheckRun","databaseId":1,"name":"build","status":"COMPLETED","conclusion":"FAILURE"}]`
				}
				fmt.Fprintf(w, `{"data":{"repository":{"pullRequests":{"nodes":[{"number":60,"mergeable":"MERGEABLE","headRefOid":%q,"labels":{"nodes":%s},"commits":{"totalCount":%d,"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"nodes":%s}}}}]},"reviews":{"nodes":%s}}]}}}}`, apiHead.String(), labels, count, contexts, reviews)
			})
			mux.HandleFunc("GET /repos/owner/repo/branches/main", func(w http.ResponseWriter, _ *http.Request) {
				contexts := `["build"]`
				if tc.mixedCI {
					contexts = `["build","missing"]`
				}
				if tc.noRequired {
					contexts = `[]`
				}
				fmt.Fprintf(w, `{"commit":{"sha":%q},"protection":{"required_status_checks":{"contexts":%s}}}`, base.String(), contexts)
			})
			mux.HandleFunc("GET /repos/owner/repo/rules/branches/main", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `[]`) })
			mux.HandleFunc("GET /repos/owner/repo/commits/{sha}/check-runs", func(w http.ResponseWriter, _ *http.Request) {
				checks++
				if repair || tc.mixedCI {
					io.WriteString(w, `{"check_runs":[{"name":"build","status":"completed","conclusion":"failure"}]}`)
					return
				}
				if tc.lateCI && (checks > 1 || tc.legacy) {
					if tc.pendingStatus {
						io.WriteString(w, `{"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`)
						return
					}
					io.WriteString(w, `{"check_runs":[{"name":"plan","status":"completed","conclusion":"action_required"}]}`)
					return
				}
				io.WriteString(w, `{"check_runs":[]}`)
			})
			mux.HandleFunc("GET /repos/owner/repo/commits/{sha}/statuses", func(w http.ResponseWriter, _ *http.Request) {
				if tc.pendingStatus {
					io.WriteString(w, `[{"context":"external","state":"pending"}]`)
					return
				}
				io.WriteString(w, `[]`)
			})
			mux.HandleFunc("GET /repos/owner/repo/commits/{sha}", func(w http.ResponseWriter, req *http.Request) {
				remote, err := gogit.PlainOpen(dir)
				if err != nil {
					t.Fatal(err)
				}
				commit, err := remote.CommitObject(plumbing.NewHash(req.PathValue("sha")))
				if err != nil {
					t.Fatal(err)
				}
				parents := make([]*github.Commit, 0, len(commit.ParentHashes))
				for _, parent := range commit.ParentHashes {
					parents = append(parents, &github.Commit{SHA: new(parent.String())})
				}
				_ = json.NewEncoder(w).Encode(&github.RepositoryCommit{Commit: &github.Commit{Message: new(commit.Message), Committer: &github.CommitAuthor{Date: &github.Timestamp{Time: commit.Committer.When}}}, Parents: parents})
			})
			mux.HandleFunc("GET /repos/owner/repo/pulls/60", func(w http.ResponseWriter, _ *http.Request) {
				prReads++
				count := commitCount()
				pr := &github.PullRequest{State: new("open"), Commits: new(count), Head: &github.PullRequestBranch{SHA: new(apiHead.String()), Ref: new(branch), Repo: &github.Repository{FullName: new("owner/repo")}}, Base: &github.PullRequestBranch{Ref: new("main"), SHA: new(initial.Hash().String())}}
				if comparisonRefreshed {
					pr.Base.SHA = new(base.String())
				}
				if tc.gaveUp {
					pr.Labels = []*github.Label{{Name: new("test-identity/too-hard-need-human")}}
				}
				if tc.initialLimit || (tc.lateLimit && prReads > 1) {
					pr.Labels = []*github.Label{{Name: new("test-identity/turn-limit")}}
				}
				hold := tc.hold
				if tc.lateHold && prReads > 1 {
					hold = "skip"
				}
				switch hold {
				case "draft":
					pr.Draft = new(true)
				case "assignee":
					pr.Assignees = []*github.User{{Login: new("human")}}
				case "skip":
					pr.Labels = []*github.Label{{Name: new("skip:test-identity")}}
				case "fork":
					pr.Head.Repo.FullName = new("another/repo")
				case "head":
					pr.Head.SHA = new(base.String())
				}
				json.NewEncoder(w).Encode(pr)
			})
			mux.HandleFunc("GET /repos/owner/repo/compare/{comparison}", func(w http.ResponseWriter, req *http.Request) {
				left, right, ok := strings.Cut(req.PathValue("comparison"), "...")
				if !ok {
					t.Fatal("invalid comparison")
				}
				out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "merge-base", left, right).Output()
				if err != nil {
					t.Fatal(err)
				}
				mergeBase := plumbing.NewHash(strings.TrimSpace(string(out)))
				if repair && comparisonRefreshed {
					if tc.moveOnRepair {
						if err := wt.Checkout(&gogit.CheckoutOptions{Hash: apiHead}); err != nil {
							t.Fatal(err)
						}
						movedRepair = commit("concurrent-repair.txt", "human pushed during compare\n")
						if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), movedRepair)); err != nil {
							t.Fatal(err)
						}
					}
				}
				countOut, err := exec.CommandContext(t.Context(), "git", "-C", dir, "rev-list", "--count", left+".."+right).Output()
				if err != nil {
					t.Fatal(err)
				}
				count, err := strconv.Atoi(strings.TrimSpace(string(countOut)))
				if err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(w, `{"merge_base_commit":{"sha":%q},"ahead_by":%d}`, mergeBase.String(), count)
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
			budget := tc.budget
			if budget == 0 {
				budget = 8
			}
			cm, err := changemanager.New[PRData[*testRequest]]("test-identity", tmpl, tmpl, changemanager.WithFindingsIteration[PRData[*testRequest]](), changemanager.WithMaxCommits[PRData[*testRequest]](budget))
			if err != nil {
				t.Fatal(err)
			}
			mode := ModeFix
			if tc.noFix {
				mode = ModeNone
			}
			r, err := NewPR[*testRequest, *testResult, testCallbacks](t.Context(), "test-identity", &recordingAnalyzer{}, cm, meta, nil, nil, nil, WithMode(mode), WithMissingCheckRecovery(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			ctx := clog.WithLogger(t.Context(), clog.New(slog.NewJSONHandler(&logs, nil)))
			budgetRepair := errors.New("observed last-budget repair")
			if tc.mixedCI {
				r.buildRequest = func(context.Context, *changemanager.Session[PRData[*testRequest]], *gogit.Worktree, []callbacks.Finding) (*testRequest, error) {
					return &testRequest{}, nil
				}
				r.buildCallbacks = func(context.Context, *changemanager.Session[PRData[*testRequest]], *clonemanager.Lease) (testCallbacks, error) {
					return testCallbacks{}, budgetRepair
				}
			}
			err = r.Reconcile(ctx, pathResource(path), gh)
			if tc.wantBudgetLog && !strings.Contains(logs.String(), "CI head refresh cannot fit the remaining repair budget") {
				t.Fatal("budget refusal did not log its cause")
			}
			if tc.mixedCI && !errors.Is(err, budgetRepair) {
				t.Fatalf("last-budget repair: got %v, want %v", err, budgetRepair)
			}
			if tc.wantPush && err != nil {
				t.Fatal(err)
			}
			if (tc.moveAtLease || tc.hold == "head") && !errors.Is(err, clonemanager.ErrBranchMoved) {
				t.Fatalf("moved head: got %v, want ErrBranchMoved", err)
			}
			if !tc.moveAtLease && tc.hold != "head" && !tc.lateCI && !tc.latePending && tc.wantDelay == 0 && !tc.mixedCI && err != nil {
				t.Fatalf("held recovery should finish without retrying: %v", err)
			}
			if tc.wantDelay > 0 {
				if delay, _, ok := workqueue.GetRequeueOptions(err); !ok || delay != tc.wantDelay {
					t.Fatalf("requeue delay: got %v (%v), want %v", delay, err, tc.wantDelay)
				}
			}
			if tc.lateCI || tc.latePending {
				if _, _, ok := workqueue.GetRequeueOptions(err); !ok {
					t.Fatalf("late CI must requeue: %v", err)
				}
			}
			if leases != tc.wantLeases {
				t.Fatalf("clone acquisitions %d, want %d", leases, tc.wantLeases)
			}
			remote, err := gogit.PlainOpen(dir)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := remote.Reference(plumbing.NewBranchReferenceName(branch), true)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.wantPush {
				want := head
				if tc.moveAtLease {
					want = base
				}
				if ref.Hash() != want {
					t.Fatalf("held recovery changed remote: %s, want %s", ref.Hash(), want)
				}
				return
			}
			merged, err := remote.CommitObject(ref.Hash())
			if err != nil {
				t.Fatal(err)
			}
			if len(merged.ParentHashes) != 2 || merged.ParentHashes[1] != base || merged.PGPSignature == "" {
				t.Fatalf("wrong signed merge parents: %v", merged.ParentHashes)
			}
			anchor, err := remote.CommitObject(merged.ParentHashes[0])
			if err != nil {
				t.Fatal(err)
			}
			baseCommit, err := remote.CommitObject(base)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(anchor.ParentHashes, []plumbing.Hash{baseCommit.ParentHashes[0], head}) || anchor.PGPSignature == "" {
				t.Fatalf("wrong signed anchor parents: %v", anchor.ParentHashes)
			}
			// Drive the next real repair far enough to inspect its leased base.
			apiHead = ref.Hash()
			repair = true
			comparisonRefreshed = false
			// The post-push guard still holds if the provider lags the head update.
			session, err := cm.NewSession(t.Context(), gh, pathResource(path))
			if err != nil {
				t.Fatal(err)
			}
			if err := r.checkRefreshedComparison(t.Context(), pathResource(path), session, gh); err == nil {
				t.Fatal("stale published comparison did not hold")
			} else if delay, _, ok := workqueue.GetRequeueOptions(err); !ok || delay != time.Hour {
				t.Fatalf("stale published comparison: %v", err)
			}
			if leases != 1 {
				t.Fatalf("stale comparison acquired %d clones, want only the initial refresh", leases)
			}
			// Model the normal final merge advancing the provider's comparison.
			// The fixture derives counts and merge bases from the real Git graph.
			comparisonRefreshed = true
			if tc.wantLimitAfterPush {
				if err := r.Reconcile(t.Context(), pathResource(path), gh); err != nil {
					t.Fatal(err)
				}
				if !limitWritten || leases != 1 {
					t.Fatalf("budget not enforced after final allowed refresh: limit=%t leases=%d", limitWritten, leases)
				}
				return
			}
			observed := errors.New("observed repair lease")
			r.buildRequest = func(context.Context, *changemanager.Session[PRData[*testRequest]], *gogit.Worktree, []callbacks.Finding) (*testRequest, error) {
				return &testRequest{}, nil
			}
			r.buildCallbacks = func(ctx context.Context, _ *changemanager.Session[PRData[*testRequest]], lease *clonemanager.Lease) (testCallbacks, error) {
				if lease.BaseCommit() != base {
					t.Errorf("repair base %s, want %s", lease.BaseCommit(), base)
				}
				history := clonemanager.HistoryCallbacks(lease.Repo(), lease.BaseCommit())
				commits, err := history.ListCommits(ctx, 0, 10)
				if err != nil || len(commits.Commits) != 1 {
					t.Errorf("anchored refresh history: %+v, %v", commits, err)
				}
				return testCallbacks{}, observed
			}
			if tc.moveOnRepair {
				if err := r.Reconcile(t.Context(), pathResource(path), gh); !errors.Is(err, clonemanager.ErrBranchMoved) {
					t.Fatalf("stale repair lease: %v", err)
				}
				ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
				if err != nil || ref.Hash() != movedRepair {
					t.Fatalf("concurrent repair push lost: %v, %v", ref, err)
				}
				return
			}
			if err := r.Reconcile(t.Context(), pathResource(path), gh); !errors.Is(err, observed) {
				t.Fatalf("next repair did not use validated lease: %v", err)
			}
		})
	}
}
