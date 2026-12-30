/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package clonemanager

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

type refreshSigner struct{}

func (refreshSigner) Sign(r io.Reader) ([]byte, error) {
	if _, err := io.ReadAll(r); err != nil {
		return nil, err
	}
	return []byte("fixture-signature"), nil
}

func TestRefreshBranch(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		conflict, noSigner, denied, race bool
		revert, anchorConflict           bool
		two                              bool
		replace, attributes              bool
	}{
		{name: "retains review repairs and ordinary final parent ordering"},
		{name: "two commits preserve a recent mirror anchor", two: true},
		{name: "main revert cannot erase the original PR change", two: true, revert: true},
		{name: "anchor conflict leaves remote intact", two: true, anchorConflict: true},
		{name: "two-commit refresh preserves remote takeover", two: true, race: true},
		{name: "conflict leaves remote intact", conflict: true},
		{name: "unsigned refresh refused", noSigner: true},
		{name: "takeover before push", denied: true},
		{name: "concurrent remote push", race: true},
		{name: "replacement objects cannot change merge inputs", replace: true},
		{name: "local attributes cannot hide conflicts", conflict: true, attributes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, originalBase := initTestRepo(t)
			repo, err := git.PlainOpen(dir)
			if err != nil {
				t.Fatal(err)
			}
			wt, err := repo.Worktree()
			if err != nil {
				t.Fatal(err)
			}
			const branch = "test/recovery"
			if err := wt.Checkout(&git.CheckoutOptions{Create: true, Branch: plumbing.NewBranchReferenceName(branch)}); err != nil {
				t.Fatal(err)
			}
			commit := func(path, contents string) plumbing.Hash {
				t.Helper()
				writeTestFile(t, dir, path, contents, 0o644)
				if _, err := wt.Add(path); err != nil {
					t.Fatal(err)
				}
				h, err := wt.Commit(contents, &git.CommitOptions{Author: &object.Signature{Name: "Original author", Email: "human@example.com", When: time.Now()}, Signer: refreshSigner{}})
				if err != nil {
					t.Fatal(err)
				}
				return h
			}
			original := commit("packages/foo.yaml", "name: updated\n")
			head := commit("review-fix.txt", "keep this fix\n")
			if err := wt.Checkout(&git.CheckoutOptions{Branch: plumbing.NewBranchReferenceName("master")}); err != nil {
				t.Fatal(err)
			}
			path := "new-main-file.txt"
			if tc.conflict || tc.revert || tc.anchorConflict {
				path = "packages/foo.yaml"
			}
			anchor := plumbing.NewHash(originalBase)
			if tc.two {
				contents := "intermediate main contents\n"
				if tc.revert {
					contents = "name: updated\n"
				}
				anchor = commit(path, contents)
			}
			baseContents := "new main contents\n"
			if tc.revert || tc.anchorConflict {
				originalCommit, err := repo.CommitObject(plumbing.NewHash(originalBase))
				if err != nil {
					t.Fatal(err)
				}
				f, err := originalCommit.File("packages/foo.yaml")
				if err != nil {
					t.Fatal(err)
				}
				baseContents, err = f.Contents()
				if err != nil {
					t.Fatal(err)
				}
			}
			base := commit(path, baseContents)
			// A path-only clone ignores --depth; file:// exercises shallow fetches.
			t.Cleanup(SetRepoURLForTesting(func(*githubreconciler.Resource) string { return "file://" + dir }))
			var signer git.Signer = refreshSigner{}
			if tc.noSigner {
				signer = nil
			}
			mgr, err := New(t.Context(), staticTokenSource(""), "factory", signer, WithGitCLI())
			if err != nil {
				t.Fatal(err)
			}
			res := &githubreconciler.Resource{Owner: "tests", Repo: dir, Ref: "master", Path: "packages/foo.yaml", Type: githubreconciler.ResourceTypePath}
			lease, err := mgr.LeaseRef(t.Context(), res, branch, WithBaseCommit(plumbing.NewHash(originalBase)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lease.Return(t.Context()) }()
			writeTestFile(t, lease.WorkingTree(), "artifact.txt", "never sign me", 0o644)
			if tc.replace {
				if err := lease.Repo().Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName("refs/replace/"+base.String()), head)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.attributes {
				writeTestFile(t, lease.WorkingTree(), ".git/info/attributes", "packages/foo.yaml merge=union\n", 0o644)
			}
			fetchesBefore := lease.clone.fetches
			if _, err := lease.Repo().CommitObject(base); !errors.Is(err, plumbing.ErrObjectNotFound) {
				t.Fatalf("fixture already has the refresh base: %v", err)
			}
			if tc.anchorConflict {
				if _, err := exec.CommandContext(t.Context(), "git", "-C", dir, "merge-tree", "--write-tree", "--merge-base="+originalBase, head.String(), base.String()).Output(); err != nil {
					t.Fatalf("direct merge must succeed before testing anchor conflict: %v", err)
				}
			}
			wantRemote := head
			err = lease.RefreshBranch(t.Context(), branch, base, plumbing.NewHash(originalBase), func(context.Context) error {
				if tc.denied {
					return errors.New("human took over")
				}
				if tc.race {
					wantRemote = commit("concurrent.txt", "another writer\n")
					return repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), wantRemote))
				}
				return nil
			})
			if tc.conflict || tc.anchorConflict || tc.noSigner || tc.denied || tc.race {
				if err == nil {
					t.Fatal("refresh: got nil, want refusal")
				}
				if got := remoteBranchHash(t, dir, branch); got != wantRemote {
					t.Fatalf("remote changed on refused refresh: got %s, want %s", got, wantRemote)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantFetches := fetchesBefore + 1
			if tc.two {
				wantFetches++
			}
			if got, want := lease.clone.fetches, wantFetches; got != want {
				t.Errorf("fetch count after refresh: got %d, want %d", got, want)
			}
			remote, err := git.PlainOpen(dir)
			if err != nil {
				t.Fatal(err)
			}
			merged, err := remote.CommitObject(remoteBranchHash(t, dir, branch))
			if err != nil {
				t.Fatal(err)
			}
			expectedTree, err := exec.CommandContext(t.Context(), "git", "-C", dir, "--no-replace-objects", "merge-tree", "--write-tree", "--merge-base="+originalBase, head.String(), base.String()).Output()
			if err != nil {
				t.Fatal(err)
			}
			if got, want := merged.TreeHash.String(), strings.TrimSpace(string(expectedTree)); got != want {
				t.Fatalf("final tree: got %s, want direct merge %s", got, want)
			}
			a, err := remote.CommitObject(merged.ParentHashes[0])
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(a.ParentHashes, []plumbing.Hash{anchor, head}) || a.PGPSignature == "" {
				t.Fatalf("anchor lost mirror point or original head: %v", a.ParentHashes)
			}
			if !slices.Equal(merged.ParentHashes, []plumbing.Hash{a.Hash, base}) || strings.TrimSpace(merged.PGPSignature) != "fixture-signature" || merged.Author.Email != "factory@chainguard.dev" {
				t.Fatalf("merge parents %v, signature %q, author %q", merged.ParentHashes, merged.PGPSignature, merged.Author.Email)
			}
			if got, err := RefreshBase(merged.Message, merged.ParentHashes); err != nil || got != base {
				t.Fatalf("refresh metadata: got %s,%v; want %s", got, err, base)
			}
			for _, sha := range []plumbing.Hash{original, head} {
				c, err := remote.CommitObject(sha)
				if err != nil || strings.TrimSpace(c.PGPSignature) != "fixture-signature" || c.Author.Email != "human@example.com" {
					t.Fatalf("original commit changed: %s, %v", sha, err)
				}
			}
			tree, err := merged.Tree()
			if err != nil {
				t.Fatal(err)
			}
			wantFiles := map[string]string{"packages/foo.yaml": "name: updated\n", "review-fix.txt": "keep this fix\n"}
			if !tc.revert {
				wantFiles["new-main-file.txt"] = "new main contents\n"
			}
			for path, want := range wantFiles {
				file, err := tree.File(path)
				if err != nil {
					t.Fatal(err)
				}
				got, err := file.Contents()
				if err != nil || got != want {
					t.Errorf("%s: got %q, %v, want %q", path, got, err, want)
				}
			}
			if _, err := tree.File("artifact.txt"); !errors.Is(err, object.ErrFileNotFound) {
				t.Fatalf("artifact entered merge: %v", err)
			}
			// The next repair uses the actual merge-base, rather than walking
			// three PR commits into main's unrelated first-parent history.
			if err := lease.Return(t.Context()); err != nil {
				t.Fatal(err)
			}
			lease, err = mgr.LeaseRef(t.Context(), res, branch, WithCommitDepth(4), WithBaseCommit(base))
			if err != nil || lease.BaseCommit() != base {
				t.Fatalf("next repair base: %v, %v", lease, err)
			}
			if _, err := os.Stat(filepath.Join(lease.WorkingTree(), "review-fix.txt")); err != nil {
				t.Fatal(err)
			}
		})
	}
}
