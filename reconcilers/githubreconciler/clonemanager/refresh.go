/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package clonemanager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/chainguard-dev/terraform-infra-common/pkg/gitexec"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// RefreshCommitMessage identifies a maintenance commit so a missing CI publisher
// cannot cause an endless stream of otherwise identical signed refreshes.
const RefreshCommitMessage = "chore: refresh branch to restore required CI"

func (m *Manager) fetchCommit(ctx context.Context, cl *clone, remote string, sha plumbing.Hash) error {
	if _, err := cl.repo.CommitObject(sha); err == nil {
		return nil
	}
	ref := plumbing.ReferenceName("refs/clonemanager-refresh")
	defer cl.repo.Storer.RemoveReference(ref) //nolint:errcheck // Scratch ref only.
	grew, err := m.backend.fetch(ctx, cl, remote, "+"+sha.String()+":"+ref.String(), ref, 1)
	if err == nil && grew {
		cl.fetches++
	}
	return err
}

// RefreshBranch merges the leased PR head onto base, preserving every original
// commit as an ancestor. base is the first parent so source mirrors can find a
// recent base point. mergeBase must come from a trusted comparison of these exact
// heads. Conflicts abort; no agent, hooks or content filters run. Git >= 2.40 is
// required for merge-tree's explicit base. beforePush must recheck ownership and
// takeover controls; the push additionally pins the remote's original head.
func (l *Lease) RefreshBranch(ctx context.Context, branch string, base, mergeBase plumbing.Hash, beforePush func(context.Context) error) error {
	if l.manager.signer == nil || beforePush == nil || base.IsZero() || mergeBase.IsZero() {
		return errors.New("refresh requires a signer, base, merge-base and pre-push check")
	}
	ref := plumbing.NewBranchReferenceName(branch)
	if ref != resolveRefName(l.leasedRef) {
		return errors.New("refresh must target the leased branch")
	}
	for _, sha := range []plumbing.Hash{base, mergeBase} {
		if err := l.manager.fetchCommit(ctx, l.clone, l.remoteURL, sha); err != nil {
			return fmt.Errorf("fetch refresh commit: %w", err)
		}
	}

	// This uses only committed trees. Gate artifacts or untracked worktree files
	// cannot enter the signed merge, and original authors/signatures stay intact.
	b := cliBackend{}
	env, err := b.env("")
	if err != nil {
		return err
	}
	if err := resetGitConfig(l.clone.root); err != nil {
		return err
	}
	// Prior agent leases can leave local attributes or replace refs behind.
	// Neither may change the committed inputs or silently resolve a conflict.
	if err := l.clone.root.Remove(".git/info/attributes"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear local merge attributes: %w", err)
	}
	env = append(env, "GIT_ATTR_NOSYSTEM=1")
	cmd := gitexec.CommandContext(ctx, "--no-replace-objects", "-c", "core.attributesFile=/dev/null", "merge-tree", "--write-tree", "--merge-base="+mergeBase.String(), base.String(), l.sha)
	cmd.Dir, cmd.Env = l.clone.path, env
	out, err := gitexec.Output(ctx, "merge-tree", cmd)
	if err != nil {
		return fmt.Errorf("merge refresh trees: %w", err)
	}
	tree := strings.TrimSpace(string(out))
	if !plumbing.IsHash(tree) {
		return errors.New("merge-tree returned no valid tree")
	}
	if _, err := l.createFreshBranch(branch); err != nil {
		return err
	}
	if err := b.runInClone(ctx, l.clone, "", "--no-replace-objects", "read-tree", tree); err != nil {
		return fmt.Errorf("read refresh tree: %w", err)
	}
	wt, err := l.clone.repo.Worktree()
	if err != nil {
		return err
	}
	head, err := wt.Commit(RefreshCommitMessage, &git.CommitOptions{
		Author:  &object.Signature{Name: l.manager.identity, Email: l.manager.authorEmail(), When: time.Now()},
		Parents: []plumbing.Hash{base, plumbing.NewHash(l.sha)}, Signer: l.manager.signer, AllowEmptyCommits: true,
	})
	if err != nil {
		return fmt.Errorf("sign refresh commit: %w", err)
	}
	requireRemote, err := l.refuseIfOverwritesOthers(ctx, ref)
	if err != nil {
		return err
	}
	if err := beforePush(ctx); err != nil {
		return err
	}
	if err := l.manager.forcePushBranch(ctx, l.clone.repo, head.String(), ref, l.remoteURL, requireRemote); err != nil {
		return err
	}
	l.checkedHead = head.String()
	return nil
}
