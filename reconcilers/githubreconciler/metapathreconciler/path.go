/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/changemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/clonemanager"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/chainguard-dev/clog"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/go-github/v88/github"
)

// reconcilePath handles path resources by running the analyzer and agent.
func (r *PRReconciler[Req, Resp, CB]) reconcilePath(ctx context.Context, res *githubreconciler.Resource, gh *github.Client) error {
	log := clog.FromContext(ctx)

	// Create a change session for the PR
	session, err := r.changeManager.NewSession(ctx, gh, res)
	if err != nil {
		return fmt.Errorf("create change session: %w", err)
	}
	if session.ShouldSkip() {
		if session.HasSkipLabel() {
			clog.InfoContext(ctx, "PR has skip label, not updating to preserve manual changes", "pr", session.PRNumber())
		} else {
			clog.InfoContext(ctx, "PR is assigned to humans, not updating to avoid stomping their work", "pr", session.PRNumber(), "assignees", session.Assignees())
		}
		return nil
	}
	if r.missingCheckRecoveryAfter > 0 {
		if err := r.checkRefreshedComparison(ctx, res, session, gh); err != nil {
			if errors.Is(err, errStaleComparison) && !session.IsDraft() && (r.mode.ShouldFix() || r.mode.IsConfig()) {
				return r.recoverComparison(ctx, res, session, gh)
			}
			if errors.Is(err, errRecoveryHeld) {
				return nil
			}
			return err
		}
	}

	// Converge the static labels here rather than leaving it to Upsert, which
	// every early return below skips: a PR created by a run that died between
	// PullRequests.Create and its label call would otherwise stay unlabeled for
	// its whole life. No API call when the labels are already present.
	if err := session.AddLabels(ctx, r.staticLabels(res)); err != nil {
		return fmt.Errorf("apply static labels: %w", err)
	}

	state := session.State()
	if r.missingCheckRecoveryAfter > 0 && state.HasNoConflicts() && !state.HasPendingChecks() {
		if handled, err := r.recoverMissingChecks(ctx, res, session, gh); handled || err != nil {
			return err
		}
	}
	var usePRBranch bool
	switch {
	// If the PR is not mergeable, ignore everything about the existing PR
	// and start from scratch on the default branch.
	case state.NeedsRebase():
		clog.InfoContext(ctx, "PR needs rebase, starting fresh from default branch")

	// A final allowed commit can still pass CI. Observe its outcome before
	// stopping further iteration at the commit limit.
	case !state.HasFindings() && state.HasPendingChecks():
		log.With("pending_checks", session.PendingChecks()).Info("PR has pending checks, skipping")
		return nil

	case !state.HasFindings() && state.HasNoConflicts():
		log.Info("PR is green, leaving it for human review")
		if _, err := session.ApplyReadyForReview(ctx); err != nil {
			return fmt.Errorf("apply ready-for-review: %w", err)
		}
		// The PR is green: drop any give-up comment from a prior iteration, since
		// the PR recovered (e.g. a blocking dependency landed elsewhere) without
		// the agent needing to push a fix. Clear is a no-op when no comment
		// exists, so this is safe to run on every green pass.
		r.giveUp.Clear(ctx, session)
		return nil

	case state.HitMaxCommits():
		// Unresolved review feedback grants a fresh commit budget (a no-op
		// unless WithDynamicCommitBudget is enabled). If the limit is still
		// hit after the reset, the turn limit stands.
		if session.HasUnresolvedReviews() {
			session.ResetCommitBudget(ctx)
		}
		if session.State().HitMaxCommits() {
			clog.InfoContext(ctx, "PR hit turn limit")
			_, err := session.ApplyTurnLimit(ctx)
			return err
		}
		log.Info("PR hit turn limit but has unresolved reviews, iterating with fresh commit budget")
		usePRBranch = true

	case state.HasFindings():
		log.With("findings", len(session.Findings())).Info("PR has CI findings, iterating")
		usePRBranch = true

	// Mergeability not yet computed, with nothing else to act on (findings and
	// pending checks handled above). Requeue to re-check rather than resetting
	// the PR from the default branch, which would discard the agent's commits.
	// A reconciler that disables the requeue falls through to that reset.
	case state.IsUnknown() && r.unknownMergeabilityRequeueAfter > 0:
		log.With("after", r.unknownMergeabilityRequeueAfter).Info("PR mergeability still being computed by GitHub, requeuing")
		return workqueue.RequeueAfter(r.unknownMergeabilityRequeueAfter)

	case !state.HasPR():
		log.Info("No existing PR, creating from scratch")

	default:
		log.With("state", state).Warn("Unexpected state combination")
	}

	// Record the branch strategy and starting SHAs before any git work. When
	// usePRBranch is false the agent runs on top of the current default branch
	// and the result is force-pushed over the PR branch; on a long-lived PR this
	// is what lets the branch absorb the default branch's history while the PR's
	// base pointer stays frozen at creation. Capturing the decision and the PR
	// head SHA here makes that observable per reconcile instead of only via the
	// GitHub API after the fact.
	branchStrategy := "fresh-from-default-branch"
	if usePRBranch {
		branchStrategy = "iterate-on-pr-branch"
	}
	clog.InfoContext(ctx, "Reconciling PR: leasing clone and running agent",
		"pr", session.PRNumber(),
		"branch_strategy", branchStrategy,
		"pr_head_sha", session.HeadSHA(),
		"commit_count", session.CommitCount(),
		"needs_rebase", state.NeedsRebase(),
		"has_findings", state.HasFindings(),
	)

	// Acquire clone manager for this repo
	cloneMgr, err := r.cloneMeta.Get(res.Owner, res.Repo)
	if err != nil {
		return fmt.Errorf("get clone manager: %w", err)
	}

	// PR branch name, used by the base-revalidation probe and the lease below.
	branchName := r.identity + "/" + githubreconciler.PathToBranchSuffix(res.Path)

	// Before iterating on a PR with CI findings, re-check whether the update is
	// still warranted; otherwise a PR for an already-landed or superseded
	// version iterates on build failures forever. An already-landed update
	// closes the PR; a superseded one is refreshed in place with the newest
	// update from the default branch. See WithBaseRevalidation.
	if usePRBranch && r.baseRevalidation {
		closePR, refresh, err := r.needsRefresh(ctx, cloneMgr, session.CommitCount()+1, res, branchName)
		if err != nil {
			return err
		}
		switch {
		case closePR:
			log.Info("Update already landed on the base branch, closing PR")
			r.giveUp.Clear(ctx, session)
			return session.CloseAnyOutstanding(ctx, "Closing this PR: the target update has already landed on the base branch.")
		case refresh:
			log.Info("PR is superseded by a newer update, refreshing it from the default branch")
			usePRBranch = false
		}
	}

	// Lease based on current state:
	// - CI failures on a mergeable PR: lease PR branch for iteration
	// - Otherwise (no PR, needs rebase, or fresh run): lease default branch
	var lease *clonemanager.Lease
	if usePRBranch {
		log.With("branch", branchName).Info("Acquiring clone lease for pull request branch")
		opts := []clonemanager.LeaseOption{clonemanager.WithCommitDepth(session.CommitCount() + 1)}
		if r.missingCheckRecoveryAfter > 0 {
			// A refresh's first parent is main, so counting PR commits along
			// that chain no longer identifies the change's actual merge-base.
			comparison, _, compareErr := gh.Repositories.CompareCommits(ctx, res.Owner, res.Repo, res.Ref, session.HeadSHA(), nil)
			if compareErr != nil {
				return fmt.Errorf("compare PR with base: %w", compareErr)
			}
			base := comparison.GetMergeBaseCommit().GetSHA()
			if !plumbing.IsHash(base) {
				return fmt.Errorf("compare returned invalid merge-base %q", base)
			}
			opts = append(opts, clonemanager.WithBaseCommit(plumbing.NewHash(base)))
		}
		lease, err = cloneMgr.LeaseRef(ctx, res, branchName, opts...)
	} else {
		log.Info("Acquiring clone lease for default branch")
		lease, err = cloneMgr.Lease(ctx, res)
	}
	if err != nil {
		return fmt.Errorf("acquire lease: %w", err)
	}
	defer func() {
		if err := lease.Return(ctx); err != nil {
			log.With("error", err).Warn("Failed to return lease")
		}
	}()

	if usePRBranch && lease.SHA() != session.HeadSHA() {
		return clonemanager.ErrBranchMoved
	}

	// Get the worktree for analyzer and request building.
	wt, err := lease.Repo().Worktree()
	if err != nil {
		return fmt.Errorf("get worktree: %w", err)
	}

	if r.mode.IsConfig() {
		m, err := loadRepoConfig(wt, r.identity)
		if err != nil {
			return fmt.Errorf("load repo config: %w", err)
		}
		if !m.ShouldFix() {
			log.With("repo_mode", m).Info("Repo config disables fix, skipping")
			return nil
		}
	}

	// Build findings for the agent. On the first pass (no PR or needs rebase),
	// run the analyzer and feed diagnostics. On subsequent passes (CI failures),
	// only feed CI check findings. Mixing the two can cause conflicts (e.g.
	// analyzer suggestions vs protoc codegen expectations).
	var findings []callbacks.Finding
	var diagnostics []Diagnostic
	var allFixed bool
	if usePRBranch {
		// Subsequent pass: only feed CI check findings so the agent focuses
		// on making CI pass without fighting analyzer suggestions.
		findings = session.Findings()
	} else {
		// A path key outlives its file: a module or package removed from the
		// default branch keeps arriving through retries and resyncs. Nothing
		// remains to analyze, so complete the key and close any PR opened for it.
		// A reconciler whose paths name no file (WithSyntheticPaths) skips this:
		// its analyzer resolves the path and decides what a missing file means.
		if !r.syntheticPaths {
			exists, err := pathExists(wt, res.Path)
			if err != nil {
				return fmt.Errorf("stat path: %w", err)
			}
			if !exists {
				log.Info("Path no longer exists on the default branch, closing stale PR if any")
				r.giveUp.Clear(ctx, session)
				return session.CloseAnyOutstanding(ctx, "Closing this PR: the path no longer exists on the base branch.")
			}
		}

		// First pass: run the analyzer. The analyzer may modify files in
		// the worktree to fix some diagnostics, marking them as Fixed.
		// Those modifications persist through createFreshBranch (same-SHA
		// checkout) and are included in the eventual commit.
		diagnostics, err = r.analyzer.Analyze(ctx, wt, []string{res.Path})
		if err != nil {
			return fmt.Errorf("run analyzer: %w", err)
		}
		if len(diagnostics) == 0 {
			log.Info("No diagnostics, closing stale PR if any")
			r.giveUp.Clear(ctx, session)
			return session.CloseAnyOutstanding(ctx, "All diagnostics are resolved.")
		}

		// Split diagnostics: only unfixed ones become agent findings.
		var unfixed []Diagnostic
		for _, d := range diagnostics {
			if !d.Fixed {
				unfixed = append(unfixed, d)
			}
		}
		allFixed = len(unfixed) == 0
		if allFixed {
			log.With("fixed", len(diagnostics)).Info("All diagnostics fixed by analyzer")
		} else {
			// Analyzer text quotes the source under review, so it is bounded
			// and wrapped as untrusted data before it reaches the agent.
			findings = make([]callbacks.Finding, 0, len(unfixed))
			for _, d := range unfixed {
				findings = append(findings, d.AsSanitizedFinding(analyzerSource))
			}
		}
	}

	// Build the request for PRData. Even when the analyzer fixed everything,
	// we still build the request so that any stable fields (e.g. SkillsHash)
	// are captured in PRData for change detection.
	request, err := r.buildRequest(ctx, session, wt, findings)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if !allFixed {
		log.With("findings", len(findings)).Info("Running agent")
	}

	// Compute PR labels: static labels + dynamic labels from labelFn.
	labels := r.staticLabels(res)
	if r.labelFn != nil {
		labels = append(labels, r.labelFn(ctx, res, diagnostics, findings)...)
	}

	// giveUpExplanation captures the agent's aggregated no-change explanation for
	// the no-change path below, where ErrNoChanges short-circuits before Upsert
	// returns. agentRan guards against surfacing anything when the agent never ran
	// (e.g. allFixed).
	var giveUpExplanation string
	var agentRan bool
	var retryNoChanges bool

	// Upsert PR with changes (analyzer fixes, agent fixes, or both). prData is
	// passed by pointer and the body template renders only after the closure
	// below runs, so fields set post-execution (ReasoningSummary) are visible
	// to the template.
	prData := &PRData[Req]{
		Identity: r.identity,
		Path:     res.Path,
		Request:  request,
	}
	prURL, err := session.Upsert(ctx, prData, false, labels, func(ctx context.Context, branchName string) error {
		return lease.MakeAndPushChanges(ctx, branchName, func(ctx context.Context, wt *gogit.Worktree) (string, error) {
			// If the analyzer already fixed everything, commit its changes
			// directly without invoking the agent. The commit contributes no
			// reasoning entry, but the log persisted from prior iterations
			// must still render rather than drop from the regenerated body.
			// The commit contributes no headline either, so analyzer-only PRs
			// use their path-based title fallback instead of the analyzer's
			// commit message.
			if allFixed {
				msg := analyzerCommitMessage(r.analyzer, diagnostics)
				prData.ReasoningSummary = renderReasoningLog(session.ReasoningLog())
				prData.Headline = prHeadline(session.Headline(), "", usePRBranch)
				session.SetHeadline(prData.Headline)
				return msg, nil
			}

			cbs, err := r.buildCallbacks(ctx, session, lease)
			if err != nil {
				return "", fmt.Errorf("build callbacks: %w", err)
			}

			// A request that carries the checked-out worktree root has it set
			// here, where the worktree exists, so an agent-side post-execute step
			// can operate on the checkout. Requests that do not implement the
			// setter are unaffected.
			if s, ok := any(request).(worktreeRootSetter); ok {
				s.SetWorktreeRoot(wt.Filesystem.Root())
			}

			// A request that scopes work to the change receives the base commit
			// here, where the lease is known. A zero base (root commit, or no PR
			// commits to diff) is withheld so a consumer can treat an empty value
			// as "no scoping". Requests that do not implement the setter are
			// unaffected.
			if s, ok := any(request).(baseCommitSetter); ok {
				if base := lease.BaseCommit(); !base.IsZero() {
					s.SetBaseCommit(base.String())
				}
			}

			// Run the agent, optionally split into per-family passes with a
			// local-verification loop after each; every pass edits the same
			// checkout, so all edits land in this single commit. runAgentPasses
			// mutates neither the session nor prData, so a run that changes
			// nothing (below) leaves the reasoning log untouched.
			outcome, err := r.runAgentPasses(ctx, wt, cbs, request, findings, session.BeginThreadActionScope)
			if err != nil {
				return "", err
			}
			giveUpExplanation = outcome.giveUpExplanation
			agentRan = true
			retryNoChanges = outcome.retryNoChanges
			msg := outcome.commitMessage

			status, err := wt.Status()
			if err != nil {
				return "", fmt.Errorf("get worktree status: %w", err)
			}
			if status.IsClean() {
				return "", changemanager.ErrNoChanges
			}

			// A commit is certain: record each pass's reasoning and render the
			// accumulated log — prior iterations' entries plus these — for the
			// PR body, and persist the headline for the runs that stack fix-up
			// commits on this one.
			for _, e := range outcome.entries {
				session.AppendReasoning(e.headline, e.summary)
			}
			prData.ReasoningSummary = renderReasoningLog(session.ReasoningLog())
			prData.Headline = prHeadline(session.Headline(), commitHeadline(msg), usePRBranch)
			session.SetHeadline(prData.Headline)

			return msg, nil
		})
	})
	if err != nil {
		if errors.Is(err, changemanager.ErrNoChanges) {
			if retryNoChanges {
				return fmt.Errorf("unfinished fixer work has no publishable changes: %w", err)
			}
			log.Info("No changes after agent execution, nothing to commit")
			if agentRan {
				r.giveUp.Surface(ctx, session, giveUpExplanation)
			}
			return nil
		}
		return fmt.Errorf("upsert PR: %w", err)
	}

	// The agent pushed a fix: clear any stale give-up comment from a prior
	// iteration where it had nothing to do.
	r.giveUp.Clear(ctx, session)

	log.With("pr_url", prURL).Info("PR created/updated")
	return nil
}

// needsRefresh re-validates an iterating PR against the current state of the
// repository before iterating:
//   - If the base no longer wants the change, the update already landed, so
//     it reports closePR.
//   - If the base wants it but the PR branch does not, the PR is on target
//     and keeps iterating.
//   - If both still want it, but the rebuild would commit exactly the changes
//     of the PR's oldest commit, and the PR's tip still has those changes,
//     the analyzer's output is not a fixed point. A refresh would push that
//     commit again and drop any fix-up commits on top of it, so the PR keeps
//     iterating.
//   - Otherwise, if both still want it, it reports refresh, so the existing
//     PR is rebuilt with the newest update from the default branch. Either a
//     newer version exists, or a later commit on the PR reverted or changed
//     the analyzer's update and the rebuild restores it.
//
// depth is the commit depth to lease each ref at. The base-branch run has
// the IsBaseRevalidation mark.
func (r *PRReconciler[Req, Resp, CB]) needsRefresh(ctx context.Context, cloneMgr *clonemanager.Manager, depth int, res *githubreconciler.Resource, branchName string) (closePR bool, refresh bool, err error) {
	base, err := r.revalidate(MarkBaseRevalidation(ctx), cloneMgr, res, res.Ref, depth, recordEdits)
	if err != nil {
		return false, false, fmt.Errorf("revalidate base branch: %w", err)
	}
	if !base.wantsChange {
		return true, false, nil
	}

	// Without the base run's edits, rebuildMatches is false whatever the PR's
	// oldest commit contains, so the PR-branch run does not read it.
	prRecording := recordNothing
	if base.edits != nil {
		prRecording = recordFirstCommit
	}
	pr, err := r.revalidate(ctx, cloneMgr, res, branchName, depth, prRecording)
	if err != nil {
		return false, false, fmt.Errorf("revalidate PR branch: %w", err)
	}
	if !pr.wantsChange {
		return false, false, nil
	}
	if base.rebuildMatches(pr) {
		clog.InfoContext(ctx, "Analyzer wants a change on both branches, but a rebuild from the base would commit the PR's oldest commit again, and the PR's tip still has its changes; not refreshing", "pr_branch", branchName)
		return false, false, nil
	}
	return false, true, nil
}

// revalidation is the outcome of one analyzer run that base revalidation makes.
type revalidation struct {
	// wantsChange reports whether the analyzer still wants a change on the
	// leased ref (see revalidate).
	wantsChange bool

	// edits lists the files that the analyzer's own edits change. It is set
	// only by a recordEdits run, and only when the analyzer fixed every
	// diagnostic: a rebuild from the base then commits exactly these edits.
	// Otherwise the rebuild runs the agent, whose changes cannot be known in
	// advance, and edits is nil.
	edits changeset

	// firstCommit lists the files that the PR's oldest commit changes
	// relative to the lease's base commit. A rebuild replaces that commit, and
	// later commits are the agent's fix-ups on top of it, so only this commit
	// is compared with the rebuild. It is set only by a recordFirstCommit run,
	// and is nil when those changes could not be read.
	firstCommit changeset

	// tip lists the content at the PR's tip of each path in firstCommit. A
	// later commit can revert or change the oldest commit's changes, and then
	// tip differs from firstCommit. It is set and nil together with
	// firstCommit.
	tip changeset
}

// recording selects what revalidate records about the leased ref, in
// addition to whether the analyzer wants a change.
type recording int

const (
	// recordNothing records only whether the analyzer wants a change.
	recordNothing recording = iota
	// recordEdits records the analyzer's edits in revalidation.edits.
	recordEdits
	// recordFirstCommit records the changes of the PR's oldest commit and the
	// tip's content at the same paths, in revalidation.firstCommit and
	// revalidation.tip.
	recordFirstCommit
)

// rebuildMatches reports whether a rebuild from the base branch, which
// commits the base run's edits, would reproduce the changes of the PR's
// oldest commit, and whether the PR's tip still has those changes. If a later
// commit reverted or changed them, the analyzer reapplies its update only
// through a rebuild, so this reports false.
func (base revalidation) rebuildMatches(pr revalidation) bool {
	return base.edits != nil && pr.firstCommit != nil && pr.tip != nil &&
		maps.Equal(base.edits, pr.firstCommit) && maps.Equal(base.edits, pr.tip)
}

// changeset maps the path of each file that a change touches to the file's
// content after the change.
type changeset map[string]fileContent

// fileContent identifies a file's content as git records it in a tree. The
// zero value represents a deleted file.
type fileContent struct {
	hash plumbing.Hash
	mode filemode.FileMode
}

// worktreeEdits returns the changes that committing every modification in
// status would make. It hashes each file in the same way as go-git's
// worktree staging, so the result matches the commit that
// MakeAndPushChanges creates from an analyzer-only run. Files are read
// through root so a symlinked path component cannot redirect a read outside
// the worktree.
func worktreeEdits(root *os.Root, status gogit.Status) (changeset, error) {
	edits := make(changeset, len(status))
	for path, st := range status {
		if st.Staging == gogit.Unmodified && st.Worktree == gogit.Unmodified {
			continue
		}
		name := filepath.FromSlash(path)
		fi, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			edits[path] = fileContent{}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("stat %q: %w", path, err)
		}

		var hash plumbing.Hash
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := root.Readlink(name)
			if err != nil {
				return nil, fmt.Errorf("read link %q: %w", path, err)
			}
			hash = plumbing.ComputeHash(plumbing.BlobObject, []byte(target))
		case fi.Mode().IsRegular():
			hash, err = blobHash(root, name, fi.Size())
			if err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%q is neither a regular file nor a symlink", path)
		}

		mode, err := filemode.NewFromOSFileMode(fi.Mode())
		if err != nil {
			return nil, fmt.Errorf("file mode of %q: %w", path, err)
		}
		edits[path] = fileContent{hash: hash, mode: mode}
	}
	return edits, nil
}

// blobHash returns the git blob hash of the regular file at name, streaming
// its content through the hasher. The blob header records size, so a file
// whose length differs from size while it is read returns an error.
func blobHash(root *os.Root, name string, size int64) (plumbing.Hash, error) {
	f, err := root.Open(name)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("open %q: %w", name, err)
	}
	defer f.Close()

	h := plumbing.NewHasher(plumbing.BlobObject, size)
	n, err := io.Copy(h, f)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("read %q: %w", name, err)
	}
	if n != size {
		return plumbing.ZeroHash, fmt.Errorf("%q changed while it was read: read %d bytes, expected %d", name, n, size)
	}
	return h.Sum(), nil
}

// prChanges returns the changes that the oldest commit above base on head's
// first-parent chain makes relative to base, and head's content at each path
// that those changes touch.
func prChanges(repo *gogit.Repository, base, head plumbing.Hash) (first, tip changeset, err error) {
	if base.IsZero() {
		return nil, nil, errors.New("lease has no base commit")
	}
	if head == base {
		return nil, nil, errors.New("lease has no commits above its base commit")
	}
	headCommit, err := repo.CommitObject(head)
	if err != nil {
		return nil, nil, fmt.Errorf("read commit %s: %w", head, err)
	}
	firstCommit := headCommit
	for firstCommit.NumParents() > 0 && firstCommit.ParentHashes[0] != base {
		firstCommit, err = firstCommit.Parent(0)
		if err != nil {
			return nil, nil, fmt.Errorf("walk first parents of %s: %w", head, err)
		}
	}
	if firstCommit.NumParents() == 0 {
		return nil, nil, fmt.Errorf("base commit %s is not on the first-parent chain of %s", base, head)
	}

	baseTree, err := commitTree(repo, base)
	if err != nil {
		return nil, nil, err
	}
	firstTree, err := firstCommit.Tree()
	if err != nil {
		return nil, nil, fmt.Errorf("read tree of %s: %w", firstCommit.Hash, err)
	}
	changes, err := object.DiffTree(baseTree, firstTree)
	if err != nil {
		return nil, nil, fmt.Errorf("diff %s..%s: %w", base, firstCommit.Hash, err)
	}

	first = make(changeset, len(changes))
	for _, ch := range changes {
		if ch.To.Name == "" {
			first[ch.From.Name] = fileContent{}
			continue
		}
		first[ch.To.Name] = fileContent{hash: ch.To.TreeEntry.Hash, mode: ch.To.TreeEntry.Mode}
	}

	headTree := firstTree
	if firstCommit.Hash != head {
		headTree, err = headCommit.Tree()
		if err != nil {
			return nil, nil, fmt.Errorf("read tree of %s: %w", head, err)
		}
	}
	tip = make(changeset, len(first))
	for path := range first {
		entry, err := headTree.FindEntry(path)
		if errors.Is(err, object.ErrEntryNotFound) || errors.Is(err, object.ErrDirectoryNotFound) {
			tip[path] = fileContent{}
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("find %q in %s: %w", path, head, err)
		}
		tip[path] = fileContent{hash: entry.Hash, mode: entry.Mode}
	}
	return first, tip, nil
}

// commitTree returns the tree of the commit at hash.
func commitTree(repo *gogit.Repository, hash plumbing.Hash) (*object.Tree, error) {
	commit, err := repo.CommitObject(hash)
	if err != nil {
		return nil, fmt.Errorf("read commit %s: %w", hash, err)
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, fmt.Errorf("read tree of %s: %w", hash, err)
	}
	return tree, nil
}

// baseRevalidationKey marks the context of base revalidation's analyzer run.
type baseRevalidationKey struct{}

// MarkBaseRevalidation marks ctx as the analyzer run that base revalidation
// makes on the base branch. Base revalidation sets it (see
// WithBaseRevalidation); analyzer tests can set it to run an analyzer as base
// revalidation.
func MarkBaseRevalidation(ctx context.Context) context.Context {
	return context.WithValue(ctx, baseRevalidationKey{}, true)
}

// IsBaseRevalidation reports whether ctx belongs to the analyzer run that
// base revalidation makes on the base branch (see WithBaseRevalidation). On
// that run, an answer that wants no change closes the PR as already landed.
// An analyzer for which no change on the base branch does not mean the update
// landed can return an error wrapping ErrChangeWanted there to keep the PR.
func IsBaseRevalidation(ctx context.Context) bool {
	marked, _ := ctx.Value(baseRevalidationKey{}).(bool)
	return marked
}

// revalidate leases ref, runs the analyzer against its worktree, and reports
// whether the analyzer still wants a change, returning the lease before it
// returns. "Wants a change" means an unfixed diagnostic or a modified worktree:
// monitored packages mutate the worktree and return a Fixed diagnostic, while
// the checker agent returns unfixed diagnostics without mutating it. An
// informational Fixed diagnostic that changes nothing (e.g. image-main-package)
// correctly counts as no change wanted. An error wrapping ErrChangeWanted also
// counts as a wanted change: the analyzer found the update before it failed.
//
// record selects what else the run records: the analyzer's edits, or the
// changes of the PR's oldest commit together with the tip's content at the
// same paths (see revalidation). A failure to read them leaves them nil,
// which makes needsRefresh refresh.
func (r *PRReconciler[Req, Resp, CB]) revalidate(ctx context.Context, cloneMgr *clonemanager.Manager, res *githubreconciler.Resource, ref string, depth int, record recording) (revalidation, error) {
	lease, err := cloneMgr.LeaseRef(ctx, res, ref, clonemanager.WithCommitDepth(depth))
	if err != nil {
		return revalidation{}, fmt.Errorf("acquire lease for %s: %w", ref, err)
	}
	defer func() {
		if err := lease.Return(ctx); err != nil {
			clog.WarnContext(ctx, "Failed to return revalidation lease", "error", err)
		}
	}()

	var rv revalidation
	if record == recordFirstCommit {
		rv.firstCommit, rv.tip, err = prChanges(lease.Repo(), lease.BaseCommit(), plumbing.NewHash(lease.SHA()))
		if err != nil {
			clog.WarnContext(ctx, "Could not read the changes of the PR's oldest commit", "ref", ref, "error", err)
		}
	}

	wt, err := lease.Repo().Worktree()
	if err != nil {
		return revalidation{}, fmt.Errorf("get worktree: %w", err)
	}
	diags, err := r.analyzer.Analyze(ctx, wt, []string{res.Path})
	if errors.Is(err, ErrChangeWanted) {
		clog.InfoContext(ctx, "Analyzer wants a change it could not apply on this ref", "ref", ref, "error", err)
		rv.wantsChange = true
		return rv, nil
	}
	if err != nil {
		return revalidation{}, fmt.Errorf("run analyzer: %w", err)
	}
	for _, d := range diags {
		if !d.Fixed {
			rv.wantsChange = true
			return rv, nil
		}
	}
	status, err := wt.Status()
	if err != nil {
		return revalidation{}, fmt.Errorf("get worktree status: %w", err)
	}
	rv.wantsChange = !status.IsClean()
	if !rv.wantsChange || record != recordEdits {
		return rv, nil
	}

	rv.edits, err = worktreeEdits(lease.Root(), status)
	if err != nil {
		clog.WarnContext(ctx, "Could not read the analyzer's edits", "ref", ref, "error", err)
	}
	return rv, nil
}

// pathExists reports whether rel exists in the worktree. A missing path is a
// result, not an error, so the caller can complete a key whose file is gone.
func pathExists(wt *gogit.Worktree, rel string) (bool, error) {
	_, err := wt.Filesystem.Stat(rel)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}
	return false, err
}
