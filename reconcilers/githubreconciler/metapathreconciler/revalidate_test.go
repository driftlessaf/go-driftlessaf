/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/go-cmp/cmp"
)

// fixedAnalyzer returns fixed diagnostics and a fixed error from every Analyze.
type fixedAnalyzer struct {
	diags []Diagnostic
	err   error
}

func (a fixedAnalyzer) Analyze(context.Context, *gogit.Worktree, []string, ...Diagnostic) ([]Diagnostic, error) {
	return a.diags, a.err
}

func TestRevalidate(t *testing.T) {
	errBump := errors.New("failed to fetch https://example.com/src.tar.xz: 404 Not Found")

	tests := []struct {
		name      string
		analyzer  fixedAnalyzer
		wantWants bool
		wantErr   error
	}{{
		name: "no diagnostics wants no change",
	}, {
		name:      "unfixed diagnostic wants a change",
		analyzer:  fixedAnalyzer{diags: []Diagnostic{{Path: "mod/go.mod", Rule: "outdated"}}},
		wantWants: true,
	}, {
		name:      "fixed diagnostic on a clean worktree wants no change",
		analyzer:  fixedAnalyzer{diags: []Diagnostic{{Path: "mod/go.mod", Rule: "informational", Fixed: true}}},
		wantWants: false,
	}, {
		name:      "change wanted but not applied wants a change",
		analyzer:  fixedAnalyzer{err: fmt.Errorf("updating package: %w: %w", ErrChangeWanted, errBump)},
		wantWants: true,
	}, {
		name:     "other analyzer error is returned",
		analyzer: fixedAnalyzer{err: fmt.Errorf("updating package: %w", errBump)},
		wantErr:  errBump,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initDefaultBranchRepo(t)
			cloneMgr, err := newTestCloneMeta(t).Get("owner", "repo")
			if err != nil {
				t.Fatalf("Get clone manager: %v", err)
			}
			r := &PRReconciler[*testRequest, *testResult, testCallbacks]{analyzer: tt.analyzer}

			rv, err := r.revalidate(t.Context(), cloneMgr, pathResource("mod/go.mod"), "main", 1, recordNothing)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("revalidate error: got = %v, want = %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("revalidate: %v", err)
			}
			if rv.wantsChange != tt.wantWants {
				t.Errorf("revalidate wants change: got = %t, want = %t", rv.wantsChange, tt.wantWants)
			}
		})
	}
}

// markRecorder wants a change on every run and records, per run, whether the
// run was marked as base revalidation.
type markRecorder struct {
	marks []bool
}

func (a *markRecorder) Analyze(ctx context.Context, _ *gogit.Worktree, paths []string, _ ...Diagnostic) ([]Diagnostic, error) {
	a.marks = append(a.marks, IsBaseRevalidation(ctx))
	return []Diagnostic{{Path: paths[0], Rule: "outdated"}}, nil
}

// An analyzer whose "no change wanted" answer on the base branch does not
// mean the update landed must know which run is base revalidation, because
// only that answer closes the PR. A reconciler cannot infer it from its own
// read of the PR: the framework decides to revalidate from its own session,
// which can differ. So only the base-branch run carries the mark, and the
// PR-branch run after it does not.
func TestNeedsRefreshMarksOnlyTheBaseBranchRun(t *testing.T) {
	repo := initDefaultBranchRepo(t)
	head, err := repo.Reference(plumbing.NewBranchReferenceName("main"), true)
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	const branch = "test-identity/mod-go.mod"
	if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), head.Hash())); err != nil {
		t.Fatalf("create branch: %v", err)
	}
	cloneMgr, err := newTestCloneMeta(t).Get("owner", "repo")
	if err != nil {
		t.Fatalf("Get clone manager: %v", err)
	}
	analyzer := &markRecorder{}
	r := &PRReconciler[*testRequest, *testResult, testCallbacks]{analyzer: analyzer}

	if _, _, err := r.needsRefresh(t.Context(), cloneMgr, 1, pathResource("mod/go.mod"), branch); err != nil {
		t.Fatalf("needsRefresh: %v", err)
	}

	if diff := cmp.Diff([]bool{true, false}, analyzer.marks); diff != "" {
		t.Errorf("base revalidation marks per run, base branch first (-want, +got):\n%s", diff)
	}
}

// appendAnalyzer appends a line to every analyzed file and reports the edit as
// fixed. Its output is not a fixed point: analyzing a file it already edited
// appends the line again, so it wants a change on every branch.
type appendAnalyzer struct{}

func (appendAnalyzer) Analyze(_ context.Context, wt *gogit.Worktree, paths []string, _ ...Diagnostic) ([]Diagnostic, error) {
	diags := make([]Diagnostic, 0, len(paths))
	for _, p := range paths {
		abs := filepath.Join(wt.Filesystem.Root(), p)
		content, err := os.ReadFile(abs)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(abs, append(content, appendedLine...), 0o644); err != nil {
			return nil, err
		}
		diags = append(diags, Diagnostic{Path: p, Rule: "outdated", Fixed: true})
	}
	return diags, nil
}

const appendedLine = "require example.com/dep v1.0.0\n"

// fixedPointAnalyzer writes content to every analyzed file and reports the
// edit as fixed. Analyzing its own output changes nothing, so it wants a
// change only on a branch whose file differs from content.
type fixedPointAnalyzer struct {
	content string
}

func (a fixedPointAnalyzer) Analyze(_ context.Context, wt *gogit.Worktree, paths []string, _ ...Diagnostic) ([]Diagnostic, error) {
	diags := make([]Diagnostic, 0, len(paths))
	for _, p := range paths {
		if err := os.WriteFile(filepath.Join(wt.Filesystem.Root(), p), []byte(a.content), 0o644); err != nil {
			return nil, err
		}
		diags = append(diags, Diagnostic{Path: p, Rule: "outdated", Fixed: true})
	}
	return diags, nil
}

// deletingAnalyzer appends a line to every analyzed file, deletes the file at
// remove, and reports the edits as fixed. Like appendAnalyzer, its output is
// not a fixed point: the append wants a change on every branch.
type deletingAnalyzer struct {
	remove string
}

func (a deletingAnalyzer) Analyze(ctx context.Context, wt *gogit.Worktree, paths []string, prior ...Diagnostic) ([]Diagnostic, error) {
	diags, err := appendAnalyzer{}.Analyze(ctx, wt, paths, prior...)
	if err != nil {
		return nil, err
	}
	if err := os.Remove(filepath.Join(wt.Filesystem.Root(), a.remove)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return diags, nil
}

// removed, as a file's content in commitFiles, deletes the file instead.
const removed = "\x00removed"

// commitFiles points branch at parent, commits files on top of it in the
// repository's own worktree, and returns the new commit. A file whose content
// is removed is deleted.
func commitFiles(t *testing.T, repo *gogit.Repository, branch string, parent plumbing.Hash, files map[string]string) plumbing.Hash {
	t.Helper()
	ref := plumbing.NewBranchReferenceName(branch)
	if err := repo.Storer.SetReference(plumbing.NewHashReference(ref, parent)); err != nil {
		t.Fatalf("set %s: %v", branch, err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	if err := wt.Checkout(&gogit.CheckoutOptions{Branch: ref, Force: true}); err != nil {
		t.Fatalf("checkout %s: %v", branch, err)
	}
	for p, content := range files {
		if content == removed {
			if _, err := wt.Remove(p); err != nil {
				t.Fatalf("Remove %s: %v", p, err)
			}
			continue
		}
		abs := filepath.Join(wt.Filesystem.Root(), p)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if _, err := wt.Add(p); err != nil {
			t.Fatalf("Add %s: %v", p, err)
		}
	}
	commit, err := wt.Commit("commit on "+branch, &gogit.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
	})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return commit
}

// refreshDecision is what needsRefresh decides for an iterating PR.
type refreshDecision struct {
	ClosePR bool
	Refresh bool
}

// Base revalidation refreshes a PR from the default branch when the analyzer
// still wants a change on both branches. A refresh force-pushes, so it must
// happen only when the rebuild would change what the PR contains. Otherwise an
// analyzer whose own output is not a fixed point makes every reconcile push
// the same content again, or discards the agent's fix-up commits on top of
// the analyzer's commit.
func TestNeedsRefresh(t *testing.T) {
	const (
		branch  = "test-identity/mod-go.mod"
		initial = "module example.com/mod\n"
	)

	tests := []struct {
		name     string
		analyzer Analyzer
		// baseFiles, when set, are committed to main before the PR branch is
		// built on it.
		baseFiles map[string]string
		// mainFiles, when set, are committed to main after the commit that
		// the PR branch is built on.
		mainFiles map[string]string
		// prCommits are committed in order on top of main, including
		// baseFiles, to build the PR branch. needsRefresh runs after each one.
		prCommits []map[string]string
		// want lists the decision after each PR commit.
		want []refreshDecision
	}{{
		name:      "rebuild matching the PR keeps it",
		analyzer:  appendAnalyzer{},
		prCommits: []map[string]string{{"mod/go.mod": initial + appendedLine}},
		want:      []refreshDecision{{}},
	}, {
		name:      "rebuild matching the PR on a moved base keeps it",
		analyzer:  appendAnalyzer{},
		mainFiles: map[string]string{"other.txt": "unrelated\n"},
		prCommits: []map[string]string{{"mod/go.mod": initial + appendedLine}},
		want:      []refreshDecision{{}},
	}, {
		name:     "fix-up commit on top of a matching rebuild keeps the PR",
		analyzer: appendAnalyzer{},
		prCommits: []map[string]string{
			{"mod/go.mod": initial + appendedLine},
			{"mod/fix.go": "package mod\n"},
		},
		want: []refreshDecision{{}, {}},
	}, {
		name:     "fix-up commit reverting the update refreshes",
		analyzer: appendAnalyzer{},
		prCommits: []map[string]string{
			{"mod/go.mod": initial + appendedLine},
			{"mod/go.mod": initial},
		},
		want: []refreshDecision{{}, {Refresh: true}},
	}, {
		name:     "fix-up commit reverting a fixed-point analyzer's update refreshes",
		analyzer: fixedPointAnalyzer{content: initial + appendedLine},
		prCommits: []map[string]string{
			{"mod/go.mod": initial + appendedLine},
			{"mod/go.mod": initial},
		},
		want: []refreshDecision{{}, {Refresh: true}},
	}, {
		name:      "rebuild deleting a file, with a fix-up commit on top, keeps the PR",
		analyzer:  deletingAnalyzer{remove: "mod/old.txt"},
		baseFiles: map[string]string{"mod/old.txt": "old\n"},
		prCommits: []map[string]string{
			{"mod/go.mod": initial + appendedLine, "mod/old.txt": removed},
			{"mod/fix.go": "package mod\n"},
		},
		want: []refreshDecision{{}, {}},
	}, {
		name:      "fix-up commit restoring a deleted file refreshes",
		analyzer:  deletingAnalyzer{remove: "mod/old.txt"},
		baseFiles: map[string]string{"mod/old.txt": "old\n"},
		prCommits: []map[string]string{
			{"mod/go.mod": initial + appendedLine, "mod/old.txt": removed},
			{"mod/old.txt": "old\n"},
		},
		want: []refreshDecision{{}, {Refresh: true}},
	}, {
		name:      "newer update on the base refreshes",
		analyzer:  appendAnalyzer{},
		prCommits: []map[string]string{{"mod/go.mod": initial + "require example.com/dep v0.9.0\n"}},
		want:      []refreshDecision{{Refresh: true}},
	}, {
		name:     "newer update on the base refreshes a PR with fix-up commits",
		analyzer: appendAnalyzer{},
		prCommits: []map[string]string{
			{"mod/go.mod": initial + "require example.com/dep v0.9.0\n"},
			{"mod/fix.go": "package mod\n"},
		},
		want: []refreshDecision{{Refresh: true}, {Refresh: true}},
	}, {
		name:      "base change to the PR's file refreshes",
		analyzer:  appendAnalyzer{},
		mainFiles: map[string]string{"mod/go.mod": initial + "go 1.27\n"},
		prCommits: []map[string]string{{"mod/go.mod": initial + appendedLine}},
		want:      []refreshDecision{{Refresh: true}},
	}, {
		name:      "unfixed diagnostic on the base refreshes",
		analyzer:  fixedAnalyzer{diags: []Diagnostic{{Path: "mod/go.mod", Rule: "outdated"}}},
		prCommits: []map[string]string{{"mod/go.mod": initial + appendedLine}},
		want:      []refreshDecision{{Refresh: true}},
	}, {
		name:      "change wanted but not applied on the base refreshes",
		analyzer:  fixedAnalyzer{err: fmt.Errorf("updating package: %w", ErrChangeWanted)},
		prCommits: []map[string]string{{"mod/go.mod": initial + appendedLine}},
		want:      []refreshDecision{{Refresh: true}},
	}, {
		name:      "no change wanted on the base closes the PR",
		analyzer:  fixedAnalyzer{},
		prCommits: []map[string]string{{"mod/go.mod": initial + appendedLine}},
		want:      []refreshDecision{{ClosePR: true}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initDefaultBranchRepo(t)
			mainRef, err := repo.Reference(plumbing.NewBranchReferenceName("main"), true)
			if err != nil {
				t.Fatalf("resolve main: %v", err)
			}
			prBase := mainRef.Hash()
			if tt.baseFiles != nil {
				prBase = commitFiles(t, repo, "main", prBase, tt.baseFiles)
			}
			if tt.mainFiles != nil {
				commitFiles(t, repo, "main", prBase, tt.mainFiles)
			}
			cloneMgr, err := newTestCloneMeta(t).Get("owner", "repo")
			if err != nil {
				t.Fatalf("Get clone manager: %v", err)
			}
			r := &PRReconciler[*testRequest, *testResult, testCallbacks]{analyzer: tt.analyzer}

			got := make([]refreshDecision, 0, len(tt.prCommits))
			head := prBase
			for i, files := range tt.prCommits {
				head = commitFiles(t, repo, branch, head, files)

				var decision refreshDecision
				decision.ClosePR, decision.Refresh, err = r.needsRefresh(t.Context(), cloneMgr, i+2, pathResource("mod/go.mod"), branch)
				if err != nil {
					t.Fatalf("needsRefresh after PR commit %d: %v", i+1, err)
				}
				got = append(got, decision)
			}

			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("needsRefresh after each PR commit (-want, +got):\n%s", diff)
			}
		})
	}
}

// An analyzer run outside revalidation, such as the pass that writes the
// fix, must not read as base revalidation.
func TestIsBaseRevalidationIsFalseOutsideRevalidation(t *testing.T) {
	if IsBaseRevalidation(t.Context()) {
		t.Error("IsBaseRevalidation: got = true for a context revalidation did not mark, want = false")
	}
}
