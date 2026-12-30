/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"context"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/changemanager"
)

// Option configures behavior common to every reconciler constructor in this
// package. It is accepted anywhere a constructor-specific option is.
type Option interface {
	PROption
	IssuesOption
}

// PROption configures a reconciler built with NewPR.
type PROption interface {
	applyPR(*prOptions)
}

// IssuesOption configures a reconciler built with NewIssues.
type IssuesOption interface {
	applyIssues(*issuesOptions)
}

// commonOptions holds the configuration shared by every reconciler variant.
type commonOptions struct {
	mode            Mode
	labels          []string
	labelFn         func(context.Context, *githubreconciler.Resource, []Diagnostic, []callbacks.Finding) []string
	resourceLabelFn func(*githubreconciler.Resource) []string
	syntheticPaths  bool
}

// prOptions holds the configuration for a reconciler built with NewPR.
type prOptions struct {
	commonOptions
	baseRevalidation                bool
	missingCheckRecoveryAfter       time.Duration
	unknownMergeabilityRequeueAfter time.Duration
	giveUp                          *changemanager.GiveUpComment
	ackComments                     bool
}

// WithMissingCheckRecovery refreshes an old managed head whose required CI has
// never registered. Each publication uses two signed maintenance commits: an
// anchor for first-parent source mirrors and an ordinary final merge that lets
// GitHub advance its comparison. The final tree is merged from the original
// heads; existing commits and signatures remain ancestors.
//
// A grace period avoids racing initial CI. A legacy bare-message refresh head
// can convert once to this format when required CI is still missing, even if
// its comparison is consistent. Trailer-format heads wait for CI or repair.
// Missing-CI and stale-comparison recovery both wait for the default branch to
// advance when the head already contains its tip. A stale comparison can then
// recover within the existing commit budget, fix mode, ownership, takeover
// and CI holds. Counts come from the explicit current-base/head comparison.
// Budgets and existing turn-limit labels stay intact. Blocked comparisons
// recheck hourly; unknown or inconsistent counts recheck after a minute.
//
// Off by default. Requires the git CLI (>= 2.40) and a commit signer.
// Cannot be combined with WithBaseRevalidation.
func WithMissingCheckRecovery(after time.Duration) PROption {
	return prOption(func(o *prOptions) { o.missingCheckRecoveryAfter = after })
}

// defaultPROptions returns the configuration NewPR starts from before applying
// options.
func defaultPROptions() prOptions {
	return prOptions{
		mode:                            ModeConfig,
		unknownMergeabilityRequeueAfter: defaultUnknownMergeabilityRequeueAfter,
	}
}

// issuesOptions holds the configuration for a reconciler built with NewIssues.
type issuesOptions struct {
	commonOptions
	closeMessage string
	grouping     Grouping
}

// option implements Option by mutating the common configuration.
type option func(*commonOptions)

func (f option) applyPR(o *prOptions)         { f(&o.commonOptions) }
func (f option) applyIssues(o *issuesOptions) { f(&o.commonOptions) }

// prOption implements PROption.
type prOption func(*prOptions)

func (f prOption) applyPR(o *prOptions) { f(o) }

// issuesOption implements IssuesOption.
type issuesOption func(*issuesOptions)

func (f issuesOption) applyIssues(o *issuesOptions) { f(o) }

// WithMode configures the reconciler's operating mode.
func WithMode(m Mode) Option {
	return option(func(o *commonOptions) {
		o.mode = m
	})
}

// WithLabels appends static labels applied by the reconciler's path leg:
// for NewPR the labels on the pull requests it creates, for NewIssues the
// labels on the issues it files — including any downstream trigger label
// (e.g. the materializer's). Labels accumulate across repeated uses.
func WithLabels(labels ...string) Option {
	return option(func(o *commonOptions) {
		o.labels = append(o.labels, labels...)
	})
}

// WithLabelFunc configures a function that computes additional labels
// based on analyzer diagnostics and/or CI findings. The returned labels
// are merged with the static labels configured via WithLabels.
//
// For NewPR: on the first pass (analyzer runs), diagnostics is populated and
// findings contains unfixed diagnostics converted to findings; on iteration
// passes (PR has CI failures), diagnostics is nil and findings contains the
// session's CI/review findings.
//
// For NewIssues: the function is called once per path reconcile with the
// diagnostics the producer reported (nil for producers without
// Diagnostic-shaped findings) and nil findings, and its labels apply to
// every issue in the path's desired set — making it the policy hook for
// deciding per repo/path whether to arm a downstream remediation trigger.
// Note that issue labels are applied when an issue is created or when its
// embedded data changes; issuemanager does not relabel otherwise-unchanged
// issues and never removes labels it applied earlier, so a policy flip only
// affects issues created (or updated) after it.
func WithLabelFunc(fn func(context.Context, *githubreconciler.Resource, []Diagnostic, []callbacks.Finding) []string) Option {
	return option(func(o *commonOptions) {
		o.labelFn = fn
	})
}

// WithSyntheticPaths declares that the reconciler's resource paths are
// workqueue keys rather than files on the default branch: for example a
// per-finding branch suffix that the analyzer maps back to the file it
// covers, chosen so pull request events re-queue the same key (see
// githubreconciler.BranchSuffixToPath). A path that names no file in the
// leased worktree is then analyzed like any other instead of being taken for
// a removed file, which would complete the key and close the pull request or
// issues opened for it. The analyzer owns the removed-file outcome for such a
// reconciler: report no diagnostics to close. Off by default, so reconcilers
// whose paths are real files keep the missing-path short-circuit.
func WithSyntheticPaths() Option {
	return option(func(o *commonOptions) {
		o.syntheticPaths = true
	})
}

// WithBaseRevalidation makes the reconciler re-run the analyzer against the
// base branch before iterating on a PR with CI findings, closing PRs whose
// update has already landed and refreshing PRs superseded by a newer version
// with the newest update (see needsRefresh). When the analyzer fixes every
// diagnostic on the base branch, its edits change the same files to the same
// content as the PR's oldest commit, and the PR's tip still has that content,
// a refresh would push that commit again and drop the fix-up commits on top
// of it, so the PR keeps iterating. The analyzer can tell the base-branch run
// apart with IsBaseRevalidation. Off by default to avoid the extra analyzer
// runs for reconcilers that do not need it.
func WithBaseRevalidation() PROption {
	return prOption(func(o *prOptions) {
		o.baseRevalidation = true
	})
}

// defaultUnknownMergeabilityRequeueAfter is how long a PR whose mergeability
// GitHub has not yet computed waits before being re-checked, unless overridden
// with WithRequeueOnUnknownMergeability.
const defaultUnknownMergeabilityRequeueAfter = 30 * time.Second

// WithRequeueOnUnknownMergeability sets how long to wait before re-checking a PR
// whose mergeability GitHub has not yet computed when there is nothing else to
// act on (no findings, no pending checks). The default is 30 seconds. A
// non-positive delay disables the requeue, so the PR is reset from the default
// branch instead.
func WithRequeueOnUnknownMergeability(after time.Duration) PROption {
	return prOption(func(o *prOptions) {
		o.unknownMergeabilityRequeueAfter = after
	})
}

// WithCloseMessage overrides the comment posted on issues that are closed
// because their findings are no longer reported.
func WithCloseMessage(msg string) IssuesOption {
	return issuesOption(func(o *issuesOptions) {
		o.closeMessage = msg
	})
}

// WithGrouping overrides how the analyzer's diagnostics are grouped into
// issues. The default is GroupByRule.
func WithGrouping(g Grouping) IssuesOption {
	return issuesOption(func(o *issuesOptions) {
		o.grouping = g
	})
}

// WithGiveUpComment surfaces an agent's deliberate no-op on the PR. When the
// agent runs but makes no file changes and its result implements
// changemanager.Explainer with a non-empty explanation, the reconciler upserts
// a single comment (identified by marker) whose body is render(explanation).
// Repeated identical give-ups rewrite nothing, and the comment is cleared when
// the PR recovers. Off by default: reconcilers that do not set this keep the
// silent no-change behavior.
func WithGiveUpComment(marker string, render func(explanation string) string) PROption {
	return prOption(func(o *prOptions) {
		o.giveUp = &changemanager.GiveUpComment{Marker: marker, Render: render}
	})
}

// commentAckWindow is how far back a comment can have been created and still
// get a 👀 from WithHumanCommentAck.
const commentAckWindow = 24 * time.Hour

// WithHumanCommentAck puts a 👀 on comments that people leave on a pull request
// this reconciler owns, so they can see the bot has noticed. It covers
// conversation comments and inline review comments, and only comments from
// people with a trusted association (see changemanager.TrustedAuthorAssociation)
// left within the last 24 hours. A conversation comment also has to come after
// the head commit, the same cutoff changemanager.WithConversationComments uses;
// an inline comment has no such cutoff, but one in a resolved thread gets none.
// It skips comments that mention someone other than the bot, and pull requests
// a person has taken over (they have the skip label or an assignee). A
// conversation comment left while a run is in progress can end up older than
// the commit that run pushes, so it is never acked. Off by default.
func WithHumanCommentAck() PROption {
	return prOption(func(o *prOptions) {
		o.ackComments = true
	})
}

// WithResourceLabels configures a function that computes labels from the
// resource alone, such as a canary label for a hashed share of paths. The
// labels join the static labels configured via WithLabels and converge the
// same way: a pull request that already exists gets a missing one added
// directly, without the refresh that a missing WithLabelFunc label triggers,
// which reruns the agent.
func WithResourceLabels(fn func(*githubreconciler.Resource) []string) Option {
	return option(func(o *commonOptions) {
		o.resourceLabelFn = fn
	})
}
