/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package clonemanager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/commitscope"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/runbudget"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func TestVerifiedPush(t *testing.T) {
	denied := errors.New("stale tree")
	for _, tc := range []struct {
		name                                             string
		extraCommit, cancelBefore, cancelDuring, moveRef bool
		checkErr                                         error
		wantCheck                                        bool
		wantErr                                          error
		wantErrText                                      string
	}{
		{name: "approved", wantCheck: true},
		{name: "rejected", checkErr: denied, wantCheck: true, wantErr: denied},
		{name: "canceled", cancelBefore: true, wantErr: context.Canceled},
		{name: "cancel-during-check", cancelDuring: true, wantCheck: true, wantErr: context.Canceled},
		{name: "moved-local-ref", moveRef: true, wantCheck: true},
		{name: "different-parent", extraCommit: true, wantErrText: "one parent at the leased SHA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, base := initTestRepo(t)
			repoURL = func(*githubreconciler.Resource) string { return dir }
			t.Cleanup(func() { repoURL = defaultRemoteURL })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = runbudget.Start(ctx, runbudget.Budget{Total: time.Minute, Reserve: time.Second}, time.Now())
			mgr, err := New(ctx, staticTokenSource(""), "test", nil, WithGitCLI(), WithCommitScopeGuard(commitscope.DefaultDenylist()))
			if err != nil {
				t.Fatal(err)
			}
			l, err := mgr.Lease(ctx, &githubreconciler.Resource{Owner: "tests", Repo: dir, Ref: "master", Type: githubreconciler.ResourceTypePath, Path: "packages/foo.yaml"})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := l.Return(t.Context()); err != nil {
					t.Error(err)
				}
			}()
			const branch = "checked"
			ref := plumbing.NewBranchReferenceName(branch)
			var approved string
			ctx = WithPushCheck(ctx, func(parent, tree string) error {
				if parent != base || !plumbing.IsHash(tree) {
					t.Fatalf("bad approval input %s %s", parent, tree)
				}
				approved = tree
				if tc.cancelDuring {
					cancel()
				}
				if tc.moveRef {
					return l.Repo().Storer.SetReference(plumbing.NewHashReference(ref, plumbing.NewHash(base)))
				}
				return tc.checkErr
			})
			err = l.MakeAndPushChanges(ctx, branch, func(ctx context.Context, wt *git.Worktree) (string, error) {
				scope, _ := commitscope.ScopeFromContext(ctx)
				scope.MarkActive()
				if tc.extraCommit {
					if _, err := wt.Commit("intermediate", &git.CommitOptions{
						AllowEmptyCommits: true, Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
					}); err != nil {
						return "", err
					}
				}
				if tc.cancelBefore {
					cancel()
				}
				return "edit", os.WriteFile(filepath.Join(l.WorkingTree(), "packages/foo.yaml"), []byte("name: changed\n"), 0644)
			})
			remote, openErr := git.PlainOpen(dir)
			if openErr != nil {
				t.Fatal(openErr)
			}
			pushed, refErr := remote.Reference(ref, true)
			if got := approved != ""; got != tc.wantCheck {
				t.Fatalf("push check called = %t, want %t", got, tc.wantCheck)
			}
			if tc.wantErr != nil || tc.wantErrText != "" {
				if !errors.Is(refErr, plumbing.ErrReferenceNotFound) {
					t.Fatalf("remote branch: got = %v, %v, want = missing reference", pushed, refErr)
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("push error = %v, want %v", err, tc.wantErr)
				}
				if tc.wantErrText != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrText)) {
					t.Fatalf("push error = %v, want containing %q", err, tc.wantErrText)
				}
				return
			}
			if err != nil || refErr != nil {
				t.Fatalf("push error %v, ref error %v", err, refErr)
			}
			if got, want := l.PushedHead(), pushed.Hash().String(); got != want {
				t.Errorf("pushed head: got = %s, want = %s", got, want)
			}
			commit, err := remote.CommitObject(pushed.Hash())
			if err != nil || commit.TreeHash.String() != approved {
				t.Fatalf("unapproved tree pushed: %v, %v", commit, err)
			}
		})
	}
}
