/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/clonemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/graphqlclient"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/runbudget"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-github/v88/github"
	"github.com/shurcooL/githubv4"
	"go.opentelemetry.io/otel/trace"
)

// State is a bit-field representing the composite state of a PR.
// Multiple flags can be set simultaneously (e.g., a PR can need a rebase
// and have findings and have pending checks all at once).
type State int

const (
	// StateNoPR indicates no existing PR.
	StateNoPR State = 1 << iota
	// StateNeedsRebase indicates the PR has merge conflicts.
	StateNeedsRebase
	// StateUnknown indicates GitHub is still computing mergeability.
	StateUnknown
	// StateHasFindings indicates the PR has CI failures to address.
	// Only set when WithFindingsIteration is enabled.
	StateHasFindings
	// StatePending indicates CI checks are still running.
	StatePending
	// StateMaxCommits indicates the PR has reached the maximum number of commits.
	StateMaxCommits
)

// HasPR returns true if a PR exists.
func (s State) HasPR() bool { return s&StateNoPR == 0 }

// NeedsRebase returns true if the PR has merge conflicts.
func (s State) NeedsRebase() bool { return s&StateNeedsRebase != 0 }

// IsUnknown returns true if GitHub is still computing mergeability.
func (s State) IsUnknown() bool { return s&StateUnknown != 0 }

// HasFindings returns true if the PR has CI failures to address.
func (s State) HasFindings() bool { return s&StateHasFindings != 0 }

// HasPendingChecks returns true if CI checks are still running.
func (s State) HasPendingChecks() bool { return s&StatePending != 0 }

// HitMaxCommits returns true if the PR has reached the maximum commit limit.
func (s State) HitMaxCommits() bool { return s&StateMaxCommits != 0 }

// HasNoConflicts returns true if the PR exists, has no merge conflicts,
// and mergeability is known.
func (s State) HasNoConflicts() bool {
	return s.HasPR() && !s.NeedsRebase() && !s.IsUnknown()
}

// Session represents work on a specific PR for a specific resource.
type Session[T any] struct {
	manager    *CM[T]
	client     *github.Client
	gqlClient  *graphqlclient.GraphQLClient
	resource   *githubreconciler.Resource
	owner      string
	repo       string
	branchName string
	ref        string // Base branch for the PR

	// Existing PR state (populated by NewSession if a PR exists)
	prNumber    int      // 0 if no existing PR
	prURL       string   // HTML URL of existing PR
	prBody      string   // Body text of existing PR
	prHeadSHA   string   // Head commit SHA of existing PR
	prMergeable *bool    // nil if GitHub is still computing
	prDraft     bool     // whether the existing PR is a draft
	prLabels    []string // Label names on existing PR
	prAssignees []string // Login names of PR assignees

	commitCount   int                 // Total number of commits on the PR
	budgetCommits int                 // Commits counted toward the turn limit
	findings      []callbacks.Finding // CI failures detected on the existing PR
	pendingChecks []string            // Names of checks that are not yet complete
	meta          metadata            // Changemanager state embedded in the PR body

	// reviewThreadsAwaitingReply holds the node ids of unresolved review threads
	// whose most recent relevant comment is not this bot's own reply, so the bot
	// still owes a response. HasUnresolvedReviews consults it so a thread the bot
	// has already answered does not renew the commit budget.
	reviewThreadsAwaitingReply map[string]struct{}
	reviewerOwnedThreads       map[string]struct{}

	// conversationByID holds the pull request's conversation comments by finding
	// identifier, so a queued reply can link and quote the comment it answers.
	// Set only for a manager built with WithConversationComments.
	conversationByID map[string]gqlConversationComment

	// reviewBodyByID binds body replies to the exact review text read by this session.
	reviewBodyByID map[string]gqlReviewBodyNode

	// reviewBodies serves the full text of review bodies longer than the
	// rendered preview through the finding logs callback.
	reviewBodies *reviewBodyReader

	// draftNote, when non-empty, makes the in-flight Upsert publish as a draft
	// and appends the note to the pull request body; see PublishAsDraft.
	draftNote string

	// threads queues the review-thread actions the agent requests during the
	// run; Upsert applies them once the run's outcome is known (see
	// flushThreadActions), so a thread is never marked fixed ahead of, or
	// without, the change that fixes it. NewSession sets it; FindingCallbacks
	// creates it for a session built without one.
	threads *threadActions
}

// skipLabel returns the skip label for this session's identity.
func (s *Session[T]) skipLabel() string {
	return skipLabelFor(s.manager.identity)
}

// skipLabelFor returns the label that tells the bot with this identity to leave
// a pull request alone.
func skipLabelFor(identity string) string {
	return "skip:" + identity
}

// takenOver reports whether a person has taken over a pull request with these
// labels and assignees: it has skipLabel, or it is assigned to someone not in
// excludeAssignees.
func takenOver(labels, assignees []string, skipLabel string, excludeAssignees []string) bool {
	if slices.Contains(labels, skipLabel) {
		return true
	}
	excluded := make(map[string]struct{}, len(excludeAssignees))
	for _, a := range excludeAssignees {
		excluded[a] = struct{}{}
	}
	for _, a := range assignees {
		if _, ok := excluded[a]; !ok {
			return true
		}
	}
	return false
}

// ShouldSkip checks if the existing PR should be skipped.
// Returns true if the PR has a skip label or is assigned to someone not in
// excludeAssignees. Assignees listed in excludeAssignees (e.g. the issue
// creator, assigned by the bot) are excluded from the check; only assignees
// outside this list indicate that a human has taken over the PR.
// Returns false if no existing PR exists.
func (s *Session[T]) ShouldSkip(excludeAssignees ...string) bool {
	if s.prNumber == 0 {
		return false
	}
	return takenOver(s.prLabels, s.prAssignees, s.skipLabel(), excludeAssignees)
}

// HasSkipLabel returns true if the PR has the skip label applied.
// Unlike ShouldSkip, this does not consider assignees.
func (s *Session[T]) HasSkipLabel() bool {
	return s.prNumber != 0 && slices.Contains(s.prLabels, s.skipLabel())
}

// IssueHasSkipLabel returns true if issue carries this identity's skip label.
// It is the issue-scoped counterpart to ShouldSkip's PR check: a reconciler can
// leave an issue (and any PR) alone via the same skip:<identity> label, read
// from the already-fetched issue.
func (s *Session[T]) IssueHasSkipLabel(issue *github.Issue) bool {
	skip := s.skipLabel()
	for _, l := range issue.Labels {
		if l.GetName() == skip {
			return true
		}
	}
	return false
}

// IssueTakenOver reports whether a freshly fetched issue or PR carries this
// identity's skip label or is assigned to someone not in excludeAssignees. It
// is the freshly-read counterpart to ShouldSkip.
func (s *Session[T]) IssueTakenOver(issue *github.Issue, excludeAssignees ...string) bool {
	labels := make([]string, 0, len(issue.Labels))
	for _, l := range issue.Labels {
		labels = append(labels, l.GetName())
	}
	assignees := make([]string, 0, len(issue.Assignees))
	for _, a := range issue.Assignees {
		assignees = append(assignees, a.GetLogin())
	}
	return takenOver(labels, assignees, s.skipLabel(), excludeAssignees)
}

// HasLabel returns true if the PR has the specified label.
func (s *Session[T]) HasLabel(labelName string) bool {
	return s.prNumber != 0 && slices.Contains(s.prLabels, NormalizeLabel(labelName))
}

// State returns the composite state of the PR as a bit-field.
// Multiple flags can be set simultaneously.
func (s *Session[T]) State() State {
	if s.prNumber == 0 {
		return StateNoPR
	}
	var state State
	switch {
	case s.prMergeable == nil:
		state |= StateUnknown
	case !*s.prMergeable:
		state |= StateNeedsRebase
	}
	if s.manager.maxCommits > 0 && s.commitBudgetUsed() >= s.manager.maxCommits {
		state |= StateMaxCommits
	}
	if s.manager.handlesFindings && len(s.findings) > 0 {
		state |= StateHasFindings
	}
	if len(s.pendingChecks) > 0 {
		state |= StatePending
	}
	return state
}

// CommitCount returns the number of commits on the PR.
// Returns 0 if no PR exists.
func (s *Session[T]) CommitCount() int {
	return s.commitCount
}

// CanAddCommits checks a maintenance publication against the existing budget.
// count must be the authoritative number of commits ahead of the current base.
// A stale comparison may overstate that number; correcting it never resets the
// dynamic baseline or removes a hold. Merge-excluding budgets require the
// session's original comparison because its separate non-merge count is bound to it.
func (s *Session[T]) CanAddCommits(count, additional int) bool {
	if count < 0 || additional <= 0 || s.HasTurnLimitLabel() {
		return false
	}
	used := count
	switch {
	case s.manager.dynamicCommitBudget:
		if s.meta.CommitBudgetBaseline < 0 || s.meta.CommitBudgetBaseline > count {
			return false
		}
		used -= s.meta.CommitBudgetBaseline
	case s.manager.excludeMergeCommitsFromBudget:
		if count != s.commitCount {
			return false
		}
		used = s.budgetCommits
	}
	return s.manager.maxCommits <= 0 || (used <= s.manager.maxCommits && additional <= s.manager.maxCommits-used)
}

func (s *Session[T]) budgetCommitCount() int {
	if s.manager.excludeMergeCommitsFromBudget {
		return s.budgetCommits
	}
	return s.commitCount
}

// commitBudgetUsed returns the commit count the turn limit is measured against:
// commits since the last ResetCommitBudget under WithDynamicCommitBudget
// (NewSession clamps the baseline, so never negative), else the configured
// static commit count.
func (s *Session[T]) commitBudgetUsed() int {
	if s.manager.dynamicCommitBudget {
		return s.commitCount - s.meta.CommitBudgetBaseline
	}
	return s.budgetCommitCount()
}

// PendingChecks returns the names of checks that are not yet complete.
func (s *Session[T]) PendingChecks() []string {
	return s.pendingChecks
}

// PRNumber returns the number of the existing PR, or 0 if none exists.
func (s *Session[T]) PRNumber() int {
	return s.prNumber
}

// HeadSHA returns the head commit SHA of the existing PR, or "" if none exists.
func (s *Session[T]) HeadSHA() string {
	return s.prHeadSHA
}

// IsDraft reports whether the existing PR is a draft. False when no PR exists.
func (s *Session[T]) IsDraft() bool {
	return s.prDraft
}

// Assignees returns the login names of users assigned to the existing PR.
func (s *Session[T]) Assignees() []string {
	return s.prAssignees
}

// Labels returns the label names on the existing PR.
func (s *Session[T]) Labels() []string {
	return s.prLabels
}

// Path returns the resource path being reconciled (e.g. "packages/foo.yaml").
func (s *Session[T]) Path() string {
	return s.resource.Path
}

// Extract returns the embedded data from the PR body.
func (s *Session[T]) Extract() (*T, error) {
	if !s.State().HasPR() {
		return nil, nil
	}

	return s.manager.Extract(s.prBody)
}

// State-label suffixes are defined once so readers and writers cannot drift.
const (
	turnLimitLabelSuffix      = "/turn-limit"
	readyForReviewLabelSuffix = "/ready-for-review"
	gaveUpLabelSuffix         = "/too-hard-need-human"
	closedLabelSuffix         = "/closed-by-bot"
)

func (s *Session[T]) turnLimitLabel() string {
	return NormalizeLabel(s.manager.identity + turnLimitLabelSuffix)
}

func (s *Session[T]) readyForReviewLabel() string {
	return NormalizeLabel(s.manager.identity + readyForReviewLabelSuffix)
}

func (s *Session[T]) gaveUpLabel() string {
	return NormalizeLabel(s.manager.identity + gaveUpLabelSuffix)
}

// HasTurnLimitLabel reports whether the PR carries this identity's
// turn-limit label (applied by ApplyTurnLimit). False when no PR exists.
func (s *Session[T]) HasTurnLimitLabel() bool {
	return s.HasLabel(s.turnLimitLabel())
}

// HasReadyForReviewLabel reports whether the PR carries this identity's
// ready-for-review label (applied by ApplyReadyForReview). False when no PR
// exists.
func (s *Session[T]) HasReadyForReviewLabel() bool {
	return s.HasLabel(s.readyForReviewLabel())
}

// HasGaveUpLabel reports whether the PR carries this identity's
// too-hard-need-human label (applied by ApplyGaveUp, removed by
// ClearGaveUp). False when no PR exists.
func (s *Session[T]) HasGaveUpLabel() bool {
	return s.HasLabel(s.gaveUpLabel())
}

// PRURL returns the HTML URL of the existing PR, or "" if none exists.
func (s *Session[T]) PRURL() string {
	return s.prURL
}

// ApplyTurnLimit adds a turn-limit label to the PR, preventing further
// commits from being added. Unlike adding a skip label, this does not
// block the PR from being rebased if it develops merge conflicts.
// Returns the PR URL. This is a no-op if no PR exists.
func (s *Session[T]) ApplyTurnLimit(ctx context.Context) (string, error) {
	if s.prNumber == 0 {
		return "", nil
	}
	turnLimitLabel := s.turnLimitLabel()
	if slices.Contains(s.prLabels, turnLimitLabel) {
		clog.InfoContext(ctx, "PR already has turn-limit label", "pr", s.prNumber)
		return s.prURL, nil
	}
	clog.InfoContext(ctx, "PR hit turn limit, adding turn-limit label", "pr", s.prNumber, "commits", s.commitCount, "budget_commits", s.commitBudgetUsed(), "max", s.manager.maxCommits)

	if _, _, err := s.client.Issues.AddLabelsToIssue(ctx, s.owner, s.repo, s.prNumber, []string{turnLimitLabel}); err != nil {
		return "", fmt.Errorf("adding turn-limit label: %w", err)
	}
	// Cache the label so a same-session caller sees it.
	s.prLabels = append(s.prLabels, turnLimitLabel)
	return s.prURL, nil
}

// ResetCommitBudget gives the PR a fresh WithMaxCommits-sized budget by moving
// the baseline to the current commit count. The change is in memory and persisted
// by the next Upsert, so reset and then iterate. No-op without a PR or
// WithDynamicCommitBudget.
//
// Gate the reset on review state that clears once addressed (e.g.
// HasUnresolvedReviews): if the gating signal never clears, the budget renews
// every round and maxCommits becomes a per-turn rather than total limit.
//
// A per-PR cap (WithMaxBudgetResets, default 3) bounds how many times the budget
// renews, so even a review signal that never clears cannot extend the turn limit
// without bound. The reset count is persisted in the PR body, so it holds across
// reconciles. Once the cap is reached the reset is a logged no-op.
//
// The cap applies to an effective reset count, not to the stored value alone:
// the count persisted in the body is combined with a lower bound the commit
// history implies (with WithMaxCommits set to N, a PR with C commits proves at
// least floor((C-1)/N) resets), and the larger governs. Editing the body to
// lower the count therefore cannot renew the budget more than one extra time
// beyond what the commits already prove, and adding commits only tightens the
// bound. Negative stored counts are treated as zero. The effective value is
// persisted, so a lowered count is corrected on the next renewal.
func (s *Session[T]) ResetCommitBudget(ctx context.Context) {
	if s.prNumber == 0 || !s.manager.dynamicCommitBudget {
		return
	}
	if s.meta.CommitBudgetBaseline == s.commitCount {
		return
	}
	limit := s.manager.maxBudgetResets
	if limit <= 0 {
		limit = defaultMaxBudgetResets
	}
	resets := s.effectiveBudgetResets()
	if resets >= limit {
		clog.InfoContext(ctx, "Commit budget reset cap reached, not renewing", "pr", s.prNumber, "resets", resets, "cap", limit)
		return
	}
	s.meta.BudgetResetCount = resets + 1
	clog.InfoContext(ctx, "Resetting dynamic commit budget", "pr", s.prNumber, "baseline", s.commitCount, "previous", s.meta.CommitBudgetBaseline, "resets", s.meta.BudgetResetCount, "cap", limit)
	s.meta.CommitBudgetBaseline = s.commitCount
}

// effectiveBudgetResets returns the reset count the WithMaxBudgetResets cap is
// enforced against. It never trusts the PR body alone: the stored count
// (negative values treated as zero) is combined with a lower bound the commit
// history implies. With WithMaxCommits set to N, each budget admits at most N
// commits, so a PR with C commits has already consumed at least floor((C-1)/N)
// resets. The larger of the stored and derived counts is returned, so a body
// edited to lower the stored count cannot claim fewer resets than the commits
// prove, and adding commits only raises the derived bound. With no commit limit
// configured (WithMaxCommits unset, so N == 0) the derived bound is zero and
// only the stored count applies.
func (s *Session[T]) effectiveBudgetResets() int {
	stored := max(s.meta.BudgetResetCount, 0)
	derived := 0
	if s.manager.maxCommits > 0 && s.commitCount > 0 {
		derived = (s.commitCount - 1) / s.manager.maxCommits
	}
	return max(stored, derived)
}

// maxReasoningEntries caps the reasoning log persisted in the PR body so the
// body stays bounded; AppendReasoning drops the oldest entries beyond it.
// Generous relative to commit budgets (WithMaxCommits deployments run around
// 10), so in practice nothing is dropped.
const maxReasoningEntries = 20

// AppendReasoning records the agent's reasoning summary for the commit
// identified by commitHeadline (the commit message's first line). The entry
// joins the reasoning log persisted in the PR body by the next Upsert, so the
// log accumulates one entry per commit across iterations. A no-op when
// summary is empty (a run that carried no reasoning contributes no entry).
// Once the log holds maxReasoningEntries entries, the oldest are dropped.
//
// Call this only when a commit is actually being created (not on the
// ErrNoChanges path): only then does Upsert regenerate the body that
// persists the log.
func (s *Session[T]) AppendReasoning(commitHeadline, summary string) {
	if summary == "" {
		return
	}
	s.meta.ReasoningLog = append(s.meta.ReasoningLog, ReasoningEntry{
		CommitHeadline: commitHeadline,
		Summary:        summary,
	})
	if len(s.meta.ReasoningLog) > maxReasoningEntries {
		s.meta.ReasoningLog = s.meta.ReasoningLog[len(s.meta.ReasoningLog)-maxReasoningEntries:]
	}
}

// ReasoningLog returns the per-commit reasoning entries recovered from the PR
// body plus any appended in this session, oldest first. Callers render it
// into PR-body fields (e.g. a per-commit "Agent reasoning" section). The
// returned slice is the session's own; treat it as read-only.
func (s *Session[T]) ReasoningLog() []ReasoningEntry {
	return s.meta.ReasoningLog
}

// SetHeadline records the caller's PR headline. The next Upsert persists it in
// the PR body, so a later reconcile reads it back through Headline. Like
// AppendReasoning, call it only when a commit is being created: only then
// does Upsert regenerate the body.
func (s *Session[T]) SetHeadline(headline string) {
	s.meta.Headline = headline
}

// SetVariantSummary records the caller's PR-body summary. The next Upsert
// persists it in the PR body, so a later reconcile reads it back through
// VariantSummary. Like SetHeadline, it is for the summary of the change the
// branch carries, which a run stacking a fix-up commit should keep.
func (s *Session[T]) SetVariantSummary(summary string) {
	s.meta.VariantSummary = summary
}

// VariantSummary returns the summary recorded by SetVariantSummary, recovered
// from the PR body on a later reconcile. Empty when no summary was recorded.
func (s *Session[T]) VariantSummary() string {
	return s.meta.VariantSummary
}

// Headline returns the headline recorded by SetHeadline, recovered from the
// PR body or set in this session. It is empty when no PR exists or no
// headline was recorded.
func (s *Session[T]) Headline() string {
	return s.meta.Headline
}

// ApplyReadyForReview adds a ready-for-review label to the PR, signaling
// that the bot has stopped iterating because CI is green and human review
// is needed. Idempotent: re-running when the label is already present is
// a no-op. This is a no-op if no PR exists. Returns the PR URL.
func (s *Session[T]) ApplyReadyForReview(ctx context.Context) (string, error) {
	if s.prNumber == 0 {
		return "", nil
	}
	label := s.readyForReviewLabel()
	if slices.Contains(s.prLabels, label) {
		return s.prURL, nil
	}
	clog.InfoContext(ctx, "PR is green, adding ready-for-review label", "pr", s.prNumber)
	if _, _, err := s.client.Issues.AddLabelsToIssue(ctx, s.owner, s.repo, s.prNumber, []string{label}); err != nil {
		return "", fmt.Errorf("adding ready-for-review label: %w", err)
	}
	// Cache the label so a same-session caller sees it.
	s.prLabels = append(s.prLabels, label)
	return s.prURL, nil
}

// ApplyGaveUp adds an <identity>/too-hard-need-human label to the PR,
// signaling that the agent has posted a give-up explanation and is handing
// the PR off for human review. Idempotent: re-running when the label is
// already present is a no-op. This is a no-op if no PR exists. Returns the
// PR URL.
func (s *Session[T]) ApplyGaveUp(ctx context.Context) (string, error) {
	if s.prNumber == 0 {
		return "", nil
	}
	label := s.gaveUpLabel()
	if slices.Contains(s.prLabels, label) {
		return s.prURL, nil
	}
	clog.InfoContext(ctx, "Agent gave up, adding too-hard-need-human label", "pr", s.prNumber, "label", label)
	if _, _, err := s.client.Issues.AddLabelsToIssue(ctx, s.owner, s.repo, s.prNumber, []string{label}); err != nil {
		return "", fmt.Errorf("adding too-hard-need-human label: %w", err)
	}
	// Cache the label so a same-session caller sees it.
	s.prLabels = append(s.prLabels, label)
	return s.prURL, nil
}

// ClearGaveUp removes the <identity>/too-hard-need-human label, signaling
// that the agent has recovered (pushed a fix, or the PR otherwise resolved).
// Pairs with ApplyGaveUp so the label tracks the give-up comment lifecycle.
// No-op if the label is not present on the PR or no PR exists. Returns the
// PR URL.
func (s *Session[T]) ClearGaveUp(ctx context.Context) (string, error) {
	if s.prNumber == 0 {
		return "", nil
	}
	label := s.gaveUpLabel()
	if !slices.Contains(s.prLabels, label) {
		return s.prURL, nil
	}
	clog.InfoContext(ctx, "Agent recovered, removing too-hard-need-human label", "pr", s.prNumber, "label", label)
	if _, err := s.client.Issues.RemoveLabelForIssue(ctx, s.owner, s.repo, s.prNumber, label); err != nil {
		return "", fmt.Errorf("removing too-hard-need-human label: %w", err)
	}
	s.prLabels = slices.DeleteFunc(s.prLabels, func(l string) bool { return l == label })
	return s.prURL, nil
}

// ClearReadyForReview removes the <identity>/ready-for-review label, for a
// caller about to act on a PR that is no longer ready for review as it
// stands. Pairs with ApplyReadyForReview. No-op if the label is not present on
// the PR or no PR exists. Returns the PR URL.
func (s *Session[T]) ClearReadyForReview(ctx context.Context) (string, error) {
	if s.prNumber == 0 {
		return "", nil
	}
	label := s.readyForReviewLabel()
	if !slices.Contains(s.prLabels, label) {
		return s.prURL, nil
	}
	clog.InfoContext(ctx, "PR is being worked on again, removing ready-for-review label", "pr", s.prNumber, "label", label)
	if _, err := s.client.Issues.RemoveLabelForIssue(ctx, s.owner, s.repo, s.prNumber, label); err != nil {
		return "", fmt.Errorf("removing ready-for-review label: %w", err)
	}
	s.prLabels = slices.DeleteFunc(s.prLabels, func(l string) bool { return l == label })
	return s.prURL, nil
}

// ReembedData replaces the data embedded in the PR body with data, keeping the
// rest of the body and the changemanager metadata as they are. It is for a run
// that changed nothing in the branch but learned something the embedded data
// should record, so a later Upsert finds the data current. No-op if no PR
// exists. Like Upsert, it refuses a PR that carries the skip label.
func (s *Session[T]) ReembedData(ctx context.Context, data *T) error {
	return s.reembedData(ctx, data, "", false)
}

// ReembedDataAtHead is ReembedData for a record that claims to describe the
// commit headSHA. It refuses, and writes nothing, when the PR's live head is
// not headSHA or when the live body is no longer the body this session read,
// so a newer push, a newer steer or a human edit made while the attempt ran
// is not overwritten (an edit between the live read and the PATCH is not
// covered, as the check and the write are separate calls) by a
// record built from the earlier attempt.
func (s *Session[T]) ReembedDataAtHead(ctx context.Context, data *T, headSHA string) error {
	if headSHA == "" {
		return errors.New("no head SHA to bind the data to")
	}
	return s.reembedData(ctx, data, headSHA, true)
}

func normalizeNewlines(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func (s *Session[T]) reembedData(ctx context.Context, data *T, headSHA string, exact bool) error {
	if s.prNumber == 0 {
		return nil
	}
	freshPR, _, err := s.client.PullRequests.Get(ctx, s.owner, s.repo, s.prNumber)
	if err != nil {
		return fmt.Errorf("refetching pull request: %w", err)
	}
	if exact {
		if live := freshPR.GetHead().GetSHA(); headSHA != "" && live != headSHA {
			return fmt.Errorf("PR head %q is not the evaluated head %q", live, headSHA)
		}
		// The GraphQL and REST APIs may differ in line endings (CRLF from web edits).
		if normalizeNewlines(freshPR.GetBody()) != normalizeNewlines(s.prBody) {
			return errors.New("PR body changed since it was read, not overwriting it")
		}
	}
	skipLabel := s.skipLabel()
	for _, label := range freshPR.Labels {
		if label.GetName() == skipLabel {
			return errors.New("PR has skip label, not updating to avoid stomping manual changes")
		}
	}
	body, err := s.manager.templateExecutor.Replace(freshPR.GetBody(), &embeddedData[T]{Data: *data, Meta: s.meta})
	if err != nil {
		return fmt.Errorf("embedding data: %w", err)
	}
	if _, _, err := s.client.PullRequests.Edit(ctx, s.owner, s.repo, s.prNumber, &github.PullRequest{Body: new(body)}); err != nil {
		return fmt.Errorf("updating pull request: %w", err)
	}
	s.prBody = body
	return nil
}

// AddLabels adds the given labels to the existing PR. Labels exceeding
// GitHub's limit are shortened to a 40-character prefix and 10-character hash.
// This is a no-op if no PR exists or if all provided labels are already present.
func (s *Session[T]) AddLabels(ctx context.Context, labels []string) error {
	if s.prNumber == 0 || len(labels) == 0 {
		return nil
	}
	labels = normalizeLabels(labels)
	// Filter out labels that are already present.
	existing := make(map[string]struct{}, len(s.prLabels))
	for _, l := range s.prLabels {
		existing[l] = struct{}{}
	}
	var toAdd []string
	for _, l := range labels {
		if _, ok := existing[l]; !ok {
			toAdd = append(toAdd, l)
		}
	}
	if len(toAdd) == 0 {
		return nil
	}
	if _, _, err := s.client.Issues.AddLabelsToIssue(ctx, s.owner, s.repo, s.prNumber, toAdd); err != nil {
		return fmt.Errorf("adding labels: %w", err)
	}
	// Update the cached labels so subsequent calls are accurate.
	s.prLabels = append(s.prLabels, toAdd...)
	return nil
}

// ReplaceLabels adds the given labels to the existing PR (like AddLabels) and
// then, for each prefix in prefixes, removes labels under that prefix that are
// not in labels. Membership is per set, not one label per prefix: when labels
// contains several entries under one prefix, all of them stay. Labels under
// prefixes not listed in prefixes are never touched. With empty prefixes this
// is equivalent to AddLabels.
//
// The add happens before the remove so that a failure between the two steps
// leaves the PR with a duplicate label (repaired on the next reconcile) rather
// than with no label at all.
//
// A prefix with no desired label under it is skipped entirely: the caller's
// label derivation can legitimately produce nothing for a key on a given
// round, and that absence must not prune labels applied earlier.
// A failed removal does not stop the remaining removals, and the joined
// error reports every failure.
// This is a no-op if no PR exists.
func (s *Session[T]) ReplaceLabels(ctx context.Context, labels []string, prefixes []string) error {
	if s.prNumber == 0 {
		return nil
	}
	if err := s.AddLabels(ctx, labels); err != nil {
		return err
	}
	desired := make(map[string]struct{}, len(labels))
	for _, l := range labels {
		desired[l] = struct{}{}
	}
	var errs []error
	for _, prefix := range prefixes {
		if !slices.ContainsFunc(labels, func(l string) bool { return strings.HasPrefix(l, prefix) }) {
			continue
		}
		var stale []string
		for _, l := range s.prLabels {
			if !strings.HasPrefix(l, prefix) {
				continue
			}
			if _, ok := desired[l]; !ok {
				stale = append(stale, l)
			}
		}
		for _, l := range stale {
			clog.InfoContext(ctx, "Removing stale label", "pr", s.prNumber, "label", l)
			if _, err := s.client.Issues.RemoveLabelForIssue(ctx, s.owner, s.repo, s.prNumber, l); err != nil {
				// Keep the label cached: it is still on the PR.
				errs = append(errs, fmt.Errorf("removing label %q: %w", l, err))
				continue
			}
			s.prLabels = slices.DeleteFunc(s.prLabels, func(cached string) bool { return cached == l })
		}
	}
	return errors.Join(errs...)
}

// CloseAnyOutstanding closes the existing PR if one exists, then deletes its
// head branch unless WithDeleteBranchOnClose(false) is set, the PR carries the
// skip label, or its head is not this session's branch in this repository. A
// failed branch deletion is logged, not returned.
// If message is non-empty, it posts the message as a comment before closing.
// With WithClosedLabel, it first adds the CM's ClosedLabel, and returns
// without commenting or closing when it cannot: a PR this bot closed must
// never be closed without the label, or a reader would take the close for
// someone else's. When the label or the comment fails, or GitHub refuses the
// close with a 4xx, it takes the label off again, best effort, so a later
// close by someone else is not read as this bot's. A close that fails any
// other way, a rate limit included, keeps the label: GitHub may have carried
// it out, or the removal could not be sent.
// This is a no-op if no PR exists.
func (s *Session[T]) CloseAnyOutstanding(ctx context.Context, message string) error {
	if s.prNumber == 0 {
		return nil
	}

	clog.InfoContextf(ctx, "Closing PR #%d", s.prNumber)

	// Added even when the cached labels list it: someone may have removed it
	// since the session read them, and adding a present label is a no-op.
	if s.manager.addClosedLabel {
		label := s.manager.ClosedLabel()
		if _, _, err := s.client.Issues.AddLabelsToIssue(ctx, s.owner, s.repo, s.prNumber, []string{label}); err != nil {
			// The call can fail after GitHub added the label.
			s.removeClosedLabel(ctx)
			return fmt.Errorf("labeling pull request as closed by this bot: %w", err)
		}
		if !slices.Contains(s.prLabels, label) {
			s.prLabels = append(s.prLabels, label)
		}
	}

	// Post message as a comment if provided
	if message != "" {
		if _, _, err := s.client.Issues.CreateComment(ctx, s.owner, s.repo, s.prNumber, &github.IssueComment{
			Body: new(message),
		}); err != nil {
			s.removeClosedLabel(ctx)
			return fmt.Errorf("posting comment: %w", err)
		}
	}

	pr, _, err := s.client.PullRequests.Edit(ctx, s.owner, s.repo, s.prNumber, &github.PullRequest{
		State: new("closed"),
	})
	if err != nil {
		// A close GitHub refused left the PR open. Any other failure may
		// come after GitHub closed it, and a read of the PR's state can lag,
		// so the label stays, as it does under a rate limit: a wrong label on
		// an open PR comes off in the next session, and a label taken off a
		// PR this bot closed never comes back, since NewSession finds only
		// open PRs.
		if closeRefused(err) {
			s.removeClosedLabel(ctx)
		}
		return fmt.Errorf("closing pull request: %w", err)
	}

	if s.manager.deleteBranchOnClose {
		s.deleteClosedHeadBranch(ctx, pr)
	}
	return nil
}

// removeClosedLabel takes the closed label off an open PR. Best effort: on
// failure the PR keeps the label until a later session removes it, and a close
// by someone else before then reads as this bot's.
func (s *Session[T]) removeClosedLabel(ctx context.Context) {
	if !s.manager.addClosedLabel {
		return
	}
	label := s.manager.ClosedLabel()
	rmCtx, cancel := cleanupContext(ctx)
	defer cancel()
	if _, err := s.client.Issues.RemoveLabelForIssue(rmCtx, s.owner, s.repo, s.prNumber, label); err != nil {
		clog.WarnContextf(ctx, "PR #%d stays open with %s: %v", s.prNumber, label, err)
		return
	}
	s.prLabels = slices.DeleteFunc(s.prLabels, func(l string) bool { return l == label })
}

// cleanupContext is for the calls that tidy up after a failed close. They
// outlive the reconcile's cancellation, because the failure that led to them
// may be its deadline, but a stalled GitHub must not hang the reconcile.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

// deleteClosedHeadBranch deletes the head branch of pr, which has just been
// closed. GitHub's automatic head-branch deletion acts only on merge, so
// without this every PR the automation closes leaves its branch behind.
//
// Best effort: the PR is already closed, and a retry could not finish the job
// because NewSession finds only open PRs.
func (s *Session[T]) deleteClosedHeadBranch(ctx context.Context, pr *github.PullRequest) {
	// pr is GitHub's response to the close, so its labels include a skip label
	// applied after NewSession read them.
	skipLabel := s.skipLabel()
	if slices.ContainsFunc(pr.Labels, func(l *github.Label) bool { return l.GetName() == skipLabel }) {
		clog.InfoContextf(ctx, "PR #%d has the %s label, keeping branch %s", s.prNumber, skipLabel, s.branchName)
		return
	}
	// A fork PR's head lives in the fork, so a same-named branch in this
	// repository is not part of that PR.
	head := pr.GetHead()
	if head.GetRef() != s.branchName || !strings.EqualFold(head.GetRepo().GetFullName(), s.owner+"/"+s.repo) {
		clog.InfoContextf(ctx, "PR #%d head %s:%s is not branch %s, keeping it", s.prNumber, head.GetRepo().GetFullName(), head.GetRef(), s.branchName)
		return
	}
	// The PR is already closed and NewSession will not find it again, so a
	// canceled reconcile must not abandon the delete.
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := s.client.Git.DeleteRef(delCtx, s.owner, s.repo, "heads/"+s.branchName); err != nil {
		if refAlreadyGone(err) {
			clog.InfoContextf(ctx, "Branch %s of closed PR #%d is already gone", s.branchName, s.prNumber)
			return
		}
		clog.WarnContextf(ctx, "Closed PR #%d but failed to delete branch %s: %v", s.prNumber, s.branchName, err)
		return
	}
	clog.InfoContextf(ctx, "Deleted branch %s of closed PR #%d", s.branchName, s.prNumber)
}

// closeRefused reports whether err is GitHub refusing a request with a 4xx
// status, so the request changed nothing and the label can come off. A rate
// limit is not one: the client refuses every request until the limit
// resets, the label's removal included, so the label stays and the run's
// retry closes the PR.
func closeRefused(err error) bool {
	ge, ok := errors.AsType[*github.ErrorResponse](err)
	return ok && ge.Response != nil &&
		ge.Response.StatusCode >= http.StatusBadRequest && ge.Response.StatusCode < http.StatusInternalServerError
}

// refAlreadyGone reports whether a DeleteRef error means the ref does not
// exist. GitHub answers a delete of a missing ref with 422 and the message
// "Reference does not exist", so checking for 404 alone would miss it.
func refAlreadyGone(err error) bool {
	ge, ok := errors.AsType[*github.ErrorResponse](err)
	if !ok || ge.Response == nil {
		return false
	}
	return ge.Response.StatusCode == http.StatusNotFound ||
		(ge.Response.StatusCode == http.StatusUnprocessableEntity && strings.Contains(ge.Message, "Reference does not exist"))
}

// AddAssignees adds the given logins as assignees on the existing PR.
// This is a no-op if no PR exists or if all provided logins are already assigned.
func (s *Session[T]) AddAssignees(ctx context.Context, logins []string) error {
	if s.prNumber == 0 || len(logins) == 0 {
		return nil
	}
	// Filter out logins that are already assigned.
	existing := make(map[string]struct{}, len(s.prAssignees))
	for _, a := range s.prAssignees {
		existing[a] = struct{}{}
	}
	var toAdd []string
	for _, l := range logins {
		if _, ok := existing[l]; !ok {
			toAdd = append(toAdd, l)
		}
	}
	if len(toAdd) == 0 {
		return nil
	}
	if _, _, err := s.client.Issues.AddAssignees(ctx, s.owner, s.repo, s.prNumber, toAdd); err != nil {
		return fmt.Errorf("adding assignees: %w", err)
	}
	// Update the cached assignees so subsequent calls are accurate.
	s.prAssignees = append(s.prAssignees, toAdd...)
	return nil
}

// UpsertMarkerComment posts or updates a single PR comment identified by a
// hidden HTML marker, so repeated calls update the same comment in place rather
// than accumulating duplicates. The marker is prepended to body and used to
// locate the existing comment on subsequent calls. When a comment with the
// marker already exists and its body is unchanged, no API write is made — this
// keeps a recurring signal (e.g. an agent reporting it has nothing to fix)
// quiet across reconcile loops. This is a no-op if no PR exists.
//
// The find-then-write is not atomic; its dedup relies on reconciles being
// serialized per resource (as the workqueue guarantees). A caller composing
// this outside that guarantee could race two creates into duplicate comments.
func (s *Session[T]) UpsertMarkerComment(ctx context.Context, marker, body string) error {
	if s.prNumber == 0 {
		return nil
	}

	want := marker + "\n" + body
	_, err := s.upsertMarkerCommentOn(ctx, s.prNumber, marker, want, func(existing string) bool { return existing == want })
	return err
}

// UpsertIssueMarkerComment posts or updates a single comment on the source
// issue, identified by a hidden HTML marker, so repeated calls update the same
// comment in place rather than accumulating duplicates. Unlike
// UpsertMarkerComment it targets the issue (s.resource.Number) and is not gated
// on a PR existing, so a reconciler can announce work on the issue before the
// first PR appears. It is a no-op on non-issue resources.
func (s *Session[T]) UpsertIssueMarkerComment(ctx context.Context, marker, body string) error {
	if s.resource == nil || s.resource.Type != githubreconciler.ResourceTypeIssue {
		return nil
	}
	want := marker + "\n" + body
	_, err := s.upsertMarkerCommentOn(ctx, s.resource.Number, marker, want, func(existing string) bool { return existing == want })
	return err
}

// UpsertIssueMarkerCommentForRevision is UpsertIssueMarkerComment for a body
// that varies run to run while its subject does not — an agent's prose
// explanation of the same issue, say. revision identifies the subject (e.g. a
// hash of the issue body) and is stamped into the comment as a hidden line
// after the marker. An existing comment carrying the same revision is left
// untouched even when body differs; only a changed revision rewrites it. This
// matters on issues in particular: an issue comment re-triggers the reconcile
// that posted it, so a comment rewritten on every retry would loop the
// reconciler on its own output. It reports whether the comment was created or
// rewritten (false on a dedup, a tolerated permission error, or a non-issue
// resource).
func (s *Session[T]) UpsertIssueMarkerCommentForRevision(ctx context.Context, marker, revision, body string) (bool, error) {
	if s.resource == nil || s.resource.Type != githubreconciler.ResourceTypeIssue {
		return false, nil
	}
	return s.upsertMarkerCommentOn(ctx, s.resource.Number, marker, revisionNote(marker, revision, body), func(existing string) bool {
		return hasRevision(existing, marker, revision)
	})
}

// upsertMarkerCommentOn is the find-or-create body shared by the marker
// comment upserts. number is the issue/PR number to comment on, want the full
// comment body to write (marker included), and upToDate decides whether an
// existing marker comment already says what want says, in which case no API
// write is made. It reports whether a comment was created or edited.
func (s *Session[T]) upsertMarkerCommentOn(ctx context.Context, number int, marker, want string, upToDate func(existing string) bool) (bool, error) {
	existing, err := s.findMarkerComment(ctx, number, marker)
	// ferr (not err) so the classified list error is what we return without
	// shadowing the err reused by the edit/create calls below.
	if done, ferr := s.skipMarkerCommentIfForbidden(ctx, number, "listing comments", err); done {
		return false, ferr
	}
	if existing != nil {
		if upToDate(existing.GetBody()) {
			clog.InfoContextf(ctx, "Marker comment already up to date on #%d, skipping", number)
			return false, nil
		}
		clog.InfoContextf(ctx, "Updating marker comment on #%d", number)
		_, _, err = s.client.Issues.EditComment(ctx, s.owner, s.repo, existing.GetID(), &github.IssueComment{
			Body: new(want),
		})
		_, cerr := s.skipMarkerCommentIfForbidden(ctx, number, "editing marker comment", err)
		return err == nil, cerr
	}

	clog.InfoContextf(ctx, "Posting marker comment on #%d", number)
	_, _, err = s.client.Issues.CreateComment(ctx, s.owner, s.repo, number, &github.IssueComment{
		Body: new(want),
	})
	_, cerr := s.skipMarkerCommentIfForbidden(ctx, number, "posting marker comment", err)
	return err == nil, cerr
}

// DeleteMarkerComment removes the comment identified by marker, if present. It
// is the inverse of UpsertMarkerComment: callers delete the comment once the
// condition it described no longer holds (e.g. the agent recovered and pushed a
// fix). This is a no-op if no PR exists or no matching comment is found.
func (s *Session[T]) DeleteMarkerComment(ctx context.Context, marker string) error {
	if s.prNumber == 0 {
		return nil
	}
	return s.deleteMarkerCommentOn(ctx, s.prNumber, marker)
}

// DeleteIssueMarkerComment removes the comment identified by marker from the
// source issue, if present. It is the inverse of UpsertIssueMarkerComment and
// UpsertIssueMarkerCommentForRevision. This is a no-op on non-issue resources
// or when no matching comment is found.
func (s *Session[T]) DeleteIssueMarkerComment(ctx context.Context, marker string) error {
	if s.resource == nil || s.resource.Type != githubreconciler.ResourceTypeIssue {
		return nil
	}
	return s.deleteMarkerCommentOn(ctx, s.resource.Number, marker)
}

// deleteMarkerCommentOn is the find-and-delete body shared by
// DeleteMarkerComment (targeting the PR) and DeleteIssueMarkerComment
// (targeting the issue).
func (s *Session[T]) deleteMarkerCommentOn(ctx context.Context, number int, marker string) error {
	existing, err := s.findMarkerComment(ctx, number, marker)
	if done, ferr := s.skipMarkerCommentIfForbidden(ctx, number, "listing comments", err); done {
		return ferr
	}
	if existing == nil {
		return nil
	}

	clog.InfoContextf(ctx, "Deleting stale marker comment on #%d", number)
	_, err = s.client.Issues.DeleteComment(ctx, s.owner, s.repo, existing.GetID())
	_, err = s.skipMarkerCommentIfForbidden(ctx, number, "deleting marker comment", err)
	return err
}

// findMarkerComment returns the first comment on the given issue/PR number
// whose body begins with marker, paging through all comments. Returns nil when
// none match. The prefix match (rather than a substring search) avoids matching
// a human reply that merely quotes the marker comment. The ListComments error is
// returned unwrapped so callers can classify it (see skipMarkerCommentIfForbidden).
func (s *Session[T]) findMarkerComment(ctx context.Context, number int, marker string) (*github.IssueComment, error) {
	opts := &github.IssueListCommentsOptions{PerPage: 100}
	for {
		comments, resp, err := s.client.Issues.ListComments(ctx, s.owner, s.repo, number, opts)
		if err != nil {
			return nil, err
		}
		for _, c := range comments {
			if strings.HasPrefix(c.GetBody(), marker) {
				return c, nil
			}
		}
		if resp.NextPage == 0 {
			return nil, nil
		}
		opts.Page = resp.NextPage
	}
}

// skipMarkerCommentIfForbidden classifies an error from a marker-comment API
// call. Marker comments are best-effort, so a missing permission (GitHub 403,
// e.g. the installation was not granted issues:write on this repo) degrades to
// a logged no-op rather than failing the reconcile. It returns (handled, err):
// handled is false only when err is nil and the caller should continue (used by
// the list path). On any non-nil error handled is true and err is nil (a
// tolerated 403) or wrapped, so a terminal caller can discard handled and just
// return err.
func (s *Session[T]) skipMarkerCommentIfForbidden(ctx context.Context, number int, op string, err error) (bool, error) {
	if err == nil {
		return false, nil
	}
	if ge, ok := errors.AsType[*github.ErrorResponse](err); ok && ge.Response != nil && ge.Response.StatusCode == http.StatusForbidden {
		clog.WarnContext(ctx, "Skipping marker comment: insufficient permission", "number", number, "op", op)
		return true, nil
	}
	return true, fmt.Errorf("%s: %w", op, err)
}

// PublishAsDraft asks the in-flight Upsert to publish the pushed changes as a
// draft and to append note to the pull request body, after the body template
// and before the standard footer. A new pull request opens as a draft; an
// existing one that is not a draft is converted to one, since GitHub's REST
// edit ignores the draft flag. It is meant for a run that had to stop before
// the agent finished (its time budget ran out, or the platform ended the
// request), so a partial change is never presented as ready for review. The
// note is recorded in the pull request body's metadata: a later session's
// Upsert keeps it in the body for as long as the pull request stays a draft,
// and drops it once someone marks the pull request ready for review; Upsert
// never marks it ready itself. Nothing else about the pull request changes,
// so a later Upsert calls makeChanges only for the usual reasons (a rebase,
// CI failures, review findings, changed data, or a label to add or remove).
// A caller that wants the agent to resume the partial work must arrange that
// itself.
func (s *Session[T]) PublishAsDraft(note string) {
	s.draftNote = note
}

// settleDraftNote returns the note the body carries on this Upsert and records
// it in the metadata: this run's note when it stopped early, the recorded note
// while the pull request is still a draft, and none once it is not, since a
// pull request marked ready for review no longer needs to explain being a
// draft.
func (s *Session[T]) settleDraftNote() string {
	switch {
	case s.draftNote != "":
		s.meta.DraftNote = s.draftNote
	case !s.prDraft:
		s.meta.DraftNote = ""
	}
	return s.meta.DraftNote
}

// convertToDraft converts the existing pull request to a draft through the
// GraphQL mutation, which is the only API that can do so.
func (s *Session[T]) convertToDraft(ctx context.Context, nodeID string) error {
	if s.gqlClient == nil {
		return errors.New("no GraphQL client on session")
	}
	if nodeID == "" {
		return errors.New("pull request has no node id")
	}
	var mutation struct {
		ConvertPullRequestToDraft struct {
			ClientMutationId string
		} `graphql:"convertPullRequestToDraft(input: $input)"`
	}
	return s.gqlClient.Mutate(ctx, "ConvertPullRequestToDraft", &mutation, githubv4.ConvertPullRequestToDraftInput{
		PullRequestID: githubv4.ID(nodeID),
	}, nil)
}

// StoredData returns the PRData embedded in the existing PR body, or false if
// no PR exists or the data cannot be extracted. Callers can use this on
// ITERATION passes to recover request metadata that was embedded during the
// FRESH pass, avoiding the need for in-process caches that break under
// multi-replica deployments.
func (s *Session[T]) StoredData() (*T, bool) {
	if s.prBody == "" {
		return nil, false
	}
	data, err := s.manager.Extract(s.prBody)
	if err != nil {
		return nil, false
	}
	return data, true
}

// Findings returns the list of findings to be addressed.
// Returns nil if no PR exists or if all checks passed.
func (s *Session[T]) Findings() []callbacks.Finding {
	return s.findings
}

// FindingsFullText returns the findings with each review finding's Details
// replaced by its full quoted text when the rendered preview was cut at the
// display cap. It is for identifying the findings (for example hashing them),
// not for showing them to the agent. A missing full input returns nil so a
// later change beyond the preview cannot match an earlier attempt.
func (s *Session[T]) FindingsFullText() []callbacks.Finding {
	if s.findings == nil {
		return nil
	}
	out := make([]callbacks.Finding, len(s.findings))
	copy(out, s.findings)
	for i, f := range out {
		if f.Kind == callbacks.FindingKindReview {
			if full, ok := s.reviewBodies.full(f.Identifier); ok {
				out[i].Details = f.Details + "\n" + full
				out[i].DetailsTruncated = false
				continue
			}
		}
		if f.DetailsTruncated {
			return nil
		}
	}
	return out
}

// HasUnresolvedReviews reports whether the PR carries review feedback the bot
// still owes a response to. Thread and conversation findings drop out after
// the bot answers them. Review bodies drop out after a push, or, with
// WithReviewBodyReplies, after the bot answers that exact text. This says
// nothing about the reviewer's acceptance of the answer.
//
// Callers gate ResetCommitBudget on this so review feedback grants a fresh
// commit budget. Because a thread the bot has answered no longer counts, a
// refuted finding the bot replied to and left open cannot renew the budget every
// round.
func (s *Session[T]) HasUnresolvedReviews() bool {
	for _, f := range s.findings {
		if f.Kind != callbacks.FindingKindReview {
			continue
		}
		if strings.HasPrefix(f.Identifier, reviewBodyIdentifierPrefix) || strings.HasPrefix(f.Identifier, conversationIdentifierPrefix) {
			return true
		}
		if _, awaiting := s.reviewThreadsAwaitingReply[f.Identifier]; awaiting {
			return true
		}
	}
	return false
}

// findingByID returns the session finding matching kind and identifier, or an
// error naming the identifier when the session carries no such finding. It is
// the shared lookup behind every finding callback: a callback acts only on a
// finding this session discovered, so a caller-supplied identifier (which may
// originate from model output derived from untrusted review text) that matches
// no finding is refused before any GitHub read or write.
func (s *Session[T]) findingByID(kind callbacks.FindingKind, identifier string) (callbacks.Finding, error) {
	for _, f := range s.findings {
		if f.Kind == kind && f.Identifier == identifier {
			return f, nil
		}
	}
	return callbacks.Finding{}, fmt.Errorf("finding not found: %s/%s", kind, identifier)
}

// FindingCallbacks returns finding reads and deferred review-thread actions.
// The returned callbacks can be embedded into agent tool callbacks.
// Finding details are pre-fetched in NewSession.
//
// Every callback validates its identifier against the session's own findings
// before acting, so a caller cannot direct a GitHub read or mutation at a
// finding this session never surfaced.
//
// Reply requires WithFindingReplies or WithReviewBodyReplies.
// ResolveWithReply additionally requires WithCombinedFindingResolution so consumers can adapt their prompts, callback
// wrappers and eval fixtures before changing their tool contract.
//
// Resolve, Reply and ResolveWithReply queue actions without touching GitHub.
// Upsert applies the queue once the run's commit has been
// pushed (a run that pushes nothing posts only its refutations), so a thread is
// never marked fixed ahead of, or without, the change that fixes it. When Reply
// is set, Resolve refuses a thread with no reply queued on it: a resolution
// carries its disposition or does not happen (see flushThreadActions), and the
// refusal tells the agent to post one rather than dropping its resolution at
// the flush.
// WithReviewerOwnedCompletion turns committed resolution requests into evidence
// replies; the originating reviewer retains completion authority. Without a
// fixing push, evidence uses Reply instead.
func (s *Session[T]) FindingCallbacks() callbacks.FindingCallbacks {
	// Built on the reconciler goroutine before any tool runs, so the lazy
	// creation is not racing the tool calls that use the queue.
	if s.threads == nil {
		s.threads = &threadActions{}
	}
	cb := callbacks.FindingCallbacks{
		Findings: s.findings,
		GetDetails: func(_ context.Context, kind callbacks.FindingKind, identifier string) (string, error) {
			f, err := s.findingByID(kind, identifier)
			if err != nil {
				return "", err
			}
			return f.Details, nil
		},
		GetLogs: func(ctx context.Context, kind callbacks.FindingKind, identifier string) (string, error) {
			f, err := s.findingByID(kind, identifier)
			if err != nil {
				return "", err
			}
			if s.manager != nil && s.manager.fullReviewBodyLogs {
				if full, ok := s.reviewBodies.full(identifier); ok && kind == callbacks.FindingKindReview {
					return full, nil
				}
			}
			if kind != callbacks.FindingKindCICheck {
				return f.Details, nil
			}
			provider, enriched, err := resolveCheckProvider(ctx, s.client, s.owner, s.repo, s.manager.checkProviders, f)
			if err != nil {
				// Publisher lookup must not hide logs needed to diagnose a check.
				statusCode := 0
				if apiErr, ok := errors.AsType[*github.ErrorResponse](err); ok && apiErr.Response != nil {
					statusCode = apiErr.Response.StatusCode
				}
				clog.WarnContext(ctx, "Check App identity lookup failed; using existing log provider", "check_run", f.Identifier, "error_type", fmt.Sprintf("%T", errors.Unwrap(err)), "http_status", statusCode)
				return matchCheckProvider(s.manager.checkProviders, f).Logs(ctx, s.client, s.owner, s.repo, f)
			}
			return provider.Logs(ctx, s.client, s.owner, s.repo, enriched)
		},
		Retry: func(ctx context.Context, kind callbacks.FindingKind, identifier string) error {
			if kind != callbacks.FindingKindCICheck {
				return fmt.Errorf("retry is only supported for CI check findings, got: %s", kind)
			}
			f, err := s.findingByID(kind, identifier)
			if err != nil {
				return err
			}
			provider, enriched, err := resolveCheckProvider(ctx, s.client, s.owner, s.repo, s.manager.checkProviders, f)
			if err != nil {
				return err
			}
			return provider.Rerun(ctx, s.client, s.owner, s.repo, enriched)
		},
		Resolve: func(_ context.Context, identifier string) error {
			if err := s.validateThreadFinding(identifier); err != nil {
				return err
			}
			if s.repliesEnabled() && !s.threads.hasReply(identifier) {
				return errors.New("reply to the finding before resolving it: a thread is resolved only once a reply states its disposition")
			}
			s.threads.addResolve(identifier)
			return nil
		},
	}

	if s.repliesEnabled() && s.manager.combinedFindingResolution {
		cb.ResolveWithReply = func(_ context.Context, identifier, body string) error {
			if err := s.validateThreadFinding(identifier); err != nil {
				return err
			}
			body = sanitizeReplyBody(body)
			if body == "" {
				return errors.New("empty reply body")
			}
			s.threads.addDisposition(identifier, body)
			return nil
		}
	}
	if s.repliesEnabled() {
		cb.Reply = func(_ context.Context, identifier, body string) error {
			if strings.HasPrefix(identifier, reviewBodyIdentifierPrefix) && !s.manager.reviewBodyReplies {
				return errors.New("cannot reply to review body findings, only review thread findings can be replied to")
			}
			if _, err := s.findingByID(callbacks.FindingKindReview, identifier); err != nil {
				return err
			}
			if strings.HasPrefix(identifier, reviewBodyIdentifierPrefix) {
				if _, available := s.reviewBodyByID[identifier]; !available {
					return errors.New("review body reply unavailable: complete reply history was not read; leave the finding open")
				}
			}
			body = sanitizeReplyBody(body)
			if body == "" {
				return errors.New("empty reply body")
			}
			s.threads.addReply(identifier, body)
			return nil
		}
	}

	return cb
}

// validateThreadFinding rejects non-thread or unknown findings before any
// thread action is recorded.
func (s *Session[T]) validateThreadFinding(identifier string) error {
	if strings.HasPrefix(identifier, reviewBodyIdentifierPrefix) {
		return errors.New("cannot resolve review body findings, only review thread findings can be resolved")
	}
	if strings.HasPrefix(identifier, conversationIdentifierPrefix) {
		return errors.New("cannot resolve conversation comment findings, only review thread findings can be resolved")
	}
	_, err := s.findingByID(callbacks.FindingKindReview, identifier)
	return err
}

// repliesEnabled reports whether the manager gave the agent the reply tool
// (WithFindingReplies), and so whether a resolution can, and must, carry a
// disposition reply.
func (s *Session[T]) repliesEnabled() bool {
	return s.manager != nil && s.manager.findingReplies
}

// threadReply is a reply the agent asked to post in a review thread, held until
// the run's outcome is known.
type threadReply struct {
	threadID string
	body     string
}

// threadActions queues the review-thread replies and resolutions an agent
// requests during a run until Upsert knows the run's outcome. It carries its
// own lock, so a Session stays copyable and tool calls may run concurrently.
type threadActions struct {
	mu       sync.Mutex
	replies  []threadReply
	resolves []string
}

// addReply queues a review-thread reply.
func (q *threadActions) addReply(threadID, body string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.replies = append(q.replies, threadReply{threadID: threadID, body: body})
}

// addDisposition records both actions under one lock, so concurrent calls
// cannot observe a resolution without its disposition. Identical retries keep
// one reply and one resolution.
func (q *threadActions) addDisposition(threadID, body string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	reply := threadReply{threadID: threadID, body: body}
	if !slices.Contains(q.replies, reply) {
		q.replies = append(q.replies, reply)
	}
	if !slices.Contains(q.resolves, threadID) {
		q.resolves = append(q.resolves, threadID)
	}
}

// hasReply reports whether a reply is queued on the thread.
func (q *threadActions) hasReply(threadID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.ContainsFunc(q.replies, func(r threadReply) bool { return r.threadID == threadID })
}

// addResolve queues a review-thread resolution; a thread is queued once however
// many times the agent asks.
func (q *threadActions) addResolve(threadID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !slices.Contains(q.resolves, threadID) {
		q.resolves = append(q.resolves, threadID)
	}
}

// mark records how many actions are queued, so a later truncate can discard
// everything queued after it.
func (q *threadActions) mark() (replies, resolves int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.replies), len(q.resolves)
}

// truncate discards the actions queued after the given mark.
func (q *threadActions) truncate(replies, resolves int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.replies = q.replies[:min(replies, len(q.replies))]
	q.resolves = q.resolves[:min(resolves, len(q.resolves))]
}

// take removes and returns the queued actions. A nil queue holds nothing.
func (q *threadActions) take() ([]threadReply, []string) {
	if q == nil {
		return nil, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	replies, resolves := q.replies, q.resolves
	q.replies, q.resolves = nil, nil
	return replies, resolves
}

// BeginThreadActionScope opens a scope over the review-thread actions the agent
// queues from now on and returns the function that discards them. A reconciler
// that reverts an agent pass's edits calls discard so the pass's replies and
// resolutions are reverted with them; a pass whose edits stay never calls it,
// and Upsert applies the queue as usual. Scopes nest: discarding an inner
// scope leaves what was queued before it began.
func (s *Session[T]) BeginThreadActionScope() (discard func()) {
	if s.threads == nil {
		s.threads = &threadActions{}
	}
	q := s.threads
	replies, resolves := q.mark()
	return func() { q.truncate(replies, resolves) }
}

// flushThreadActions applies the review-thread replies and resolutions the
// agent requested during the run, now that the run's outcome is known.
// committed reports whether the run's finished change reached the branch; a
// partial change from a run that stopped early (see PublishAsDraft) does not
// count. When it did,
// every reply is posted and threads not owned by a reviewer are resolved,
// replies first so a resolved thread carries its disposition. When nothing was
// committed, only replies on threads the agent did not ask to resolve are posted.
// Those are refutations that stand without a change, whereas a "fixed" disposition or a
// resolution with no commit behind it would tell the reviewer the thread is
// handled when it is not, so those are dropped and logged. Failures are logged
// rather than returned: the commit is already on the branch, and a thread left
// unresolved resurfaces as a finding on the next pass. It returns how many
// replies did not post.
//
// A resolution carries its disposition or does not happen. With replies
// enabled, a thread is resolved only once a reply posted on it in this flush,
// whether the agent never queued one or the post failed; a thread resolved with
// nothing on it to say why would hide the finding from every later pass. Without
// replies, the pushed commit is the only disposition a resolution can carry, so
// it proceeds on that alone. A resolution that fails after its reply posted
// retracts the reply (see retractReplies): the thread would otherwise stay open
// with the bot's reply last, which the next pass reads as settled (see
// threadAwaitsReply) and so never revisits, and a retracted reply hands the
// thread back to the bot.
//
// Replies to conversation comments and review bodies are posted whether or
// not the run committed a change (see postCommentReplies); the rules above
// cover the rest. One that does not post counts in the number returned, like a
// thread reply. A run that fails never reaches this flush: it drops them with
// the other queued thread actions (see dropThreadActions), so the comment is
// offered again on the next run.
func (s *Session[T]) flushThreadActions(ctx context.Context, committed bool) (unposted int) {
	replies, resolves := s.threads.take()
	if s.draftNote != "" {
		replies = slices.DeleteFunc(replies, func(r threadReply) bool { _, owned := s.reviewerOwnedThreads[r.threadID]; return owned })
	}
	replies, unposted = s.postCommentReplies(ctx, replies)
	if len(replies) == 0 && len(resolves) == 0 {
		return unposted
	}
	if !committed {
		kept := make([]threadReply, 0, len(replies))
		for _, r := range replies {
			if !slices.Contains(resolves, r.threadID) {
				kept = append(kept, r)
			}
		}
		if dropped := len(replies) - len(kept); dropped > 0 || len(resolves) > 0 {
			clog.WarnContext(ctx, "dropping review-thread actions the agent requested: the run committed no finished change", "resolutions", len(resolves), "replies", dropped)
		}
		replies, resolves = kept, nil
	}
	// replied holds, per thread, the node ids of the replies that posted.
	replied := make(map[string][]string, len(replies))
	for _, r := range replies {
		commentID, err := replyToReviewThread(ctx, s.gqlClient, r.threadID, s.markReply(r.body))
		if err != nil {
			clog.WarnContext(ctx, "failed to post a review-thread reply", "thread", r.threadID, "error", err.Error())
			unposted++
			continue
		}
		replied[r.threadID] = append(replied[r.threadID], commentID)
	}
	for _, id := range resolves {
		// Keep fix intent through the commit check above, even when only the
		// originating reviewer may resolve the thread.
		if _, owned := s.reviewerOwnedThreads[id]; owned {
			continue
		}
		if s.repliesEnabled() && len(replied[id]) == 0 {
			clog.WarnContext(ctx, "leaving a review thread open: no disposition reply posted on it", "thread", id)
			continue
		}
		err := resolveReviewThread(ctx, s.gqlClient, id)
		if err == nil {
			continue
		}
		clog.WarnContext(ctx, "failed to resolve a review thread", "thread", id, "error", err.Error())
		if len(replied[id]) > 0 {
			s.retractReplies(ctx, id, replied[id])
		}
	}
	return unposted
}

// markReply ends body with the CM's threadReplyMarker, so a later session
// reading the thread through another App installation still knows the reply
// as its own (see ownThreadReply).
func (s *Session[T]) markReply(body string) string {
	if s.manager == nil || s.manager.identity == "" {
		return body
	}
	return body + "\n\n" + threadReplyMarker(s.manager.identity)
}

// postCommentReplies publishes standalone answers to conversation comments and
// review bodies, leaving thread actions for their separate commit safeguards.
// A successful run may answer without changing code; a failed run drops its
// queue before reaching this point. Failed posts remain findings on the next run.
func (s *Session[T]) postCommentReplies(ctx context.Context, replies []threadReply) (rest []threadReply, unposted int) {
	rest = make([]threadReply, 0, len(replies))
	for _, r := range replies {
		if strings.HasPrefix(r.threadID, reviewBodyIdentifierPrefix) {
			if err := s.postReviewBodyReply(ctx, r); err != nil {
				clog.WarnContext(ctx, "failed to post a review body reply", "review", r.threadID, "error", err.Error())
				unposted++
			}
			continue
		}
		if !strings.HasPrefix(r.threadID, conversationIdentifierPrefix) {
			rest = append(rest, r)
			continue
		}
		if err := s.postConversationReply(ctx, r); err != nil {
			clog.WarnContext(ctx, "failed to post a conversation comment reply", "comment", r.threadID, "error", err.Error())
			unposted++
		}
	}
	return rest, unposted
}

// postConversationReply posts r as a new comment on the pull request.
func (s *Session[T]) postConversationReply(ctx context.Context, r threadReply) error {
	c, ok := s.conversationByID[r.threadID]
	if !ok {
		return fmt.Errorf("no conversation comment for %s", r.threadID)
	}
	body := conversationReplyBody(c, r.body)
	_, _, err := s.client.Issues.CreateComment(ctx, s.owner, s.repo, s.prNumber, &github.IssueComment{Body: &body})
	return err
}

// retractReplies removes the disposition replies posted on a thread whose
// resolution reported an error, so the thread awaits the bot again instead of
// reading as settled with the bot's reply last (see threadAwaitsReply). The
// error is ambiguous: GitHub can commit the resolution and lose the response,
// and retracting the reply from a thread that is in fact resolved would leave it
// closed with nothing on it to say why. So the thread's state is read back
// first, and the replies stay when the thread is resolved or its state cannot
// be read: an open thread carrying the bot's reply is visible to a reviewer,
// while a closed thread carrying nothing is not.
func (s *Session[T]) retractReplies(ctx context.Context, threadID string, commentIDs []string) {
	resolved, err := reviewThreadResolved(ctx, s.gqlClient, threadID)
	switch {
	case err != nil:
		clog.ErrorContext(ctx, "cannot read a review thread's state after its resolution failed; keeping its disposition reply, which reads as settled until a trusted author replies if the thread is open", "thread", threadID, "error", err.Error())
		return
	case resolved:
		clog.InfoContext(ctx, "review thread is resolved despite the reported error; keeping its disposition reply", "thread", threadID)
		return
	}
	for _, commentID := range commentIDs {
		if commentID == "" {
			clog.ErrorContext(ctx, "cannot retract a review-thread reply: it posted but its comment id was not returned, so the thread reads as settled until a trusted author replies", "thread", threadID)
			continue
		}
		if err := deleteReviewThreadComment(ctx, s.gqlClient, commentID); err != nil {
			clog.ErrorContext(ctx, "failed to retract a review-thread reply: the thread reads as settled until a trusted author replies", "thread", threadID, "comment", commentID, "error", err.Error())
		}
	}
}

// dropThreadActions discards the queued thread actions of a run that failed
// before its change was pushed: the run is retried from scratch, and the retry
// records its own.
func (s *Session[T]) dropThreadActions(ctx context.Context) {
	replies, resolves := s.threads.take()
	if len(replies) == 0 && len(resolves) == 0 {
		return
	}
	clog.WarnContext(ctx, "dropping review-thread actions the agent requested: the run failed before its change was pushed", "resolutions", len(resolves), "replies", len(replies))
}

// resolveReviewThread calls the GitHub resolveReviewThread GraphQL mutation.
func resolveReviewThread(ctx context.Context, gqlClient *graphqlclient.GraphQLClient, threadID string) error {
	var mutation struct {
		ResolveReviewThread struct {
			Thread struct {
				Id         string
				IsResolved bool
			}
		} `graphql:"resolveReviewThread(input: $input)"`
	}

	return gqlClient.Mutate(ctx, "ResolveReviewThread", &mutation, githubv4.ResolveReviewThreadInput{
		ThreadID: githubv4.ID(threadID),
	}, nil)
}

// reviewThreadResolved reads back whether a review thread is resolved, via a
// GraphQL node query on the thread's id. retractReplies consults it after a
// resolution reports an error, since the resolution may have landed anyway.
func reviewThreadResolved(ctx context.Context, gqlClient *graphqlclient.GraphQLClient, threadID string) (bool, error) {
	var query struct {
		Node struct {
			Thread struct {
				IsResolved bool
			} `graphql:"... on PullRequestReviewThread"`
		} `graphql:"node(id: $id)"`
	}

	if err := gqlClient.Query(ctx, "ReviewThreadResolved", &query, map[string]any{
		"id": githubv4.ID(threadID),
	}); err != nil {
		return false, err
	}
	return query.Node.Thread.IsResolved, nil
}

// replyToReviewThread posts a reply in a review thread via the GitHub
// addPullRequestReviewThreadReply GraphQL mutation and returns the posted
// comment's node id, which deleteReviewThreadComment takes to retract it. A nil
// error means the reply posted: the client surfaces the response's errors array
// as an error, and a payload field is null only alongside an entry there. The id
// is empty only if a successful payload omits the comment; the reply is on the
// thread all the same, so the caller treats it as posted and merely cannot
// retract it. Reporting that case as a failure would leave the thread open with
// the bot's reply last, the settled state the caller's retraction exists to
// avoid. The thread's node ID is the finding identifier already carried from
// NewSession, so no comment lookup is needed — this uses less new client surface
// than the REST reply-in-thread call, which would need the root comment's
// databaseId, the PR number, and owner/repo.
func replyToReviewThread(ctx context.Context, gqlClient *graphqlclient.GraphQLClient, threadID, body string) (string, error) {
	if threadID == "" {
		return "", errors.New("empty review thread id")
	}
	if body == "" {
		return "", errors.New("empty reply body")
	}

	var mutation struct {
		AddPullRequestReviewThreadReply struct {
			Comment struct {
				Id string
			}
		} `graphql:"addPullRequestReviewThreadReply(input: $input)"`
	}

	if err := gqlClient.Mutate(ctx, "AddPullRequestReviewThreadReply", &mutation, githubv4.AddPullRequestReviewThreadReplyInput{
		PullRequestReviewThreadID: githubv4.ID(threadID),
		Body:                      githubv4.String(body),
	}, nil); err != nil {
		return "", err
	}
	return mutation.AddPullRequestReviewThreadReply.Comment.Id, nil
}

// deleteReviewThreadComment removes a review-thread comment the bot posted via
// the GitHub deletePullRequestReviewComment GraphQL mutation. flushThreadActions
// uses it to retract a disposition reply whose resolution then failed.
func deleteReviewThreadComment(ctx context.Context, gqlClient *graphqlclient.GraphQLClient, commentID string) error {
	if commentID == "" {
		return errors.New("empty review comment id")
	}

	var mutation struct {
		DeletePullRequestReviewComment struct {
			ClientMutationId string
		} `graphql:"deletePullRequestReviewComment(input: $input)"`
	}

	return gqlClient.Mutate(ctx, "DeletePullRequestReviewComment", &mutation, githubv4.DeletePullRequestReviewCommentInput{
		ID: githubv4.ID(commentID),
	}, nil)
}

// ErrNoChanges can be returned by the makeChanges callback to signal that no
// diff was produced. Upsert passes this error through (wrapped) so the caller
// can decide how to handle it (e.g. close an existing PR, log, or ignore).
//
// Upsert also translates clonemanager.ErrNothingToCommit into ErrNoChanges so
// callbacks using clonemanager.MakeAndPushChanges don't need to map it manually.
var ErrNoChanges = errors.New("no changes")

// errThreadRepliesNotPosted fails a run that changed nothing and could not post
// a review-thread reply (see Upsert).
var errThreadRepliesNotPosted = errors.New("review-thread replies not posted")

// Upsert creates a new PR or updates an existing one with the provided properties.
// Labels exceeding GitHub's limit are shortened to a 40-character prefix and
// 10-character hash. It only calls makeChanges when refresh is needed: no existing
// PR, merge conflict, CI failures (only when WithFindingsIteration is enabled), or
// embedded data differs.
//
// If makeChanges returns ErrNoChanges (or clonemanager.ErrNothingToCommit, which
// is translated to ErrNoChanges), it is passed through (wrapped) so the caller
// can check for it with errors.Is.
//
// Returns a RequeueAfter error if GitHub is still computing the PR's mergeable status.
// Returns an error if the PR should be skipped (skip label or assigned to someone).
func (s *Session[T]) Upsert(
	ctx context.Context,
	data *T,
	draft bool,
	labels []string,
	makeChanges func(ctx context.Context, branchName string) error,
) (prURL string, err error) {
	labels = normalizeLabels(labels)

	// Check if refresh is needed
	needsRefresh, err := s.needsRefresh(ctx, data, labels)
	if err != nil {
		return "", err
	}

	if !needsRefresh {
		clog.InfoContext(ctx, "PR is up to date, no refresh needed")
		return s.prURL, nil
	}

	// Make code changes on the branch. clonemanager.ErrNothingToCommit is
	// surfaced when MakeAndPushChanges runs an updateFn that produces no diff;
	// translate it into the standard ErrNoChanges so callers only have to
	// check for one sentinel.
	// Review-thread replies and resolutions the agent requested while making
	// changes are applied only now that the outcome is known: in full after
	// the push, only the refutations on a no-change run, and not at all on a
	// failed run (see flushThreadActions).
	err = makeChanges(ctx, s.branchName)

	// Publication phase: the branch is pushed (or the outcome is known), so
	// from here on the request's cancellation must not discard it. The derived
	// context is a no-op without a run budget (see runbudget.PublicationContext).
	ctx, cancelPublication := runbudget.PublicationContext(ctx)
	defer cancelPublication()

	switch {
	case errors.Is(err, ErrNoChanges) || errors.Is(err, clonemanager.ErrNothingToCommit):
		// A refutation that did not post leaves its thread waiting on the bot,
		// with no commit to spend the budget, so every later event would run
		// the agent again. Failing the run hands it to the queue's bounded
		// retries instead.
		if unposted := s.flushThreadActions(ctx, false); unposted > 0 {
			return "", fmt.Errorf("upsert %s: %d review-thread replies did not post: %w", s.branchName, unposted, errThreadRepliesNotPosted)
		}
		return "", fmt.Errorf("upsert %s: %w", s.branchName, ErrNoChanges)
	case err != nil:
		s.dropThreadActions(ctx)
		return "", fmt.Errorf("making changes: %w", err)
	}
	// A run that stopped early pushed a partial change, which cannot vouch
	// for the findings the agent marked fixed along the way, so their
	// resolutions are dropped and the threads stay open for the next run.
	s.flushThreadActions(ctx, s.draftNote == "")

	// A run that stopped early publishes as a draft with its note up front, so
	// the partial change is never presented as ready for review.
	draftNote := s.settleDraftNote()
	if draftNote != "" {
		draft = true
	}

	// Catch agent-revert: makeChanges pushed commits, but they net-zero against
	// base. When closeOnEmptyDiff is false, fall through to update so the body
	// re-embeds current data and breaks the trigger/agent cycle.
	if s.manager.closeOnEmptyDiff {
		comp, _, err := s.client.Repositories.CompareCommits(ctx, s.owner, s.repo, s.ref, s.branchName, &github.ListOptions{PerPage: 1})
		if err != nil {
			return "", fmt.Errorf("comparing branch to base: %w", err)
		}
		if len(comp.Files) == 0 {
			clog.InfoContextf(ctx, "Branch %s has no aggregate diff against %s", s.branchName, s.ref)
			return "", s.CloseAnyOutstanding(ctx, "Closing PR because all changes have been resolved.")
		}
	}

	// Generate PR title and body from templates
	title, err := s.manager.render(s.manager.titleTemplate, data)
	if err != nil {
		return "", fmt.Errorf("executing title template: %w", err)
	}

	body, err := s.manager.render(s.manager.bodyTemplate, data)
	if err != nil {
		return "", fmt.Errorf("executing body template: %w", err)
	}

	suffix := fmt.Sprintf("\n\n> **Note:** If you need to make manual changes to this PR, apply the `skip:%s` label. This gives full control of the PR to human operators: the automation will not post updates, close the PR, or delete the branch.", s.manager.identity)
	if draftNote != "" {
		suffix = "\n\n" + draftNote + suffix
	}

	// Append trace ID so developers can map this PR back to the agent trace.
	if spanCtx := trace.SpanFromContext(ctx).SpanContext(); spanCtx.IsValid() {
		suffix += s.manager.traceFooter(ctx, spanCtx.TraceID().String())
	}

	// Persist the caller's data and changemanager metadata in one block; carrying
	// the metadata keeps the commit-budget baseline and the reasoning log across
	// body regenerations.
	tail, err := s.manager.templateExecutor.Embed("", &embeddedData[T]{Data: *data, Meta: s.meta})
	if err != nil {
		return "", fmt.Errorf("embedding data: %w", err)
	}
	body = fitPRBody(ctx, body, suffix, tail)

	if s.prNumber == 0 {
		// Create new PR
		clog.InfoContextf(ctx, "Creating new PR with head %s and base %s", s.branchName, s.ref)

		pr, _, err := s.client.PullRequests.Create(ctx, s.owner, s.repo, &github.NewPullRequest{
			Title: new(title),
			Body:  new(body),
			Head:  new(s.branchName),
			Base:  new(s.ref),
			Draft: new(draft),
		})
		if err != nil {
			return "", fmt.Errorf("creating pull request: %w", err)
		}

		// Apply labels
		if len(labels) > 0 {
			if _, _, err := s.client.Issues.AddLabelsToIssue(ctx, s.owner, s.repo, pr.GetNumber(), labels); err != nil {
				return "", fmt.Errorf("adding labels: %w", err)
			}
		}

		s.prNumber = pr.GetNumber()
		s.prURL = pr.GetHTMLURL()

		clog.InfoContextf(ctx, "Created PR #%d: %s", s.prNumber, s.prURL)
		return s.prURL, nil
	}

	// Update existing PR
	clog.InfoContextf(ctx, "Updating existing PR #%d", s.prNumber)

	// Refetch PR to check for skip label (could have been added since session creation)
	freshPR, _, err := s.client.PullRequests.Get(ctx, s.owner, s.repo, s.prNumber)
	if err != nil {
		return "", fmt.Errorf("refetching pull request: %w", err)
	}

	// Check skip label on fresh PR
	skipLabel := s.skipLabel()
	for _, label := range freshPR.Labels {
		if label.GetName() == skipLabel {
			return "", errors.New("PR has skip label, not updating to avoid stomping manual changes")
		}
	}

	_, _, err = s.client.PullRequests.Edit(ctx, s.owner, s.repo, s.prNumber, &github.PullRequest{
		Title: new(title),
		Body:  new(body),
		Draft: new(draft),
	})
	if err != nil {
		return "", fmt.Errorf("updating pull request: %w", err)
	}

	// The REST edit above ignores the draft flag, so a run that stopped early
	// converts a ready pull request back to a draft here. Best-effort: the body
	// already carries the note, and if the conversion fails a later run finds a
	// ready pull request and drops the note as it would after a human marked it
	// ready. Only this run's own stop converts: a recorded note never undoes a
	// human marking the pull request ready.
	if s.draftNote != "" && !freshPR.GetDraft() {
		if err := s.convertToDraft(ctx, freshPR.GetNodeID()); err != nil {
			clog.WarnContext(ctx, "Failed to convert pull request to draft", "pr", s.prNumber, "error", err)
		}
	}

	// Only add labels missing from the PR, preserving labels set by other bots
	// or humans that this reconciler does not manage.
	existingLabelSet := make(map[string]struct{}, len(freshPR.Labels))
	for _, l := range freshPR.Labels {
		existingLabelSet[l.GetName()] = struct{}{}
	}
	desiredLabelSet := make(map[string]struct{}, len(labels))
	for _, l := range labels {
		desiredLabelSet[l] = struct{}{}
	}
	var missingLabels []string
	for _, l := range labels {
		if _, ok := existingLabelSet[l]; !ok {
			missingLabels = append(missingLabels, l)
		}
	}
	if len(missingLabels) > 0 {
		if _, _, err := s.client.Issues.AddLabelsToIssue(ctx, s.owner, s.repo, s.prNumber, missingLabels); err != nil {
			return "", fmt.Errorf("adding labels: %w", err)
		}
	}

	// Remove managed labels that the reconciler previously set but no longer
	// wants. Labels not declared as managed (set by humans or other bots) are
	// left untouched.
	for _, l := range s.manager.managedLabels {
		if _, desired := desiredLabelSet[l]; desired {
			continue
		}
		if _, present := existingLabelSet[l]; !present {
			continue
		}
		if _, err := s.client.Issues.RemoveLabelForIssue(ctx, s.owner, s.repo, s.prNumber, l); err != nil {
			return "", fmt.Errorf("removing label %q: %w", l, err)
		}
	}

	clog.InfoContextf(ctx, "Updated PR #%d: %s", s.prNumber, s.prURL)
	return s.prURL, nil
}

// needsRefresh determines if an existing PR needs to be refreshed.
// Checks embedded data first, then falls through to mergeability and CI state.
func (s *Session[T]) needsRefresh(ctx context.Context, expected *T, desiredLabels []string) (bool, error) {
	state := s.State()

	if !state.HasPR() {
		return true, nil
	}

	// Check if embedded data differs before consulting mergeable state.
	// Compare via JSON round-trip so that fields tagged json:"-" (such as
	// Request, which is only used for template rendering) are excluded from
	// the comparison.
	existing, err := s.manager.templateExecutor.Extract(s.prBody)
	if err != nil {
		clog.WarnContextf(ctx, "Failed to extract data from PR body: %v", err)
		return true, nil
	}

	// Compare only the caller's data; metadata changes (budget baseline,
	// reasoning log) must not force a refresh.
	existingJSON, err := json.Marshal(existing.Data)
	if err != nil {
		clog.WarnContextf(ctx, "Failed to marshal existing data: %v", err)
		return true, nil
	}
	expectedJSON, err := json.Marshal(expected)
	if err != nil {
		clog.WarnContextf(ctx, "Failed to marshal expected data: %v", err)
		return true, nil
	}
	if !bytes.Equal(existingJSON, expectedJSON) {
		clog.InfoContextf(ctx, "PR data differs, refresh needed: existing=%s expected=%s", existingJSON, expectedJSON)
		return true, nil
	}

	// Data matches — now check mergeability and CI state.
	switch {
	case state.NeedsRebase(), state.HasFindings():
		return true, nil
	case state.IsUnknown():
		clog.InfoContext(ctx, "PR mergeable status is still being computed by GitHub, requeueing")
		return false, workqueue.RequeueAfter(30 * time.Second)
	}

	// Check if the PR is missing any desired labels.
	existingSet := make(map[string]struct{}, len(s.prLabels))
	for _, l := range s.prLabels {
		existingSet[l] = struct{}{}
	}
	for _, l := range desiredLabels {
		if _, ok := existingSet[l]; !ok {
			clog.InfoContextf(ctx, "PR missing desired label %q, refresh needed: existing=%v desired=%v", l, s.prLabels, desiredLabels)
			return true, nil
		}
	}

	// Check if the PR carries a managed label that is no longer desired, which
	// Upsert needs to remove (e.g. a "manual review needed" label that should
	// be cleared once the diff that triggered it is gone).
	desiredSet := make(map[string]struct{}, len(desiredLabels))
	for _, l := range desiredLabels {
		desiredSet[l] = struct{}{}
	}
	for _, l := range s.manager.managedLabels {
		if _, onPR := existingSet[l]; !onPR {
			continue
		}
		if _, desired := desiredSet[l]; !desired {
			clog.InfoContextf(ctx, "PR has managed label %q that is no longer desired, refresh needed: existing=%v desired=%v", l, s.prLabels, desiredLabels)
			return true, nil
		}
	}

	return false, nil
}
