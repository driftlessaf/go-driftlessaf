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

func (r *PRReconciler[Req, Resp, CB]) checkRefreshedComparison(ctx context.Context, res *githubreconciler.Resource, session *changemanager.Session[PRData[Req]], gh *github.Client) error {
	if !session.State().HasPR() || (!session.State().HasFindings() && !session.State().HitMaxCommits()) {
		return nil
	}
	commit, _, err := gh.Repositories.GetCommit(ctx, res.Owner, res.Repo, session.HeadSHA(), nil)
	if err != nil {
		return fmt.Errorf("read refreshed PR head: %w", err)
	}
	if strings.TrimSpace(commit.GetCommit().GetMessage()) != clonemanager.RefreshCommitMessage || len(commit.Parents) != 2 {
		return nil
	}
	pr, _, err := gh.PullRequests.Get(ctx, res.Owner, res.Repo, session.PRNumber())
	if err != nil {
		return err
	}
	if err := r.validateManagedPR(res, session, pr); err != nil {
		return err
	}
	// Another reconcile or a human may have refreshed the comparison after the
	// session was read. Never use its old count to apply a turn limit or repair.
	if pr.Commits == nil || pr.GetCommits() != session.CommitCount() {
		return workqueue.RequeueAfter(time.Minute)
	}
	return r.checkComparisonBase(ctx, res, session, gh, pr, commit.Parents[0].GetSHA())
}

func (r *PRReconciler[Req, Resp, CB]) checkComparisonBase(ctx context.Context, res *githubreconciler.Resource, session *changemanager.Session[PRData[Req]], gh *github.Client, pr *github.PullRequest, baseSHA string) error {
	if !plumbing.IsHash(baseSHA) || !plumbing.IsHash(pr.GetBase().GetSHA()) {
		return errors.New("PR comparison base has no valid SHA")
	}
	if pr.GetBase().GetSHA() == baseSHA {
		return nil
	}
	comparison, _, err := gh.Repositories.CompareCommits(ctx, res.Owner, res.Repo, pr.GetBase().GetSHA(), baseSHA, nil)
	if err != nil {
		return fmt.Errorf("compare PR base snapshot: %w", err)
	}
	if !plumbing.IsHash(comparison.GetMergeBaseCommit().GetSHA()) {
		return errors.New("PR base comparison has no valid merge-base")
	}
	if comparison.GetMergeBaseCommit().GetSHA() == baseSHA {
		return nil
	}
	// Importing main while GitHub retains an older comparison snapshot can make
	// its intervening history consume the PR's file and repair limits. Updating
	// the PR target to refresh that snapshot cannot preserve concurrent retargets.
	clog.WarnContext(ctx, "CI recovery held: PR comparison does not contain the refresh base", "pr", session.PRNumber(), "head_sha", session.HeadSHA(), "pr_base_sha", pr.GetBase().GetSHA(), "refresh_base_sha", baseSHA)
	return workqueue.RequeueAfter(time.Hour)
}
