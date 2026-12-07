/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"context"
	"errors"
	"fmt"
	"testing"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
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

			wants, err := r.revalidate(t.Context(), cloneMgr, pathResource("mod/go.mod"), "main", 1)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("revalidate error: got = %v, want = %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("revalidate: %v", err)
			}
			if wants != tt.wantWants {
				t.Errorf("revalidate wants change: got = %t, want = %t", wants, tt.wantWants)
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

// An analyzer run outside revalidation, such as the pass that writes the
// fix, must not read as base revalidation.
func TestIsBaseRevalidationIsFalseOutsideRevalidation(t *testing.T) {
	if IsBaseRevalidation(t.Context()) {
		t.Error("IsBaseRevalidation: got = true for a context revalidation did not mark, want = false")
	}
}
