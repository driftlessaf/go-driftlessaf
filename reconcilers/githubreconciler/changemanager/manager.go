/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/graphqlclient"
	internaltemplate "chainguard.dev/driftlessaf/reconcilers/githubreconciler/internal/template"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-github/v88/github"
	"github.com/shurcooL/githubv4"
)

// Option configures a CM (ChangeManager).
type Option[T any] func(*CM[T])

// WithOwner overrides the GitHub owner (org or user) from the resource.
// When set, all PR operations will use this owner instead of the resource's owner.
func WithOwner[T any](owner string) Option[T] {
	return func(cm *CM[T]) {
		cm.owner = owner
	}
}

// WithRepo overrides the GitHub repository from the resource.
// When set, all PR operations will use this repo instead of the resource's repo.
func WithRepo[T any](repo string) Option[T] {
	return func(cm *CM[T]) {
		cm.repo = repo
	}
}

// WithFindingsIteration configures the change manager to treat CI findings
// as requiring a refresh. Use this for bots that can iterate on CI failures
// (e.g. via an AI agent). Without this option, CI findings are ignored by
// needsRefresh and Upsert will not re-invoke makeChanges.
func WithFindingsIteration[T any]() Option[T] {
	return func(cm *CM[T]) {
		cm.handlesFindings = true
	}
}

// WithCompleteReviewBodies requires a complete review-body listing, up to 1,000
// reviews, before opening a session. Pagination errors or larger histories fail
// the session. Without it, only the newest 100 reviews are collected.
func WithCompleteReviewBodies[T any]() Option[T] {
	return func(cm *CM[T]) {
		cm.completeReviewBodies = true
	}
}

// WithFindingReplies lets the fixer post a reply in a review thread, e.g. a
// short disposition before resolving one or a refutation when leaving one open.
// Off by default: the reply tool is registered only for a bot whose prompt
// directs it to use one, so a consumer that never mentions replies does not
// carry the capability. When enabled, reply bodies are sanitized before they
// reach GitHub (see sanitizeReplyBody): a body that begins with an @mention line
// carries a reviewer command, an embedded image or off-site link is untrusted
// content, and a secret-shaped string must never be echoed back onto a PR. The
// cleaning is a backstop, not a secret scanner: it catches known token formats
// only, so a bot that enables replies should not give its fixer access to
// secrets.
func WithFindingReplies[T any]() Option[T] {
	return func(cm *CM[T]) {
		cm.findingReplies = true
	}
}

// WithReviewBodyReplies lets the fixer answer a review-body finding with a
// linked PR comment, including when it changes no code. It enables finding
// replies and reads conversation comments to avoid answering the same review
// text again. Review bodies cannot be resolved; reassessment remains with the
// reviewer. Other consumers retain thread-only replies unless they opt in.
// Deduplication answers each review text once; consumers must separately bound
// any agent loop that these replies trigger.
// Hitting the reply-history limit disables body replies without hiding feedback
// or preventing other findings from being repaired.
func WithReviewBodyReplies[T any]() Option[T] {
	return func(cm *CM[T]) {
		cm.findingReplies = true
		cm.reviewBodyReplies = true
	}
}

// WithCombinedFindingResolution lets resolve_finding carry a disposition reply.
// It requires WithFindingReplies. Enable it only when the consumer's prompt,
// callback wrappers and eval fixtures support the combined operation; otherwise
// reply and resolution keep their separate tool calls.
func WithCombinedFindingResolution[T any]() Option[T] {
	return func(cm *CM[T]) {
		cm.combinedFindingResolution = true
	}
}

// WithFullReviewBodyLogs lets finding log reads return the complete text of a
// review body or thread comment that was truncated in its displayed finding.
// Off by default so existing callers keep the finding preview as their logs.
func WithFullReviewBodyLogs[T any]() Option[T] {
	return func(cm *CM[T]) {
		cm.fullReviewBodyLogs = true
	}
}

// WithConversationComments makes a session read the comments people leave in the
// pull request's conversation, not just review threads and review bodies. Each
// comment from a trusted author (see authorTrusted) that was left after the head
// commit and that the bot has not yet replied to becomes a finding. Like a
// review body, a comment left before the head commit already had its chance, so
// a new commit clears it, and old comments do not turn into findings when a bot
// that already has pull requests turns this on. A comment that mentions someone
// other than the bot is skipped, since it is meant for that person. The
// comments are read even on a pull request with the skip label or an assignee;
// the caller's ShouldSkip decides whether a person took over, and the caller
// must check it before acting on findings. A comment left while a run is in
// progress can end up older than the commit that run pushes, so it is never
// read.
//
// It also enables replies (WithFindingReplies), since a comment is marked
// handled only by the bot's reply. The fixer answers a comment with a new
// comment that links the one it answers. The reply is posted whether or not the
// run committed a change, so a question gets an answer, but a run that fails
// drops it with the other queued thread actions, so the comment is offered
// again on the next run. Off by default, and when off the pull request query is
// unchanged.
func WithConversationComments[T any]() Option[T] {
	return func(cm *CM[T]) {
		cm.conversationComments = true
		cm.findingReplies = true
	}
}

// WithMaxCommits sets the commit budget allowed on a PR before the session
// reports StateMaxCommits. Each commit triggers a CI run, so this limits how
// many times the bot can iterate on a PR. A value of 0 (default) means no
// limit. WithMergeCommitsExcludedFromBudget can narrow which commits count.
func WithMaxCommits[T any](n int) Option[T] {
	return func(cm *CM[T]) {
		cm.maxCommits = n
	}
}

// WithMergeCommitsExcludedFromBudget makes merge commits count as zero toward
// WithMaxCommits. NewSession lists the pull request's commits when this option
// is enabled; reconcilers that do not opt in keep the existing query load and
// count every commit. It cannot be combined with WithDynamicCommitBudget
// because existing persisted baselines count all commits.
func WithMergeCommitsExcludedFromBudget[T any]() Option[T] {
	return func(cm *CM[T]) {
		cm.excludeMergeCommitsFromBudget = true
	}
}

// WithDynamicCommitBudget measures the turn limit against commits since the last
// Session.ResetCommitBudget rather than the PR's total commit count. The baseline
// is persisted in the PR body, so resetting it grants a fresh WithMaxCommits-sized
// budget on the existing PR. Off by default.
func WithDynamicCommitBudget[T any]() Option[T] {
	return func(cm *CM[T]) {
		cm.dynamicCommitBudget = true
	}
}

// defaultMaxBudgetResets bounds how many times Session.ResetCommitBudget renews a
// PR's commit budget when WithMaxBudgetResets is not set. It caps total commits
// at roughly (defaultMaxBudgetResets+1) * WithMaxCommits even when a review
// thread the bot cannot satisfy stays open.
const defaultMaxBudgetResets = 3

// WithMaxBudgetResets caps how many times Session.ResetCommitBudget renews a
// PR's commit budget (see WithDynamicCommitBudget). Once the cap is reached the
// budget stops renewing, so an unresolved review thread cannot extend the turn
// limit without bound. A value <= 0 keeps the default of 3. Operators typically
// wire this from an environment variable, alongside WithMaxCommits.
//
// The cap is enforced against an effective reset count that does not trust the
// PR body alone. The stored count is combined with a lower bound the commit
// history implies: with WithMaxCommits set to N, each budget admits at most N
// commits, so a PR with C commits has already consumed at least
// floor((C-1)/N) resets. The larger of the two governs, so lowering the stored
// count in the body can never unlock more than one budget beyond what the
// commits already prove, and adding commits only tightens the bound.
func WithMaxBudgetResets[T any](n int) Option[T] {
	return func(cm *CM[T]) {
		cm.maxBudgetResets = n
	}
}

// WithTraceDashboard sets the base URL of the agent-traces dashboard (e.g.
// "https://host/agent-traces/"). When set, the Trace-ID footer appended to PR
// bodies links the trace ID to the dashboard's trace view ("?trace=<id>") and,
// when the reconcile's agenttrace.ExecutionContext carries a reconciler key,
// adds a second link listing every agent run for this PR ("?reconcile=<key>").
// Query parameters already present on the base URL (e.g. "?env=staging") are
// preserved. Unset (default) keeps the plain-text Trace-ID footer.
func WithTraceDashboard[T any](baseURL string) Option[T] {
	return func(cm *CM[T]) {
		cm.traceDashboardURL = baseURL
	}
}

// metadata is changemanager state persisted in the PR body alongside the
// caller's data (see embeddedData).
type metadata struct {
	// CommitBudgetBaseline is the total commit count at the last
	// ResetCommitBudget call; see WithDynamicCommitBudget.
	CommitBudgetBaseline int `json:"commit_budget_baseline"`

	// BudgetResetCount counts how many times ResetCommitBudget has renewed the
	// commit budget on this PR. ResetCommitBudget stops renewing once it reaches
	// the configured cap (WithMaxBudgetResets), bounding total commits even when
	// a review thread stays open. omitempty keeps older bodies parseable and
	// byte-identical when no reset has happened.
	BudgetResetCount int `json:"budget_reset_count,omitempty"`

	// ReasoningLog accumulates one agent-reasoning entry per commit the bot
	// created, oldest first; see Session.AppendReasoning. omitempty keeps
	// bodies embedded before the log existed parseable and byte-identical
	// when no entries exist.
	ReasoningLog []ReasoningEntry `json:"reasoning_log,omitempty"`

	// Headline is the caller's PR headline, carried across body regenerations
	// so a title can name the whole change while later commits fix up parts of
	// it; see Session.SetHeadline. omitempty keeps bodies embedded before the
	// field existed parseable and byte-identical when no headline is set.
	Headline string `json:"headline,omitempty"`

	// VariantSummary is the caller's summary of the change for the PR body,
	// carried across body regenerations like Headline so a note the first run
	// wrote (a refused directive, say) survives the fix-up runs that stack on
	// its branch; see Session.SetVariantSummary. omitempty keeps bodies
	// embedded before the field existed parseable and byte-identical when no
	// summary is set.
	VariantSummary string `json:"variant_summary,omitempty"`

	// DraftNote is the note a run that stopped early published the pull
	// request with (see Session.PublishAsDraft). Later runs keep it in the
	// body while the pull request stays a draft, so a draft whose change is
	// partial goes on saying so after the bot iterates on it.
	DraftNote string `json:"draft_note,omitempty"`

	// OutOfScope holds accepted decisions that an automated review finding
	// asks for a change outside the issue's constraints; see
	// Session.SetOutOfScopeRecords. omitempty keeps older bodies parseable
	// and byte-identical when none exist.
	OutOfScope []OutOfScopeRecord `json:"out_of_scope,omitempty"`
}

// ReasoningEntry is one iteration's agent-reasoning record, keyed by the
// headline of the commit that iteration produced. Entries are persisted in
// the PR body (see metadata) so per-commit reasoning survives body
// regenerations across iterations, letting callers render one reasoning
// block per commit rather than only the latest run's.
type ReasoningEntry struct {
	// CommitHeadline is the first line of the message of the commit this
	// reasoning explains.
	CommitHeadline string `json:"commit_headline"`
	// Summary is the truncated reasoning summary for the run that produced
	// the commit.
	Summary string `json:"summary"`
}

// embeddedData is the single JSON block changemanager stores in a PR body,
// wrapping the caller's data with changemanager's own metadata.
type embeddedData[T any] struct {
	Data T        `json:"data"`
	Meta metadata `json:"meta"`
}

// UnmarshalJSON also accepts the legacy block format, where the caller's data
// was embedded bare rather than wrapped — without this, bodies of pre-existing
// PRs would silently decode as zero-value Data.
func (e *embeddedData[T]) UnmarshalJSON(b []byte) error {
	var probe struct {
		Data json.RawMessage `json:"data"`
		Meta metadata        `json:"meta"`
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return err
	}
	if probe.Data == nil {
		return json.Unmarshal(b, &e.Data)
	}
	e.Meta = probe.Meta
	return json.Unmarshal(probe.Data, &e.Data)
}

// WithCloseOnEmptyDiff controls whether Upsert closes the PR when the branch
// has no net diff against base. Default true.
func WithCloseOnEmptyDiff[T any](close bool) Option[T] {
	return func(cm *CM[T]) {
		cm.closeOnEmptyDiff = close
	}
}

// WithDeleteBranchOnClose controls whether CloseAnyOutstanding deletes the
// closed PR's head branch. Default true.
func WithDeleteBranchOnClose[T any](del bool) Option[T] {
	return func(cm *CM[T]) {
		cm.deleteBranchOnClose = del
	}
}

// WithClosedLabel makes CloseAnyOutstanding put ClosedLabel on a PR before it
// closes it, so a reader of a closed PR can tell a close this bot made from a
// close by a person or another automation. A failed close that leaves the PR
// open takes the label off again, best effort, and so does the next session
// that finds an open PR with the label, which covers a PR a person reopened.
// Off by default.
func WithClosedLabel[T any]() Option[T] {
	return func(cm *CM[T]) {
		cm.addClosedLabel = true
	}
}

// WithTrustedReviewAuthors extends the trusted set with GitHub login names
// whose review comments and review bodies are consumed regardless of author
// association. A comment or review is trusted when its association is one of
// OWNER, MEMBER, COLLABORATOR OR its author is a bot named in this allowlist.
// Use it for GitHub App reviewers whose association is NONE, e.g.
// "some-reviewer[bot]".
//
// The allowlist matches only a bot actor: a GitHub App (__typename "Bot") or a
// login carrying the reserved "[bot]" suffix. A human User account is never
// matched against the allowlist, even when its login equals an entry, so a user
// named like an allowlisted App cannot borrow its trust. A bot may be named in
// either form, "some-reviewer" or "some-reviewer[bot]", and matches whether the
// author arrives suffixed (the REST shape) or bare with __typename "Bot" (the
// GraphQL shape GitHub returns for an App). The default (empty allowlist) keeps
// association-only filtering. Repeated calls add to the set.
func WithTrustedReviewAuthors[T any](logins ...string) Option[T] {
	return func(cm *CM[T]) {
		if len(logins) == 0 {
			return
		}
		if cm.trustedReviewAuthors == nil {
			cm.trustedReviewAuthors = make(map[string]struct{}, len(logins))
		}
		for _, l := range logins {
			if l != "" {
				cm.trustedReviewAuthors[l] = struct{}{}
			}
		}
	}
}

// WithManagedLabels declares the set of labels this reconciler owns. On an
// update, any managed label present on the PR but absent from the desired
// labels passed to Upsert is removed, while labels added by humans or other
// bots are preserved. Use this for labels the reconciler toggles on and off
// based on the current state (e.g. a "manual review needed" label applied
// only when a diff requires it). Labels not listed here are never removed.
// Labels exceeding GitHub's limit use the same normalized name as Upsert.
// Repeated calls add to the set.
func WithManagedLabels[T any](labels ...string) Option[T] {
	return func(cm *CM[T]) {
		for _, l := range normalizeLabels(labels) {
			if !slices.Contains(cm.managedLabels, l) {
				cm.managedLabels = append(cm.managedLabels, l)
			}
		}
	}
}

// WithIgnoredChecks names check runs the reconciler cannot act on. A run with
// one of these names never becomes a finding or a pending check, whatever its
// status or conclusion, so it cannot trigger an iteration or hold the PR as
// pending. Use it for checks that gate something other than CI, such as an
// auto-merge eligibility verdict, or that fail for reasons no commit can fix.
// Repeated calls add to the set.
//
// Runs match by name alone, and any GitHub App can create a run with a listed
// name. Ignoring a run only stops the reconciler acting on it, so name a check
// here only if nothing else relies on the reconciler to act on that check.
func WithIgnoredChecks[T any](names ...string) Option[T] {
	return func(cm *CM[T]) {
		if cm.ignoredChecks == nil {
			cm.ignoredChecks = make(map[string]struct{}, len(names))
		}
		for _, n := range names {
			cm.ignoredChecks[n] = struct{}{}
		}
	}
}

// WithApprovalGatedChecks names check runs that wait on a human approval, not
// on CI. A run with one of these names that has not completed is not a pending
// check, so it does not hold the PR as pending while it waits. Unlike
// WithIgnoredChecks, a run that concludes FAILURE is still a finding, and a
// name in both sets is ignored. Repeated calls add to the set.
//
// Runs match by name alone, and any GitHub App can create a run with a listed
// name. Naming a check here only stops its incomplete runs holding the PR as
// pending, so name a check only if nothing else relies on that.
func WithApprovalGatedChecks[T any](names ...string) Option[T] {
	return func(cm *CM[T]) {
		if cm.approvalGatedChecks == nil {
			cm.approvalGatedChecks = make(map[string]struct{}, len(names))
		}
		for _, n := range names {
			cm.approvalGatedChecks[n] = struct{}{}
		}
	}
}

// WithCheckSuites reads check runs through the head commit's check suites
// rather than its statusCheckRollup. The rollup also carries commit statuses, so
// reading it requires the statuses permission on top of checks, though only
// check runs are consumed; with this option the token needs checks but not
// statuses. Enable it once the reconciler's GitHub App has checks: read, since
// without it every session fails rather than seeing no checks.
//
// appIDs, when given, limits the suites read to those created by the named
// GitHub Apps (e.g. 15368 for GitHub Actions), so another app's checks cannot
// trigger an iteration or hold the PR as pending. Each app beyond the first
// costs one more GraphQL request per session, and the session query bills 2
// GraphQL points rather than the rollup's 1 regardless of appIDs, because
// checkSuites(100) x checkRuns(100) is priced on page size.
func WithCheckSuites[T any](appIDs ...int64) Option[T] {
	return func(cm *CM[T]) {
		cm.checkSuites = true
		cm.checkApps = nil
		for _, id := range appIDs {
			if !slices.Contains(cm.checkApps, id) {
				cm.checkApps = append(cm.checkApps, id)
			}
		}
	}
}

// CM manages the lifecycle of GitHub Pull Requests for a specific identity.
// It uses Go templates to generate PR titles and bodies from generic data of type T.
type CM[T any] struct {
	identity                      string
	titleTemplate                 *template.Template
	bodyTemplate                  *template.Template
	templateExecutor              *internaltemplate.Template[embeddedData[T]]
	owner                         string
	repo                          string
	handlesFindings               bool
	completeReviewBodies          bool
	findingReplies                bool
	reviewBodyReplies             bool
	combinedFindingResolution     bool
	reviewerCompletion            *reviewerCompletion
	maxCommits                    int
	excludeMergeCommitsFromBudget bool
	dynamicCommitBudget           bool
	maxBudgetResets               int
	closeOnEmptyDiff              bool
	deleteBranchOnClose           bool
	addClosedLabel                bool
	managedLabels                 []string
	traceDashboardURL             string
	// trustedReviewAuthors are GitHub login names trusted regardless of
	// author association; see WithTrustedReviewAuthors.
	trustedReviewAuthors map[string]struct{}
	// checkProviders handle CI check findings, the first match winning; see
	// WithCheckProviders.
	checkProviders []CheckProvider
	// ignoredChecks are check run names excluded from findings and pending
	// checks; see WithIgnoredChecks.
	ignoredChecks map[string]struct{}
	// approvalGatedChecks are check run names that are not pending checks
	// while incomplete; see WithApprovalGatedChecks.
	approvalGatedChecks map[string]struct{}
	// checkSuites reads checks through check suites rather than the rollup,
	// limited to the suites of checkApps when non-empty; see WithCheckSuites.
	checkSuites bool
	checkApps   []int64
	// conversationComments makes sessions read comments in the pull request's
	// conversation as findings; see WithConversationComments.
	conversationComments bool
	// fullReviewBodyLogs serves truncated review text through GetLogs only when
	// a caller explicitly opts in.
	fullReviewBodyLogs bool
}

// GraphQL types for querying check runs
type gqlCheckRunNode struct {
	DatabaseId int64
	Name       string
	Status     string
	Conclusion string
	DetailsUrl string
	ExternalId string
	Title      string
	Summary    string
	Text       string
}

type gqlCheckRunsConnection struct {
	PageInfo struct {
		HasNextPage bool
		EndCursor   string
	}
	Nodes []gqlCheckRunNode
}

// gqlCheckSuiteNode is one check suite of the head commit with its latest
// check runs; superseded attempts of a rerun check are excluded so they cannot
// resurface as findings.
type gqlCheckSuiteNode struct {
	Id        string
	CheckRuns gqlCheckRunsConnection `graphql:"checkRuns(first: 100, filterBy: {checkType: LATEST})"`
}

// gqlCheckSuitesConnection is a commit's checkSuites connection; see
// WithCheckSuites.
type gqlCheckSuitesConnection struct {
	PageInfo struct {
		HasNextPage bool
		EndCursor   string
	}
	Nodes []gqlCheckSuiteNode
}

// gqlStatusCheckRollupContext is one node of a commit's statusCheckRollup.contexts
// union connection. Only CheckRun contexts are consumed; StatusContext (legacy
// commit statuses) are ignored.
//
// The flat rollup bills 1 GraphQL point where checkSuites(100) x checkRuns(100)
// bills 2, but requires the statuses permission; see WithCheckSuites.
type gqlStatusCheckRollupContext struct {
	Typename string          `graphql:"__typename"`
	CheckRun gqlCheckRunNode `graphql:"... on CheckRun"`
}

type gqlRollupContextsConnection struct {
	PageInfo struct {
		HasNextPage bool
		EndCursor   string
	}
	Nodes []gqlStatusCheckRollupContext
}

// pendingCheckStatuses is the set of CheckRun status values (uppercase GraphQL
// enums) that count as "not yet complete".
var pendingCheckStatuses = map[string]struct{}{
	"QUEUED":      {},
	"IN_PROGRESS": {},
	"WAITING":     {},
	"PENDING":     {},
	"REQUESTED":   {},
}

// GraphQL types for querying review threads
type gqlThreadComment struct {
	Author            gqlActor
	AuthorAssociation string
	Body              string
	Url               string
	Commit            struct{ Oid string }
	PullRequestReview struct{ DatabaseId int64 }
	CreatedAt         string
	// ViewerDidAuthor reports whether the authenticated token (this bot's
	// installation) wrote the comment, so a thread the bot answered can be told
	// apart from one still awaiting it without knowing the bot's login string.
	ViewerDidAuthor bool `graphql:"viewerDidAuthor"`
}

// gqlActor selects a comment or review author's login and its GraphQL type.
// GitHub reports a GitHub App author two ways: the REST API appends a "[bot]"
// suffix to the login, while GraphQL drops the suffix and reports the type as
// "Bot" instead (Typename). Both are needed to match an App reviewer against
// an allowlist regardless of which API surfaced the author.
type gqlActor struct {
	Login    string
	Typename string `graphql:"__typename"`
}

type gqlReviewThread struct {
	Id         string
	IsResolved bool
	IsOutdated bool
	Path       string
	Line       int
	Comments   struct {
		Nodes    []gqlThreadComment
		PageInfo struct{ HasNextPage bool }
	} `graphql:"comments(first: 100)"`
}

type gqlReviewThreadsConnection struct {
	PageInfo struct {
		HasNextPage bool
		EndCursor   string
	}
	Nodes []gqlReviewThread
}

// GraphQL types for querying review bodies (top-level review text only)
type gqlReviewBodyNode struct {
	DatabaseId        int64
	Author            gqlActor
	AuthorAssociation string
	State             string
	Body              string
	Url               string
	SubmittedAt       string
	Commit            struct{ Oid string }
	Comments          struct{ TotalCount int }
}

type gqlReviewBodiesConnection struct {
	PageInfo struct {
		HasPreviousPage bool
		StartCursor     string
	}
	Nodes []gqlReviewBodyNode
}

// trustedAuthorAssociations defines which author associations we trust for reviews.
var trustedAuthorAssociations = map[string]struct{}{
	"OWNER":        {},
	"MEMBER":       {},
	"COLLABORATOR": {},
}

// TrustedAuthorAssociation reports whether a comment author's association (as
// GitHub reports it, for example "OWNER") is one a bot acts on: the same
// associations whose review comments become findings.
func TrustedAuthorAssociation(association string) bool {
	_, ok := trustedAuthorAssociations[association]
	return ok
}

// TrustedAuthor reports whether a bot acts on content from an author: one with
// a trusted association (see TrustedAuthorAssociation), or a bot named in
// trustedLogins, matched as for WithTrustedReviewAuthors. typename is the
// author's type as GitHub reports it ("Bot" for a GitHub App).
func TrustedAuthor(association, login, typename string, trustedLogins map[string]struct{}) bool {
	return authorTrusted(association, login, typename, trustedLogins)
}

// botLoginSuffix is the "[bot]" login suffix GitHub appends to a GitHub App's
// login in REST responses. GraphQL drops the suffix and reports the actor's
// __typename as "Bot" instead. Normalizing across the two shapes lets an
// allowlist entry match an App reviewer regardless of which API surfaced it.
const botLoginSuffix = "[bot]"

// authorTrusted reports whether a comment or review is trusted. Trust comes
// from one of two sources: the author's association is in
// trustedAuthorAssociations, or the author is a bot named in trustedAuthors (see
// WithTrustedReviewAuthors). typename is the author's GraphQL __typename ("Bot"
// for a GitHub App).
//
// The allowlist matches only a bot actor: a GitHub App (typename "Bot") or a
// login carrying the reserved "[bot]" suffix. A human User account is never
// matched against the allowlist, even when its login equals an allowlist entry,
// so a user named like an allowlisted App cannot borrow its trust; human trust
// comes only from association. An allowlist entry may name a bot in either form,
// "some-reviewer" or "some-reviewer[bot]", and matches whether the author
// arrives bare with typename "Bot" (GraphQL shape) or suffixed (REST shape). A
// nil or empty trustedAuthors leaves association-only filtering.
func authorTrusted(association, login, typename string, trustedAuthors map[string]struct{}) bool {
	if _, ok := trustedAuthorAssociations[association]; ok {
		return true
	}
	// Beyond association, only a bot actor can be trusted via the allowlist.
	// GitHub reserves the "[bot]" suffix to Apps, so either the GraphQL type or
	// the suffix identifies a bot; a human User matches neither.
	if typename != "Bot" && !strings.HasSuffix(login, botLoginSuffix) {
		return false
	}
	// Match either author shape against either allowlist form: bare "reviewer"
	// or suffixed "reviewer[bot]".
	if _, ok := trustedAuthors[login]; ok {
		return true
	}
	// A GitHub App author arrives bare with typename "Bot" from GraphQL; the
	// allowlist may carry the suffixed "[bot]" form.
	if typename == "Bot" {
		if _, ok := trustedAuthors[login+botLoginSuffix]; ok {
			return true
		}
	}
	// A suffixed author (REST shape) may match a bare allowlist entry.
	if base, ok := strings.CutSuffix(login, botLoginSuffix); ok {
		if _, ok := trustedAuthors[base]; ok {
			return true
		}
	}
	return false
}

// displayReviewAuthor renders an author's login for model-facing finding
// details. A GitHub App author arrives bare with typename "Bot" from GraphQL,
// but the fixer prompt recognizes an automated reviewer by the "[bot]" suffix,
// so the suffix is restored here. A login already carrying the suffix, or a
// non-Bot author, is returned unchanged.
func displayReviewAuthor(login, typename string) string {
	if typename == "Bot" && !strings.HasSuffix(login, botLoginSuffix) {
		return login + botLoginSuffix
	}
	return login
}

// logUntrustedSkip records a dropped comment or review from an untrusted
// author. When the operator configured an allowlist, the drop is logged at Info
// so the operator can see which authors were filtered; otherwise it stays at
// Debug.
func logUntrustedSkip(ctx context.Context, trustedAuthors map[string]struct{}, format string, args ...any) {
	if len(trustedAuthors) > 0 {
		clog.InfoContextf(ctx, format, args...)
		return
	}
	clog.DebugContextf(ctx, format, args...)
}

// New creates a new CM with the given identity and templates.
// The templates are executed with data of type T when creating or updating PRs.
// Returns an error if titleTemplate or bodyTemplate is nil.
func New[T any](identity string, titleTemplate *template.Template, bodyTemplate *template.Template, opts ...Option[T]) (*CM[T], error) {
	if titleTemplate == nil {
		return nil, errors.New("titleTemplate cannot be nil")
	}
	if bodyTemplate == nil {
		return nil, errors.New("bodyTemplate cannot be nil")
	}

	templateExecutor, err := internaltemplate.New[embeddedData[T]](identity, "-pr-data", "PR")
	if err != nil {
		return nil, fmt.Errorf("creating template executor: %w", err)
	}

	cm := &CM[T]{
		identity:            identity,
		titleTemplate:       titleTemplate,
		bodyTemplate:        bodyTemplate,
		templateExecutor:    templateExecutor,
		closeOnEmptyDiff:    true,
		deleteBranchOnClose: true,
	}

	for _, opt := range opts {
		opt(cm)
	}
	if cm.excludeMergeCommitsFromBudget && cm.dynamicCommitBudget {
		return nil, errors.New("WithMergeCommitsExcludedFromBudget cannot be combined with WithDynamicCommitBudget")
	}
	// After the options, so configured providers are tried first.
	cm.checkProviders = append(cm.checkProviders, githubActions{})

	return cm, nil
}

// ClosedLabel returns the label WithClosedLabel puts on a PR this identity
// closes. It needs no session, so a reader of an already closed PR, which
// NewSession no longer finds, can still match it.
func (cm *CM[T]) ClosedLabel() string {
	return NormalizeLabel(cm.identity + closedLabelSuffix)
}

// Extract returns the embedded data from a PR body. Use when you have the
// body bytes (e.g. from go-github's PullRequests.Get) but no Session — for
// example, when an out-of-band trigger (PR webhook, CI status event) hands
// you a PR URL and you need to recover the originating reconciliation key.
// Additive helper: existing Session.Extract callers are unaffected.
func (cm *CM[T]) Extract(body string) (*T, error) {
	ed, err := cm.templateExecutor.Extract(body)
	if err != nil {
		return nil, err
	}
	return &ed.Data, nil
}

// render executes tmpl with the caller's *T. templateExecutor is typed on the
// embeddedData[T] wrapper, so it can't render the caller's templates directly.
func (cm *CM[T]) render(tmpl *template.Template, data *T) (string, error) {
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("executing template: %w", err)
	}
	return buf.String(), nil
}

// SessionOption customizes a single NewSession call without affecting the
// CM's other sessions.
type SessionOption func(*sessionConfig)

type sessionConfig struct {
	branchPrefix string
	skipChecks   bool
}

// WithoutGlobalStatus omits global CI status fetching for callers that do not use them.
// This is useful for integrations that do not need or want to see data from other applications.
// PR metadata and review findings remain available.
// CI failures do not trigger WithFindingsIteration; HasPendingChecks returns false
// without establishing that CI passed.
func WithoutGlobalStatus() SessionOption {
	return func(sc *sessionConfig) { sc.skipChecks = true }
}

// WithBranchPrefix overrides the CM identity as the head-branch prefix for
// this session only. Downstream systems that subscribe to PR events by
// head-branch prefix (e.g. an approver watching "doc-driven/") use this to
// route a subset of a bot's PRs without renaming every branch the bot
// manages. The prefix replaces the identity in branch construction only;
// the identity is still used for PR-body markers and templates.
//
// Note that an open PR created under a different prefix will not be found
// by a session using this one — the session queries PRs by head branch — so
// changing the prefix for an in-flight resource orphans its existing PR.
func WithBranchPrefix(prefix string) SessionOption {
	return func(sc *sessionConfig) {
		sc.branchPrefix = prefix
	}
}

// branchNameFor constructs the head-branch name and base ref for a resource:
// Path resources get {prefix}/{path-suffix} on the resource's ref, Issue
// resources get {prefix}/issue-{number} on main.
func branchNameFor(prefix string, res *githubreconciler.Resource) (branchName, ref string, err error) {
	switch res.Type {
	case githubreconciler.ResourceTypePath:
		return prefix + "/" + githubreconciler.PathToBranchSuffix(res.Path), res.Ref, nil
	case githubreconciler.ResourceTypeIssue:
		return prefix + "/issue-" + strconv.Itoa(res.Number), "main", nil // Issues don't have a ref, default to main
	default:
		return "", "", fmt.Errorf("change manager only supports Path and Issue resources, got: %v", res.Type)
	}
}

// NewSession creates a new Session for the given resource.
// It supports Path and Issue resources, constructing branch names as:
// - Path resources: {identity}/{path}
// - Issue resources: {identity}/issue-{number}
//
// NewSession uses a GraphQL query to fetch PR info and check runs in a single
// request, with pagination for repos with many checks. Check runs are read
// through the head commit's statusCheckRollup, which needs the checks and
// statuses permissions, unless WithCheckSuites is set.
func (cm *CM[T]) NewSession(
	ctx context.Context,
	client *github.Client,
	res *githubreconciler.Resource,
	opts ...SessionOption,
) (*Session[T], error) {
	sc := sessionConfig{branchPrefix: cm.identity}
	for _, opt := range opts {
		opt(&sc)
	}

	// Determine which owner/repo to use
	owner := res.Owner
	repo := res.Repo
	if cm.owner != "" {
		owner = cm.owner
	}
	if cm.repo != "" {
		repo = cm.repo
	}

	// Construct branch name and ref based on resource type
	branchName, ref, err := branchNameFor(sc.branchPrefix, res)
	if err != nil {
		return nil, err
	}

	// Use GraphQL to fetch PR + check runs in a single query
	gqlClient := graphqlclient.NewGraphQLClient(client)

	var (
		prNumber      int
		prURL         string
		prBody        string
		prHeadSHA     string
		prMergeable   *bool
		prDraft       bool
		prLabels      []string
		prAssignees   []string
		commitCount   int
		budgetCommits int
		findings      []callbacks.Finding
		pendingChecks []string
		meta          metadata

		awaitingReviewThreads map[string]struct{}
		reviewerOwnedThreads  map[string]struct{}
		conversationByID      map[string]gqlConversationComment
		reviewBodyByID        map[string]gqlReviewBodyNode
		reviewBodies          *reviewBodyReader
	)

	vars := map[string]any{
		"owner":         githubv4.String(owner),
		"repo":          githubv4.String(repo),
		"headRef":       githubv4.String(branchName),
		"baseRef":       githubv4.String(ref),
		"includeChecks": githubv4.Boolean(!sc.skipChecks),
	}
	var pr *prInfo
	if cm.checkSuites {
		// The first app's suites ride along with the PR query; collect fetches
		// any further apps' suites separately.
		vars["checkSuiteFilter"] = checkSuiteFilter(cm.checkApps, 0)
		pr, err = queryPRInfo[suiteChecks](ctx, gqlClient, vars)
	} else {
		pr, err = queryPRInfo[rollupChecks](ctx, gqlClient, vars)
	}
	if err != nil {
		return nil, err
	}

	// Process the PR if one exists
	if pr != nil {
		prNumber = pr.Number
		prURL = pr.Url
		prBody = pr.Body
		prHeadSHA = pr.HeadRefOid
		prDraft = pr.IsDraft
		// Map GraphQL mergeable status to bool pointer
		switch pr.Mergeable {
		case "MERGEABLE":
			prMergeable = new(true)
		case "CONFLICTING":
			prMergeable = new(false)
		case "UNKNOWN":
			prMergeable = nil // GitHub is still computing
		}

		// Extract label names
		for _, label := range pr.Labels.Nodes {
			prLabels = append(prLabels, label.Name)
		}

		// Extract assignee logins
		for _, assignee := range pr.Assignees.Nodes {
			prAssignees = append(prAssignees, assignee.Login)
		}

		commitCount = pr.commitCount
		budgetCommits = commitCount
		if cm.excludeMergeCommitsFromBudget && cm.maxCommits > 0 {
			budgetCommits, err = countNonMergeCommits(ctx, gqlClient, owner, repo, prNumber)
			if err != nil {
				return nil, fmt.Errorf("counting non-merge commits: %w", err)
			}
		}

		if cm.completeReviewBodies {
			pr.Reviews, err = completeReviewBodies(ctx, gqlClient, owner, repo, pr.Number, pr.HeadRefOid, pr.Reviews)
			if err != nil {
				return nil, fmt.Errorf("collecting review bodies: %w", err)
			}
		}

		// Collect all check runs, handling pagination
		if !sc.skipChecks && pr.checks != nil {
			var err error
			findings, pendingChecks, err = pr.checks.collect(ctx, gqlClient, owner, repo, pr.HeadRefOid, cm.checkApps, cm.ignoredChecks, cm.approvalGatedChecks)
			if err != nil {
				return nil, fmt.Errorf("collecting findings: %w", err)
			}
		}

		// Collect unresolved review thread findings from trusted authors
		// The reader is always kept so findings can be identified by their
		// full text; only the logs callback is gated on fullReviewBodyLogs.
		reviewBodies = newReviewBodyReader(pr.Reviews)
		reviewerOwnedThreads = cm.reviewerCompletion.threads(owner, repo, pr.ReviewThreads)
		threadFindings, awaiting := collectThreadFindings(ctx, pr.ReviewThreads, cm.trustedReviewAuthors, threadReplyMarker(cm.identity), reviewBodies)
		findings = append(findings, threadFindings...)
		awaitingReviewThreads = awaiting

		// Collect review body findings from trusted authors on the current commit
		findings = append(findings, collectReviewBodyFindings(ctx, pr.HeadRefOid, pr.Reviews, cm.trustedReviewAuthors, pr.ReviewThreads)...)

		if cm.reviewBodyReplies && slices.ContainsFunc(findings, func(f callbacks.Finding) bool { return strings.HasPrefix(f.Identifier, reviewBodyIdentifierPrefix) }) && !slices.Contains(prLabels, skipLabelFor(cm.identity)) {
			comments, err := queryReviewBodyReplies(ctx, gqlClient, owner, repo, pr.Number, pr.HeadRefOid)
			switch {
			case errors.Is(err, errReviewBodyReplyHistoryLimit):
				clog.WarnContext(ctx, "review body replies disabled: history limit reached; retaining feedback and continuing other repair work")
			case err != nil:
				return nil, err
			default:
				findings, reviewBodyByID = unansweredReviewBodies(cm.identity, findings, pr.Reviews, comments)
			}
		}

		// Collect conversation comments from trusted authors, for a manager that
		// asked for them. A pull request with this manager's skip label is left
		// alone, so its comments are not read. Assignees are not checked here: only
		// the caller knows which ones the bot set itself, so the caller's ShouldSkip
		// decides whether a person took over.
		if cm.conversationComments && !slices.Contains(prLabels, skipLabelFor(cm.identity)) {
			conv, err := queryConversationComments(ctx, gqlClient, owner, repo, pr.Number)
			if err != nil {
				return nil, err
			}
			botLogin := strings.TrimSuffix(conv.authorLogin, "[bot]")
			findings = append(findings, collectConversationFindings(ctx, conv.comments, cm.trustedReviewAuthors, conv.headCommitted, botLogin)...)
			conversationByID = make(map[string]gqlConversationComment, len(conv.comments))
			for _, c := range conv.comments {
				conversationByID[conversationIdentifier(c.DatabaseId)] = c
				if len(c.Body) > maxQuotedBodyBytes {
					if reviewBodies.conversations == nil {
						reviewBodies.conversations = map[string]string{}
					}
					reviewBodies.conversations[conversationIdentifier(c.DatabaseId)] = formatConversation(c, wrapQuotedFull)
				}
			}
		}

		// Recover the embedded metadata (e.g. the commit-budget baseline);
		// absent on PRs whose body predates this block.
		if ed, err := cm.templateExecutor.Extract(prBody); err == nil {
			meta = ed.Meta
		}
		// Clamp a stale baseline left behind when a rebase rebuilds the
		// branch, so it cannot grant budget beyond maxCommits.
		if meta.CommitBudgetBaseline > commitCount {
			meta.CommitBudgetBaseline = commitCount
		}
	}

	s := &Session[T]{
		manager:       cm,
		client:        client,
		gqlClient:     gqlClient,
		resource:      res,
		owner:         owner,
		repo:          repo,
		branchName:    branchName,
		ref:           ref,
		prNumber:      prNumber,
		prURL:         prURL,
		prBody:        prBody,
		prHeadSHA:     prHeadSHA,
		prMergeable:   prMergeable,
		prDraft:       prDraft,
		prLabels:      prLabels,
		prAssignees:   prAssignees,
		commitCount:   commitCount,
		budgetCommits: budgetCommits,
		findings:      findings,
		pendingChecks: pendingChecks,
		meta:          meta,

		reviewThreadsAwaitingReply: awaitingReviewThreads,
		reviewerOwnedThreads:       reviewerOwnedThreads,
		conversationByID:           conversationByID,
		reviewBodyByID:             reviewBodyByID,
		reviewBodies:               reviewBodies,
		threads:                    &threadActions{},
	}
	// The closed label is right only on a PR this bot closed. An open PR
	// carries it after a close that failed without GitHub refusing it, or
	// after a person reopened the PR; left on, it would make a later close
	// by someone else read as this bot's.
	if cm.addClosedLabel && slices.Contains(prLabels, cm.ClosedLabel()) {
		s.removeClosedLabel(ctx)
	}
	return s, nil
}

// collectThreadFindings extracts findings from unresolved review threads.
// A thread is included regardless of which commit it was left on, but only
// while it still awaits this bot: its most recent relevant comment is a trusted
// author's, not the bot's own reply (see threadAwaitsReply). A thread the bot
// answered last is settled and produces no finding until a trusted author
// replies again, so a refuted finding the bot replied to and left open does not
// resurface every reconcile as an identical finding, which drove one duplicate
// reply per cycle. Only comments from trusted authors are included; threads with
// no trusted comments are skipped. trustedAuthors names logins trusted
// regardless of association (see authorTrusted).
// It also returns the set of thread node ids the returned findings cover, all of
// which await this bot. HasUnresolvedReviews consults it so a thread the bot has
// already answered does not keep renewing the commit budget.
func collectThreadFindings(ctx context.Context, threads gqlReviewThreadsConnection, trustedAuthors map[string]struct{}, replyMarker string, reader *reviewBodyReader) ([]callbacks.Finding, map[string]struct{}) {
	findings := make([]callbacks.Finding, 0, len(threads.Nodes))
	awaiting := make(map[string]struct{})

	for _, thread := range threads.Nodes {
		if thread.IsResolved {
			clog.DebugContextf(ctx, "Skipping resolved review thread id=%s path=%s", thread.Id, thread.Path)
			continue
		}

		// Filter to comments from trusted authors only
		var trustedComments []gqlThreadComment
		for _, c := range thread.Comments.Nodes {
			if authorTrusted(c.AuthorAssociation, c.Author.Login, c.Author.Typename, trustedAuthors) {
				trustedComments = append(trustedComments, c)
			} else {
				logUntrustedSkip(ctx, trustedAuthors, "Skipping untrusted thread comment author=%s association=%s thread=%s", displayReviewAuthor(c.Author.Login, c.Author.Typename), c.AuthorAssociation, thread.Id)
			}
		}
		if len(trustedComments) == 0 {
			clog.DebugContextf(ctx, "Skipping review thread with no trusted comments id=%s path=%s", thread.Id, thread.Path)
			continue
		}

		// A settled thread (the bot's own reply is its latest relevant comment)
		// is excluded so the fixer does not see, and reply to, a finding it has
		// already answered. A trusted reply after the bot's reopens it.
		if !threadAwaitsReply(thread.Comments.Nodes, trustedAuthors, replyMarker) {
			clog.DebugContextf(ctx, "Skipping settled review thread (bot replied last) id=%s path=%s", thread.Id, thread.Path)
			continue
		}

		// The finding name is model-facing text outside any wrapper, so the
		// contributor-controlled path is sanitized before it becomes the name.
		clipped := slices.ContainsFunc(trustedComments, func(c gqlThreadComment) bool { return len(c.Body) > maxQuotedBodyBytes })
		threadName := sanitizeInlinePath(thread.Path)
		if thread.Line > 0 {
			threadName = fmt.Sprintf("%s:%d", threadName, thread.Line)
		}
		findings = append(findings, callbacks.Finding{
			Kind:             callbacks.FindingKindReview,
			Identifier:       thread.Id,
			Name:             threadName,
			Details:          formatThreadDetails(thread.Path, thread.Line, thread.IsOutdated, trustedComments),
			DetailsURL:       trustedComments[0].Url,
			DetailsTruncated: clipped,
		})
		if reader != nil && clipped {
			reader.threads[thread.Id] = trustedComments
		}
		awaiting[thread.Id] = struct{}{}
	}

	return findings, awaiting
}

// threadAwaitsReply reports whether an unresolved review thread is still waiting
// on this bot. It walks the thread's comments in chronological order and tracks
// the last one that is relevant: either the bot's own comment (ownThreadReply)
// or a comment from a trusted author. The thread awaits the bot when that last
// relevant comment is not the bot's own. A thread the bot answered last is
// settled until a trusted author replies again, so a refuted finding the bot
// replied to and left open no longer renews the commit budget. Untrusted
// comments neither settle nor reopen a thread.
func threadAwaitsReply(comments []gqlThreadComment, trustedAuthors map[string]struct{}, replyMarker string) bool {
	awaiting := false
	for _, c := range comments {
		switch {
		case ownThreadReply(c, replyMarker):
			awaiting = false
		case authorTrusted(c.AuthorAssociation, c.Author.Login, c.Author.Typename, trustedAuthors):
			awaiting = true
		}
	}
	return awaiting
}

// threadReplyMarker is the hidden line that ends every review-thread reply the
// CM with this identity posts (see flushThreadActions).
func threadReplyMarker(identity string) string {
	return "<!-- " + identity + ":thread-reply -->"
}

// ownThreadReply reports whether this bot wrote c: the authenticated token
// wrote it, or a GitHub App wrote it carrying replyMarker. A bot can post
// through more than one App installation, and viewerDidAuthor holds only for
// the one whose token is reading, so its reply from another App is known by
// the marker. The marker names the CM's identity, so a reply another bot posted
// through a shared App does not settle this bot's thread, and a person who
// pastes the marker is not taken for the bot.
func ownThreadReply(c gqlThreadComment, replyMarker string) bool {
	if c.ViewerDidAuthor {
		return true
	}
	return c.Author.Typename == "Bot" && replyMarker != "" && strings.Contains(c.Body, replyMarker)
}

// reviewBodyIdentifierPrefix distinguishes review body findings from thread findings.
const reviewBodyIdentifierPrefix = "review-body:"

// collectReviewBodyFindings extracts findings from non-empty review bodies by trusted
// authors on the current commit, excluding approvals, dismissed reviews and
// Checks' status or redundant inline summaries. Other bodies are filtered by
// commit association: once the bot pushes a new commit, old bodies drop out.
// trustedAuthors names logins trusted regardless of association (see authorTrusted).
func collectReviewBodyFindings(ctx context.Context, headRefOid string, reviews gqlReviewBodiesConnection, trustedAuthors map[string]struct{}, threads gqlReviewThreadsConnection) []callbacks.Finding {
	var findings []callbacks.Finding
	// Count the inline comments actually loaded, including answered and resolved
	// threads. A summary is redundant only when all its inline comments are
	// present; a truncated thread listing must retain the body as a fallback.
	inlineComments := make(map[int64]int)
	for _, thread := range threads.Nodes {
		if thread.Comments.PageInfo.HasNextPage {
			// An unread reply could reopen a thread the bot answered earlier.
			continue
		}
		for _, comment := range thread.Comments.Nodes {
			inlineComments[comment.PullRequestReview.DatabaseId]++
		}
	}

	for _, review := range reviews.Nodes {
		// An empty body carries nothing to act on regardless of who wrote it.
		// GitHub records one for every reply posted through the REST API, so
		// the bot's own thread replies arrive here as empty reviews under its
		// login; checking the body first keeps them out of the trust log.
		if review.Body == "" {
			clog.DebugContextf(ctx, "Skipping review body with empty body author=%s", review.Author.Login)
			continue
		}
		// An approval accepts the change as it stands, so its body ("LGTM")
		// asks for nothing. Treating it as a finding sends the fixer after
		// work that does not exist. Comments left on lines as part of an
		// approval still arrive as review-thread findings.
		// Dismissed feedback is no longer current, including a withdrawn gate
		// approval whose body still says it approved. Inline comments continue
		// through the independent thread collector.
		if review.State == "APPROVED" || review.State == "DISMISSED" {
			clog.DebugContextf(ctx, "Skipping inactive review body author=%s state=%s", review.Author.Login, review.State)
			continue
		}
		if !authorTrusted(review.AuthorAssociation, review.Author.Login, review.Author.Typename, trustedAuthors) {
			logUntrustedSkip(ctx, trustedAuthors, "Skipping untrusted review body author=%s association=%s", displayReviewAuthor(review.Author.Login, review.Author.Typename), review.AuthorAssociation)
			continue
		}
		if review.Commit.Oid != headRefOid {
			clog.DebugContextf(ctx, "Skipping review body on stale commit author=%s commit=%s head=%s", review.Author.Login, review.Commit.Oid, headRefOid)
			continue
		}
		if checksStatusOnly(review, inlineComments[review.DatabaseId]) {
			continue
		}

		findings = append(findings, callbacks.Finding{
			Kind:             callbacks.FindingKindReview,
			Identifier:       reviewBodyIdentifierPrefix + fmt.Sprintf("%d", review.DatabaseId),
			Name:             "@" + displayReviewAuthor(review.Author.Login, review.Author.Typename),
			Details:          formatReviewBodyDetails(review),
			DetailsURL:       review.Url,
			DetailsTruncated: len(review.Body) > maxQuotedBodyBytes,
		})
	}

	return findings
}

// prInfoFields are the GetPRInfo pull request fields other than its head
// commit's checks.
type prInfoFields struct {
	Number     int
	Url        string
	Body       string
	Mergeable  string // MERGEABLE, CONFLICTING, UNKNOWN
	IsDraft    bool
	HeadRefOid string
	Labels     struct {
		Nodes []struct {
			Name string
		}
	} `graphql:"labels(first: 100)"`
	Assignees struct {
		Nodes []struct {
			Login string
		}
	} `graphql:"assignees(first: 100)"`
	ReviewThreads gqlReviewThreadsConnection `graphql:"reviewThreads(first: 100)"`
	// WithCompleteReviewBodies reads older pages after this newest page.
	Reviews gqlReviewBodiesConnection `graphql:"reviews(last: 100)"`
}

// prInfo is the open pull request found by GetPRInfo.
type prInfo struct {
	prInfoFields
	commitCount int
	// checks is the first page of the head commit's checks, nil when the PR
	// has no commits.
	checks headChecks
}

// headChecks selects a head commit's check runs in the GetPRInfo query, and
// collects findings from them, paginating past the first page.
type headChecks interface {
	collect(ctx context.Context, gqlClient *graphqlclient.GraphQLClient, owner, repo, sha string, apps []int64, ignored, gated map[string]struct{}) ([]callbacks.Finding, []string, error)
}

// rollupChecks reads checks through statusCheckRollup (the default).
type rollupChecks struct {
	StatusCheckRollup struct {
		Contexts gqlRollupContextsConnection `graphql:"contexts(first: 100)"`
	} `graphql:"statusCheckRollup @include(if: $includeChecks)"`
}

func (r rollupChecks) collect(ctx context.Context, gqlClient *graphqlclient.GraphQLClient, owner, repo, sha string, _ []int64, ignored, gated map[string]struct{}) ([]callbacks.Finding, []string, error) {
	return collectFindings(ctx, gqlClient, owner, repo, sha, r.StatusCheckRollup.Contexts, ignored, gated)
}

// suiteChecks reads checks through check suites; see WithCheckSuites.
type suiteChecks struct {
	CheckSuites gqlCheckSuitesConnection `graphql:"checkSuites(first: 100, filterBy: $checkSuiteFilter) @include(if: $includeChecks)"`
}

func (s suiteChecks) collect(ctx context.Context, gqlClient *graphqlclient.GraphQLClient, owner, repo, sha string, apps []int64, ignored, gated map[string]struct{}) ([]callbacks.Finding, []string, error) {
	return collectSuiteFindings(ctx, gqlClient, owner, repo, sha, apps, s.CheckSuites, ignored, gated)
}

// queryPRInfo runs GetPRInfo, selecting the head commit's checks with C. It
// returns nil when no open pull request matches.
func queryPRInfo[C headChecks](ctx context.Context, gqlClient *graphqlclient.GraphQLClient, vars map[string]any) (*prInfo, error) {
	var query struct {
		Repository struct {
			PullRequests struct {
				Nodes []struct {
					prInfoFields
					Commits struct {
						TotalCount int
						Nodes      []struct {
							Commit C
						}
					} `graphql:"commits(last: 1)"`
				}
			} `graphql:"pullRequests(headRefName: $headRef, baseRefName: $baseRef, states: [OPEN], first: 1)"`
		} `graphql:"repository(owner: $owner, name: $repo)"`
	}
	if err := gqlClient.Query(ctx, "GetPRInfo", &query, vars); err != nil {
		return nil, fmt.Errorf("querying pull request: %w", err)
	}
	if len(query.Repository.PullRequests.Nodes) == 0 {
		return nil, nil
	}
	node := query.Repository.PullRequests.Nodes[0]
	pr := &prInfo{prInfoFields: node.prInfoFields, commitCount: node.Commits.TotalCount}
	if len(node.Commits.Nodes) > 0 {
		pr.checks = node.Commits.Nodes[0].Commit
	}
	return pr, nil
}

// checkSuiteFilter returns the checkSuites filter selecting the i-th of apps,
// or nil, which selects every app's suites, when apps is empty.
func checkSuiteFilter(apps []int64, i int) *githubv4.CheckSuiteFilter {
	if len(apps) == 0 {
		return nil
	}
	return &githubv4.CheckSuiteFilter{AppID: githubv4.NewInt(githubv4.Int(apps[i]))}
}

// collectFindings extracts findings and pending checks from the head commit's
// statusCheckRollup contexts, handling pagination. Returns findings (failed
// checks) and pendingChecks (names of checks not yet complete). Runs named in
// ignored are skipped entirely.
//
// A pagination failure is fatal: returning truncated findings would let a
// red/pending PR read as green downstream.
func collectFindings(
	ctx context.Context,
	gqlClient *graphqlclient.GraphQLClient,
	owner, repo, sha string,
	initialContexts gqlRollupContextsConnection,
	ignored, gated map[string]struct{},
) ([]callbacks.Finding, []string, error) {
	c := &checkCollector{gqlClient: gqlClient, owner: owner, repo: repo, sha: sha, ignored: ignored, gated: gated}
	if err := c.addContexts(ctx, initialContexts); err != nil {
		return nil, nil, err
	}
	return c.findings, c.pendingChecks, nil
}

// collectSuiteFindings is collectFindings for check suites (see
// WithCheckSuites), handling pagination of suites and of runs within a suite.
// initialSuites holds the suites of the first of apps (or of every app, when
// apps is empty); the suites of the remaining apps are fetched here.
func collectSuiteFindings(
	ctx context.Context,
	gqlClient *graphqlclient.GraphQLClient,
	owner, repo, sha string,
	apps []int64,
	initialSuites gqlCheckSuitesConnection,
	ignored, gated map[string]struct{},
) ([]callbacks.Finding, []string, error) {
	c := &checkCollector{gqlClient: gqlClient, owner: owner, repo: repo, sha: sha, ignored: ignored, gated: gated}
	if err := c.addSuites(ctx, checkSuiteFilter(apps, 0), initialSuites); err != nil {
		return nil, nil, err
	}
	for i := 1; i < len(apps); i++ {
		if err := c.fetchSuites(ctx, checkSuiteFilter(apps, i), nil); err != nil {
			return nil, nil, err
		}
	}
	return c.findings, c.pendingChecks, nil
}

// checkCollector accumulates findings and pending checks across the pages of a
// commit's check suites and their check runs.
type checkCollector struct {
	gqlClient        *graphqlclient.GraphQLClient
	owner, repo, sha string
	ignored, gated   map[string]struct{}

	findings      []callbacks.Finding
	pendingChecks []string
}

// addRuns classifies check runs: a FAILURE conclusion becomes a finding and a
// not-yet-complete status a pending check. Any other conclusion (including
// CANCELLED and TIMED_OUT) is ignored.
func (c *checkCollector) addRuns(runs []gqlCheckRunNode) {
	for _, run := range runs {
		if _, skip := c.ignored[run.Name]; skip {
			continue
		}
		_, pending := pendingCheckStatuses[run.Status]
		switch {
		case run.Conclusion == "FAILURE":
			c.findings = append(c.findings, callbacks.Finding{
				Kind:       callbacks.FindingKindCICheck,
				Identifier: fmt.Sprintf("%d", run.DatabaseId),
				Name:       run.Name,
				Details:    formatCheckRunDetails(run.Name, run.Status, run.Conclusion, run.Title, run.Summary, run.Text, run.DetailsUrl),
				DetailsURL: run.DetailsUrl,
				ExternalID: run.ExternalId,
			})
		case pending:
			if _, gated := c.gated[run.Name]; gated {
				continue
			}
			c.pendingChecks = append(c.pendingChecks, run.Name)
		}
	}
}

// addContexts processes one page of statusCheckRollup contexts, then fetches
// the remaining pages. StatusContext (legacy commit statuses) and any other
// non-CheckRun contexts are ignored.
func (c *checkCollector) addContexts(ctx context.Context, contexts gqlRollupContextsConnection) error {
	for {
		for _, n := range contexts.Nodes {
			if n.Typename == "CheckRun" {
				c.addRuns([]gqlCheckRunNode{n.CheckRun})
			}
		}
		if !contexts.PageInfo.HasNextPage {
			return nil
		}

		var query struct {
			Repository struct {
				Object struct {
					Commit struct {
						StatusCheckRollup struct {
							Contexts gqlRollupContextsConnection `graphql:"contexts(first: 100, after: $cursor)"`
						} `graphql:"statusCheckRollup"`
					} `graphql:"... on Commit"`
				} `graphql:"object(oid: $sha)"`
			} `graphql:"repository(owner: $owner, name: $repo)"`
		}
		if err := c.gqlClient.Query(ctx, "PaginateRollupContexts", &query, map[string]any{
			"owner":  githubv4.String(c.owner),
			"repo":   githubv4.String(c.repo),
			"sha":    githubv4.GitObjectID(c.sha),
			"cursor": githubv4.String(contexts.PageInfo.EndCursor),
		}); err != nil {
			return fmt.Errorf("paginating status check rollup contexts: %w", err)
		}
		contexts = query.Repository.Object.Commit.StatusCheckRollup.Contexts
	}
}

// addSuites processes one page of check suites selected by filter, then
// fetches the remaining runs of any suite and the remaining pages of suites.
func (c *checkCollector) addSuites(ctx context.Context, filter *githubv4.CheckSuiteFilter, suites gqlCheckSuitesConnection) error {
	for _, suite := range suites.Nodes {
		c.addRuns(suite.CheckRuns.Nodes)
		if suite.CheckRuns.PageInfo.HasNextPage {
			if err := c.fetchRuns(ctx, suite.Id, suite.CheckRuns.PageInfo.EndCursor); err != nil {
				return err
			}
		}
	}
	if suites.PageInfo.HasNextPage {
		return c.fetchSuites(ctx, filter, githubv4.NewString(githubv4.String(suites.PageInfo.EndCursor)))
	}
	return nil
}

// fetchSuites fetches the commit's check suites selected by filter, starting
// after cursor (from the first suite when cursor is nil).
func (c *checkCollector) fetchSuites(ctx context.Context, filter *githubv4.CheckSuiteFilter, cursor *githubv4.String) error {
	var query struct {
		Repository struct {
			Object struct {
				Commit struct {
					CheckSuites gqlCheckSuitesConnection `graphql:"checkSuites(first: 100, after: $cursor, filterBy: $checkSuiteFilter)"`
				} `graphql:"... on Commit"`
			} `graphql:"object(oid: $sha)"`
		} `graphql:"repository(owner: $owner, name: $repo)"`
	}
	if err := c.gqlClient.Query(ctx, "PaginateCheckSuites", &query, map[string]any{
		"owner":            githubv4.String(c.owner),
		"repo":             githubv4.String(c.repo),
		"sha":              githubv4.GitObjectID(c.sha),
		"cursor":           cursor,
		"checkSuiteFilter": filter,
	}); err != nil {
		return fmt.Errorf("paginating check suites: %w", err)
	}
	return c.addSuites(ctx, filter, query.Repository.Object.Commit.CheckSuites)
}

// fetchRuns fetches the remaining check runs of a suite with more than 100.
func (c *checkCollector) fetchRuns(ctx context.Context, suiteID, cursor string) error {
	for {
		var query struct {
			Node struct {
				CheckSuite struct {
					CheckRuns gqlCheckRunsConnection `graphql:"checkRuns(first: 100, after: $cursor, filterBy: {checkType: LATEST})"`
				} `graphql:"... on CheckSuite"`
			} `graphql:"node(id: $suiteId)"`
		}
		if err := c.gqlClient.Query(ctx, "PaginateCheckRuns", &query, map[string]any{
			"suiteId": githubv4.ID(suiteID),
			"cursor":  githubv4.String(cursor),
		}); err != nil {
			return fmt.Errorf("paginating check runs: %w", err)
		}

		runs := query.Node.CheckSuite.CheckRuns
		c.addRuns(runs.Nodes)
		if !runs.PageInfo.HasNextPage {
			return nil
		}
		cursor = runs.PageInfo.EndCursor
	}
}
