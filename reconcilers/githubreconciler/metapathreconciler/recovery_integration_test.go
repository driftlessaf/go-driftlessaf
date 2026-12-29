/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
		wantLeases                                        int
		wantPush                                          bool
	}{
		{name: "refresh then repair against the actual base", wantLeases: 1, wantPush: true},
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
			commit("base-one.txt", "main changed\n")
			base := commit("base-two.txt", "main changed again\n")
			apiHead := head
			repair, comparisonRefreshed := false, false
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
			mux := http.NewServeMux()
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
				if tc.lateReview && sessionReads > 1 {
					reviews = fmt.Sprintf(`[{"databaseId":1,"author":{"__typename":"User","login":"reviewer"},"authorAssociation":"MEMBER","state":"CHANGES_REQUESTED","body":"Add regression tests.","commit":{"oid":%q}}]`, apiHead.String())
				}
				if tc.latePending && sessionReads > 1 {
					contexts = `[{"__typename":"CheckRun","databaseId":1,"name":"build","status":"IN_PROGRESS"}]`
				}
				if repair {
					contexts = `[{"__typename":"CheckRun","databaseId":1,"name":"build","status":"COMPLETED","conclusion":"FAILURE"}]`
				}
				fmt.Fprintf(w, `{"data":{"repository":{"pullRequests":{"nodes":[{"number":60,"mergeable":"MERGEABLE","headRefOid":%q,"commits":{"totalCount":%d,"nodes":[{"commit":{"statusCheckRollup":{"contexts":{"nodes":%s}}}}]},"reviews":{"nodes":%s}}]}}}}`, apiHead.String(), count, contexts, reviews)
			})
			mux.HandleFunc("GET /repos/owner/repo/branches/main", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"commit":{"sha":%q},"protection":{"required_status_checks":{"contexts":["build"]}}}`, base.String())
			})
			mux.HandleFunc("GET /repos/owner/repo/rules/branches/main", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `[]`) })
			mux.HandleFunc("GET /repos/owner/repo/commits/{sha}/check-runs", func(w http.ResponseWriter, _ *http.Request) {
				checks++
				if repair {
					io.WriteString(w, `{"check_runs":[{"name":"build","status":"completed","conclusion":"failure"}]}`)
					return
				}
				if tc.lateCI && checks > 1 {
					io.WriteString(w, `{"check_runs":[{"name":"plan","status":"completed","conclusion":"action_required"}]}`)
					return
				}
				io.WriteString(w, `{"check_runs":[]}`)
			})
			mux.HandleFunc("GET /repos/owner/repo/commits/{sha}/statuses", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `[]`) })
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
				fmt.Fprintf(w, `{"merge_base_commit":{"sha":%q}}`, mergeBase.String())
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
			cm, err := changemanager.New[PRData[*testRequest]]("test-identity", tmpl, tmpl, changemanager.WithFindingsIteration[PRData[*testRequest]]())
			if err != nil {
				t.Fatal(err)
			}
			r, err := NewPR[*testRequest, *testResult, testCallbacks](t.Context(), "test-identity", &recordingAnalyzer{}, cm, meta, nil, nil, nil, WithMode(ModeFix), WithMissingCheckRecovery(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			err = r.Reconcile(t.Context(), pathResource(path), gh)
			if tc.wantPush && err != nil {
				t.Fatal(err)
			}
			if (tc.moveAtLease || tc.hold == "head") && !errors.Is(err, clonemanager.ErrBranchMoved) {
				t.Fatalf("moved head: got %v, want ErrBranchMoved", err)
			}
			if !tc.moveAtLease && tc.hold != "head" && !tc.lateCI && !tc.latePending && err != nil {
				t.Fatalf("held recovery should finish without retrying: %v", err)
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
			if !slices.Equal(merged.ParentHashes, []plumbing.Hash{base, head}) || merged.PGPSignature == "" {
				t.Fatalf("wrong signed merge parents: %v", merged.ParentHashes)
			}
			// Drive the next real repair far enough to inspect its leased base.
			apiHead = ref.Hash()
			repair = true
			// The real main-first refresh leaves GitHub's old comparison intact.
			// Its imported main history must not start another repair or hit a limit.
			if err := r.Reconcile(t.Context(), pathResource(path), gh); err == nil {
				t.Fatal("stale published comparison did not hold")
			} else if delay, _, ok := workqueue.GetRequeueOptions(err); !ok || delay != time.Hour {
				t.Fatalf("stale published comparison: %v", err)
			}
			if leases != 1 {
				t.Fatalf("stale comparison acquired %d clones, want only the initial refresh", leases)
			}
			// Model a subsequent provider comparison refresh, as observed with a
			// same-base update. No head, content, hold or budget changes here.
			comparisonRefreshed = true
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
					t.Errorf("first-parent refresh history: %+v, %v", commits, err)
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
