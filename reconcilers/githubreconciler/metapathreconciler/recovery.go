/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/changemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/clonemanager"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/chainguard-dev/clog"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/google/go-github/v88/github"
)

var errRecoveryHeld = errors.New("PR is held for CI recovery")

func (r *PRReconciler[Req, Resp, CB]) recoverMissingChecks(ctx context.Context, res *githubreconciler.Resource, session *changemanager.Session[PRData[Req]], gh *github.Client) (bool, error) {
	// Review bodies are head-bound. Let the fixer consume them before a
	// maintenance commit could make them disappear from the next session.
	if session.HasUnresolvedReviews() {
		return false, nil
	}
	if session.IsDraft() {
		// Keep manual drafts from advertising readiness, even when CI is green.
		return !session.State().HasFindings(), nil
	}
	missing, held, err := missingRequiredChecks(ctx, gh, res.Owner, res.Repo, res.Ref, session.HeadSHA())
	if err != nil || len(missing) == 0 {
		return false, err
	}
	log := clog.FromContext(ctx).With("pr", session.PRNumber(), "missing_checks", missing)
	log.Info("Required CI has not registered on this head")
	if held {
		return !session.State().HasFindings(), nil
	}
	commit, _, err := gh.Repositories.GetCommit(ctx, res.Owner, res.Repo, session.HeadSHA(), nil)
	if err != nil {
		return true, fmt.Errorf("read head commit: %w", err)
	}
	when := commit.GetCommit().GetCommitter().GetDate().Time
	if when.IsZero() {
		return true, errors.New("head commit has no committer timestamp")
	}
	if wait := time.Until(when.Add(r.missingCheckRecoveryAfter)); wait > 0 {
		if session.State().HasFindings() {
			return false, nil
		}
		return true, workqueue.RequeueAfter(wait)
	}
	if strings.TrimSpace(commit.GetCommit().GetMessage()) == clonemanager.RefreshCommitMessage {
		log.Warn("Required CI is still missing after a head refresh; leaving the head intact")
		return !session.State().HasFindings(), nil
	}
	if session.State().HitMaxCommits() {
		_, err := session.ApplyTurnLimit(ctx)
		return true, err
	}
	prRes := *res
	prRes.Number = session.PRNumber()
	owned, err := r.viewerOwnsPR(ctx, gh, &prRes)
	if err != nil || !owned {
		return true, err
	}
	err = r.refreshMissingChecks(ctx, res, session, gh)
	if errors.Is(err, errRecoveryHeld) {
		return true, nil
	}
	return true, err
}

func (r *PRReconciler[Req, Resp, CB]) checkRecoveryPR(ctx context.Context, res *githubreconciler.Resource, session *changemanager.Session[PRData[Req]], gh *github.Client) error {
	pr, _, err := gh.PullRequests.Get(ctx, res.Owner, res.Repo, session.PRNumber())
	if err != nil {
		return err
	}
	if pr.GetDraft() {
		return errRecoveryHeld
	}
	return r.validateManagedPR(res, session, pr)
}

// validateManagedPR includes drafts because their counts can drive budget decisions.
// Publication callers enforce draft holds through checkRecoveryPR.
func (r *PRReconciler[Req, Resp, CB]) validateManagedPR(res *githubreconciler.Resource, session *changemanager.Session[PRData[Req]], pr *github.PullRequest) error {
	branch := r.identity + "/" + githubreconciler.PathToBranchSuffix(res.Path)
	if pr.GetState() != "open" || tookOver(pr, r.identity) || pr.GetHead().GetRef() != branch || pr.GetBase().GetRef() != res.Ref || !strings.EqualFold(pr.GetHead().GetRepo().GetFullName(), res.Owner+"/"+res.Repo) {
		return errRecoveryHeld
	}
	if pr.GetHead().GetSHA() != session.HeadSHA() {
		return clonemanager.ErrBranchMoved
	}
	return nil
}

func (r *PRReconciler[Req, Resp, CB]) refreshMissingChecks(ctx context.Context, res *githubreconciler.Resource, session *changemanager.Session[PRData[Req]], gh *github.Client) error {
	if err := r.checkRecoveryPR(ctx, res, session, gh); err != nil {
		return err
	}
	branch := r.identity + "/" + githubreconciler.PathToBranchSuffix(res.Path)
	base, _, err := gh.Repositories.GetBranch(ctx, res.Owner, res.Repo, res.Ref, 0)
	if err != nil {
		return err
	}
	baseSHA := base.GetCommit().GetSHA()
	if !plumbing.IsHash(baseSHA) {
		return errors.New("base branch has no valid SHA")
	}
	comparison, _, err := gh.Repositories.CompareCommits(ctx, res.Owner, res.Repo, baseSHA, session.HeadSHA(), nil)
	if err != nil {
		return fmt.Errorf("compare recovery heads: %w", err)
	}
	mergeBase := comparison.GetMergeBaseCommit().GetSHA()
	if !plumbing.IsHash(mergeBase) {
		return errors.New("comparison has no valid merge-base")
	}
	mgr, err := r.cloneMeta.Get(res.Owner, res.Repo)
	if err != nil {
		return err
	}
	lease, err := mgr.LeaseRef(ctx, res, branch, clonemanager.WithBaseCommit(plumbing.NewHash(mergeBase)))
	if err != nil {
		return err
	}
	defer func() {
		if err := lease.Return(context.WithoutCancel(ctx)); err != nil {
			clog.WarnContext(ctx, "return recovery lease", "error", err)
		}
	}()
	if lease.SHA() != session.HeadSHA() {
		return clonemanager.ErrBranchMoved
	}
	if r.mode.IsConfig() {
		wt, err := lease.Repo().Worktree()
		if err != nil {
			return err
		}
		mode, err := loadRepoConfig(wt, r.identity)
		if err != nil || !mode.ShouldFix() {
			return err
		}
	}
	err = lease.RefreshBranch(ctx, branch, plumbing.NewHash(baseSHA), plumbing.NewHash(mergeBase), func(ctx context.Context) error {
		return r.checkRecoveryReady(ctx, res, session, gh)
	})
	if err == nil {
		clog.InfoContext(ctx, "Refreshed managed head to restore CI", "pr", session.PRNumber(), "head_sha", lease.PushedHead())
	}
	return err
}

func (r *PRReconciler[Req, Resp, CB]) checkRecoveryReady(ctx context.Context, res *githubreconciler.Resource, session *changemanager.Session[PRData[Req]], gh *github.Client) error {
	missing, held, err := missingRequiredChecks(ctx, gh, res.Owner, res.Repo, res.Ref, session.HeadSHA())
	if err != nil {
		return err
	}
	if len(missing) == 0 || held {
		return workqueue.RequeueAfter(time.Minute)
	}
	fresh, err := r.changeManager.NewSession(ctx, gh, res)
	if err != nil {
		return err
	}
	if fresh.HeadSHA() != session.HeadSHA() {
		return clonemanager.ErrBranchMoved
	}
	if fresh.State().HasPendingChecks() {
		return workqueue.RequeueAfter(time.Minute)
	}
	if fresh.HasUnresolvedReviews() || fresh.ShouldSkip() || fresh.IsDraft() {
		return errRecoveryHeld
	}
	return r.checkRecoveryPR(ctx, res, session, gh)
}
