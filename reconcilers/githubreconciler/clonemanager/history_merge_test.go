/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package clonemanager

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

func TestHistoryAfterGoGitDeepening(t *testing.T) {
	dir, base := initTestRepo(t)
	commitToTestRepo(t, dir, "second.yaml")
	commitToTestRepo(t, dir, "third.yaml")
	t.Cleanup(SetRepoURLForTesting(func(*githubreconciler.Resource) string { return "file://" + dir }))
	mgr, err := New(t.Context(), staticTokenSource(""), "factory", nil, WithGoGit())
	if err != nil {
		t.Fatal(err)
	}
	res := &githubreconciler.Resource{Owner: "tests", Repo: dir, Ref: "master", Path: "packages/foo.yaml", Type: githubreconciler.ResourceTypePath}
	first, err := mgr.LeaseRef(t.Context(), res, "master")
	if err != nil {
		t.Fatal(err)
	}
	pooled := first.clone
	if err := first.Return(t.Context()); err != nil {
		t.Fatal(err)
	}
	commitToTestRepo(t, dir, "fourth.yaml")
	deepened, err := mgr.LeaseRef(t.Context(), res, "master", WithCommitDepth(4))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deepened.Return(t.Context()) }()
	if deepened.clone != pooled || deepened.BaseCommit().String() != base {
		t.Fatal("fixture did not deepen the pooled clone to its original base")
	}
	commits, netChange, err := collectCommits(deepened.Repo(), deepened.BaseCommit())
	if err != nil || netChange || len(commits) != 3 {
		t.Fatalf("deepened history: got %d commits, net %t, %v; want 3 individual commits", len(commits), netChange, err)
	}
	result, err := HistoryCallbacks(deepened.Repo(), deepened.BaseCommit()).ListCommits(t.Context(), 0, 100)
	if err != nil || result.Total != 3 || len(result.Commits) != 3 || strings.HasPrefix(result.Commits[0].Message, "Net PR changes") {
		t.Fatalf("history callback: got %+v, %v; want 3 individual commits", result, err)
	}
}

func TestHistoryAfterMergingBase(t *testing.T) {
	for _, tc := range []struct {
		name      string
		baseFirst bool
		side      bool
		depth     int
	}{
		{name: "human merge"},
		{name: "human merge in shallow clone", depth: 3},
		{name: "human merge through topic", side: true},
		{name: "human merge through topic in shallow clone", side: true, depth: 4},
		{name: "maintenance merge", baseFirst: true},
		{name: "maintenance merge in shallow clone", baseFirst: true, depth: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, _ := initHistoryRepo(t, 2)
			wt, err := repo.Worktree()
			if err != nil {
				t.Fatal(err)
			}
			dir := wt.Filesystem.Root()
			commit := func(path, contents string) plumbing.Hash {
				t.Helper()
				writeTestFile(t, dir, path, contents, 0o644)
				if _, err := wt.Add(path); err != nil {
					t.Fatal(err)
				}
				hash, err := wt.Commit(contents, &gogit.CommitOptions{Author: testSig()})
				if err != nil {
					t.Fatal(err)
				}
				return hash
			}
			feature := plumbing.NewBranchReferenceName("feature")
			if err := wt.Checkout(&gogit.CheckoutOptions{Create: true, Branch: feature}); err != nil {
				t.Fatal(err)
			}
			original := commit("pr.txt", "PR change\n")
			if err := wt.Checkout(&gogit.CheckoutOptions{Branch: plumbing.Master}); err != nil {
				t.Fatal(err)
			}
			base := commit("main.txt", "unrelated main change\n")
			mergedIn := base
			if tc.side {
				mergedIn = commit("topic.txt", "topic change\n")
			}
			if err := wt.Checkout(&gogit.CheckoutOptions{Branch: feature}); err != nil {
				t.Fatal(err)
			}
			if tc.side {
				writeTestFile(t, dir, "topic.txt", "topic change\n", 0o644)
				if _, err := wt.Add("topic.txt"); err != nil {
					t.Fatal(err)
				}
			}
			writeTestFile(t, dir, "main.txt", "unrelated main change\n", 0o644)
			if _, err := wt.Add("main.txt"); err != nil {
				t.Fatal(err)
			}
			parents := []plumbing.Hash{original, mergedIn}
			if tc.baseFirst {
				parents = []plumbing.Hash{base, original}
			}
			merged, err := wt.Commit("merge main", &gogit.CommitOptions{Author: testSig(), Parents: parents})
			if err != nil {
				t.Fatal(err)
			}
			repair := commit("repair.txt", "review repair\n")
			cloned, err := gogit.PlainClone(filepath.Join(t.TempDir(), "clone"), false, &gogit.CloneOptions{
				URL: "file://" + dir, ReferenceName: feature, SingleBranch: true, Depth: tc.depth,
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.depth > 0 {
				if shallow, err := cloned.Storer.Shallow(); err != nil || len(shallow) == 0 {
					t.Fatalf("clone is not shallow: %v, %v", shallow, err)
				}
			}
			cb := HistoryCallbacks(cloned, base)
			result, err := cb.ListCommits(t.Context(), 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			if tc.baseFirst {
				if result.Total != 2 || len(result.Commits) != 2 {
					t.Fatalf("history: got %+v, want repair and merge change", result)
				}
				for i, want := range []struct {
					sha  plumbing.Hash
					file string
				}{{repair, "repair.txt"}, {merged, "pr.txt"}} {
					got := result.Commits[i]
					if got.SHA != want.sha.String()[:7] || len(got.Files) != 1 || got.Files[0].Path != want.file {
						t.Errorf("commit %d: got %+v, want %s changing only %s", i, got, want.sha, want.file)
					}
				}
			} else {
				if result.Total != 1 || len(result.Commits) != 1 || result.Commits[0].SHA != repair.String()[:7] || !strings.HasPrefix(result.Commits[0].Message, "Net PR changes since ") {
					t.Fatalf("history: got %+v, want one net HEAD change", result)
				}
				var paths []string
				for _, file := range result.Commits[0].Files {
					paths = append(paths, file.Path)
				}
				want := []string{"pr.txt", "repair.txt"}
				if tc.side {
					want = append(want, "topic.txt")
				}
				slices.Sort(paths)
				if !slices.Equal(paths, want) {
					t.Errorf("net files: got %v, want %v", paths, want)
				}
			}
			diff, err := cb.GetFileDiff(t.Context(), "pr.txt", "", "", 0, 10000)
			if err != nil || !strings.Contains(diff.Diff, "+PR change") {
				t.Fatalf("PR diff: got %+v, %v", diff, err)
			}
		})
	}
}
