/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/executor"
	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/changemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/runbudget"
	"github.com/chainguard-dev/clog"
	gogit "github.com/go-git/go-git/v5"
)

// passEntry is one reasoning-log entry produced by an agent pass. Entries are
// collected during the passes and appended to the session only once a commit is
// certain, so a run that changes nothing leaves the log untouched.
type passEntry struct {
	headline string
	summary  string
}

// passesOutcome carries the commit message, per-pass reasoning, and no-change
// explanation produced by runAgentPasses.
type passesOutcome struct {
	commitMessage     string
	entries           []passEntry
	giveUpExplanation string
	remainingNote     string
	// An inconclusive verification note alone must not retry a completed no-op.
	retryNoChanges bool
}

// runAgentPasses runs the agent over the findings, optionally split into
// fan-out groups (one focused pass per group) with a local-verification loop
// after each pass. Every pass edits the same checkout, so all edits accumulate
// into the single commit. A pass that exhausts its conversation-turn budget is
// reverted from the checkout and its group left for a later iteration, so the
// passes that did complete are still committed. It mutates neither the session
// nor prData beyond restoring the request's full finding set on return; the
// caller applies the entries once it confirms a commit.
func (r *PRReconciler[Req, Resp, CB]) runAgentPasses(ctx context.Context, wt *gogit.Worktree, cbs CB, request Req, findings []callbacks.Finding, scope passScope) (passesOutcome, error) {
	agentCtx, cancelAgent := runbudget.AgentContext(ctx)
	defer cancelAgent()
	groups := groupsForRequest(any(request), findings)
	fo, hasFanOut := any(request).(fanOut)
	withinBudget := budgetChecker(agentCtx, any(request))

	results := make([]Resp, 0, len(groups))
	completed := make([]FanOutGroup, 0, len(groups))
	var exhausted []FanOutGroup
	var deferred []FanOutGroup
	var remainingNote string
	var retryNoChanges bool
	budget, _, budgeted := runbudget.Started(ctx)
	entries := make([]passEntry, 0, len(groups))
	explanations := make([]string, 0, len(groups))

	for i, g := range groups {
		if len(results) > 0 && !withinBudget() {
			clog.InfoContext(ctx, "reconcile budget spent, committing completed fan-out groups", "completed", len(results), "total", len(groups))
			if budgeted {
				deferred = groups[i:]
			}
			break
		}
		if hasFanOut {
			fo.SetLocalFindings(g.Findings)
		}
		// The snapshot lets an unfinished pass be undone without touching
		// completed passes.
		snap, err := snapshotCheckout(wt)
		if err != nil {
			return passesOutcome{}, fmt.Errorf("snapshot checkout before agent pass: %w", err)
		}
		discard := scope.begin()
		result, summary, err := r.executeCaptured(agentCtx, request, cbs)
		if err != nil {
			interrupted := budgetEnded(agentCtx)
			if (!errors.Is(err, executor.ErrMaxTurns) && !interrupted) || snap == nil {
				return passesOutcome{}, fmt.Errorf("execute agent: %w", err)
			}
			// The pass stopped mid-edit: what it wrote is not a coherent change,
			// so it is reverted, and the group waits for a later iteration
			// rather than costing the completed passes their commit.
			if rerr := snap.restore(wt); rerr != nil {
				return passesOutcome{}, fmt.Errorf("execute agent: %w; restoring the checkout after the failed pass: %w", err, rerr)
			}
			discard()
			if interrupted {
				if len(results) == 0 {
					return passesOutcome{}, fmt.Errorf("execute agent before any completed pass: %w", err)
				}
				clog.InfoContext(ctx, "agent phase ended, preserving completed passes", "end", runbudget.Classify(ctx, agentCtx, err).String(), "completed", len(results))
				deferred = groups[i:]
				break
			}
			clog.WarnContext(ctx, "agent pass exhausted its turn budget; its edits were reverted", "group", groupLabel(g), "findings", len(g.Findings))
			exhausted = append(exhausted, g)
			continue
		}
		result, verifySummaries, remaining, err := r.verifyPass(agentCtx, wt, cbs, request, result, withinBudget, scope)
		if err != nil && !errors.Is(err, errBudgetReRunReverted) {
			return passesOutcome{}, err
		}
		stop := err != nil || budgetEnded(agentCtx)
		if stop {
			deferred = groups[i+1:]
		}
		if errors.Is(err, errBudgetReRunReverted) {
			retryNoChanges = true
			remainingNote = fmt.Sprintf("A verification re-run was interrupted; its unfinished edits were reverted. %d verification finding(s) remain for CI.", len(remaining))
		} else if verifier, ok := any(request).(localVerifier); stop && ok && verifier.MaxLocalRounds() > 0 {
			remainingNote = "Local verification was cut short; its results may be incomplete."
		}
		results = append(results, result)
		completed = append(completed, g)
		explanations = append(explanations, noChangeExplanation(result))

		summary = joinSummaries(append([]string{summary}, verifySummaries...))
		if len(remaining) > 0 {
			summary = appendRemainingNote(summary, remaining)
		}
		if len(groups) > 1 && g.Key != "" {
			summary = "Family " + g.Key + ":\n" + summary
		}
		entries = append(entries, passEntry{headline: commitHeadline(result.GetCommitMessage()), summary: summary})
		if stop {
			break
		}
	}

	if setter, ok := any(request).(interface{ SetLocalFindings([]callbacks.Finding) }); ok {
		setter.SetLocalFindings(findings)
	}

	if len(results) == 0 && len(exhausted) > 0 {
		// Every pass ran out of turns and every edit was reverted, so there is
		// nothing to commit. Reporting it as an explained no-change ends the
		// reconcile with the reason on record instead of retrying the same
		// exhaustion.
		return passesOutcome{giveUpExplanation: exhaustedExplanation(exhausted)}, nil
	}

	msg := combineCommitMessages(completed, results)
	if len(exhausted) > 0 {
		msg = appendCommitNote(msg, exhaustedNote(exhausted))
	}
	if len(deferred) > 0 {
		var note strings.Builder
		note.WriteString("Fixer passes left for a later iteration:")
		for _, g := range deferred {
			fmt.Fprintf(&note, "\n- %s: %d finding(s)", groupLabel(g), len(g.Findings))
		}
		remainingNote = joinSummaries([]string{remainingNote, note.String()})
	}
	if remainingNote != "" {
		msg = appendCommitNote(msg, remainingNote)
		entries[len(entries)-1].summary = joinSummaries([]string{entries[len(entries)-1].summary, remainingNote})
	}
	if fin, ok := any(request).(finalizer); ok && len(results) > 0 {
		publicationCtx, cancelPublication := runbudget.PublicationContext(ctx)
		defer cancelPublication()
		if budgeted {
			// Commit work includes synchronous signing, so optional finalization
			// must leave a substantial part of the reserve for publication.
			deadline, _ := publicationCtx.Deadline()
			var cancelFinalize context.CancelFunc
			publicationCtx, cancelFinalize = context.WithDeadline(publicationCtx, deadline.Add(-max(time.Minute, budget.Reserve/2)))
			defer cancelFinalize()
		}
		if note := fin.Finalize(publicationCtx, wt); note != "" {
			msg = appendCommitNote(msg, note)
		}
	}
	retryNoChanges = retryNoChanges || len(deferred) > 0
	explanation := aggregateExplanations(explanations)
	if !retryNoChanges {
		explanation = joinSummaries([]string{explanation, remainingNote})
	}
	return passesOutcome{commitMessage: msg, entries: entries, giveUpExplanation: explanation, remainingNote: remainingNote, retryNoChanges: retryNoChanges}, nil
}

func budgetEnded(ctx context.Context) bool {
	_, _, enabled := runbudget.Started(ctx)
	return enabled && ctx.Err() != nil
}

// executeCaptured runs the agent with trace capture and returns its result and
// a reasoning summary of the captured trace.
func (r *PRReconciler[Req, Resp, CB]) executeCaptured(ctx context.Context, request Req, cbs CB) (Resp, string, error) {
	cctx, captured := agenttrace.CaptureTrace[Resp](ctx)
	result, err := r.agent.Execute(cctx, request, cbs)
	if err != nil {
		return result, "", err
	}
	return result, agenttrace.SummarizeTraceReasoning(captured(), reasoningSummaryMaxChars), nil
}

// verifyPass runs the request's local verification loop after an agent pass:
// while the checkout reports findings, it feeds them back and re-runs the agent,
// up to the request's MaxLocalRounds, stopping early once the wall-clock budget
// is spent. A request that does not opt in returns its input unchanged. It
// returns the final result, each round's reasoning summary, any findings still
// open after the cap, and any re-run error (which the caller propagates so a
// failed re-run's partial edits are never committed). A turn-budget exhaustion
// reverts that re-run and keeps its earlier result. A run-budget interruption
// is reverted and reported to the caller to preserve completed work.
func (r *PRReconciler[Req, Resp, CB]) verifyPass(ctx context.Context, wt *gogit.Worktree, cbs CB, request Req, initial Resp, withinBudget func() bool, scope passScope) (Resp, []string, []callbacks.Finding, error) {
	lv, ok := any(request).(localVerifier)
	if !ok || lv.MaxLocalRounds() <= 0 {
		return initial, nil, nil, nil
	}
	run := func() (Resp, string, error) {
		snap, err := snapshotCheckout(wt)
		if err != nil {
			var zero Resp
			return zero, "", fmt.Errorf("snapshot checkout before verification re-run: %w", err)
		}
		discard := scope.begin()
		res, summary, err := r.executeCaptured(ctx, request, cbs)
		interrupted := budgetEnded(ctx)
		if err == nil || (!errors.Is(err, executor.ErrMaxTurns) && !interrupted) || snap == nil {
			return res, summary, err
		}
		if rerr := snap.restore(wt); rerr != nil {
			return res, "", fmt.Errorf("%w; restoring the checkout after the failed re-run: %w", err, rerr)
		}
		discard()
		if interrupted {
			return res, "", fmt.Errorf("%w: %w", errBudgetReRunReverted, err)
		}
		return res, "", errReRunReverted
	}
	result, rounds, summaries, remaining, err := runVerification(
		func() []callbacks.Finding { return lv.LocalVerify(ctx, wt) },
		func(f []callbacks.Finding) { lv.SetLocalFindings(f) },
		run,
		lv.MaxLocalRounds(),
		initial,
		withinBudget,
	)
	if errors.Is(err, errReRunReverted) {
		clog.WarnContext(ctx, "verification re-run exhausted its turn budget; its edits were reverted", "rounds", rounds, "remaining", len(remaining))
		return result, append(summaries, reRunRevertedSummary), remaining, nil
	}
	if err != nil {
		return result, summaries, remaining, fmt.Errorf("local verification re-run: %w", err)
	}
	if len(remaining) > 0 {
		clog.InfoContext(ctx, "local verification findings remain after the cap", "rounds", rounds, "remaining", len(remaining))
	}
	return result, summaries, remaining, nil
}

// passScope opens a scope over the side effects an agent execution queues
// outside the checkout — its review-thread replies and resolutions — and
// returns the function that discards them. The reconciler begins a scope
// before every execution and discards it when it reverts that execution's
// edits, so a reverted pass leaves no queued action behind to be applied on
// the strength of work that is no longer there. changemanager's
// Session.BeginThreadActionScope is the production implementation; a nil
// passScope is a no-op.
type passScope func() (discard func())

// begin opens the scope, or a no-op one when the reconciler runs without a
// session.
func (s passScope) begin() func() {
	if s == nil {
		return func() {}
	}
	return s()
}

// errReRunReverted marks a verification re-run that exhausted its turn budget
// and whose edits were reverted; verifyPass turns it into a kept result with
// remaining findings rather than a failed pass.
var errReRunReverted = errors.New("verification re-run exhausted its turn budget; its edits were reverted")

var errBudgetReRunReverted = errors.New("verification re-run interrupted; its edits were reverted")

// reRunRevertedSummary is the reasoning-log line recorded for a reverted
// verification re-run.
const reRunRevertedSummary = "A verification re-run exhausted its turn budget; its edits were reverted and the findings it addressed are left for CI."

// groupLabel names a fan-out group in logs and notes; a group without a key
// covers the whole finding set.
func groupLabel(g FanOutGroup) string {
	return cmp.Or(g.Key, "findings")
}

// exhaustedNote records the fan-out groups whose pass ran out of turns, so the
// commit body and the pull request show which families were reverted and left
// for a later iteration.
func exhaustedNote(groups []FanOutGroup) string {
	var b strings.Builder
	b.WriteString("Fixer passes that exhausted their turn budget (edits reverted, left for a later iteration):")
	for _, g := range groups {
		fmt.Fprintf(&b, "\n- %s: %d finding(s)", groupLabel(g), len(g.Findings))
	}
	return b.String()
}

// exhaustedExplanation is the no-change explanation for a run in which every
// pass ran out of turns.
func exhaustedExplanation(groups []FanOutGroup) string {
	return "Every fixer pass exhausted its turn budget before submitting a result; the edits were reverted and nothing was committed.\n\n" + exhaustedNote(groups)
}

// budgetChecker returns a predicate reporting whether enough wall-clock time
// remains to start more work. A request that opts into reconcileBudget under a
// context with a deadline or a recorded run budget leaves at least its margin.
// Other requests are unbounded.
func budgetChecker(ctx context.Context, request any) func() bool {
	b, ok := request.(reconcileBudget)
	if !ok {
		return func() bool { return true }
	}
	margin := b.ReconcileMargin()
	agentCtx, cancelAgent := runbudget.AgentContext(ctx)
	defer cancelAgent()
	deadline, hasDeadline := agentCtx.Deadline()
	if !hasDeadline || margin <= 0 {
		return func() bool { return true }
	}
	return func() bool { return time.Until(deadline) > margin }
}

// combineCommitMessages builds the single commit message for the passes. A lone
// pass keeps its message verbatim, so a run without fan-out is byte-for-byte what
// it was before. Multiple passes take the first pass's headline and list every
// family beneath it, so the commit records what each pass did.
func combineCommitMessages[Resp interface{ GetCommitMessage() string }](groups []FanOutGroup, results []Resp) string {
	if len(results) == 1 {
		return results[0].GetCommitMessage()
	}
	var b strings.Builder
	b.WriteString(commitHeadline(results[0].GetCommitMessage()))
	b.WriteString("\n\nApplied by per-family fixer passes:\n")
	for i, g := range groups {
		if i >= len(results) {
			break
		}
		fmt.Fprintf(&b, "- %s: %s\n", groupLabel(g), commitHeadline(results[i].GetCommitMessage()))
	}
	return b.String()
}

// appendCommitNote appends a note block to a commit message, keeping the first
// line (the subject) intact, so a post-edit tooling note survives into the
// commit and the pull request.
func appendCommitNote(message, note string) string {
	message = strings.TrimRight(message, "\n")
	if message == "" {
		return note
	}
	return message + "\n\n" + note
}

// appendRemainingNote records that local checks still report findings after the
// verification cap, so the reasoning log and PR body show they were attempted.
func appendRemainingNote(summary string, remaining []callbacks.Finding) string {
	note := fmt.Sprintf("Local checks still report %d finding(s) after the verification cap; CI reports them on the pull request.", len(remaining))
	if summary == "" {
		return note
	}
	return summary + "\n\n" + note
}

// joinSummaries joins the non-empty reasoning summaries of a pass — its initial
// execution and each verification round — into one block, so the reasoning log
// reflects the whole pass rather than only its last re-run.
func joinSummaries(parts []string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

// noChangeExplanation returns the deliberate-no-op explanation a result carries,
// or "" when it carries none. A typed-nil pointer still satisfies Explainer, so
// guard against it before calling the accessor.
func noChangeExplanation(result any) string {
	if rv := reflect.ValueOf(result); rv.Kind() == reflect.Pointer && rv.IsNil() {
		return ""
	}
	ex, ok := result.(changemanager.Explainer)
	if !ok {
		return ""
	}
	return ex.GetNoChangeExplanation()
}

// aggregateExplanations joins the distinct, non-empty give-up explanations across
// passes, so a no-change reconcile that fanned out surfaces every family's reason
// rather than only the last pass's.
func aggregateExplanations(explanations []string) string {
	seen := make(map[string]struct{}, len(explanations))
	kept := make([]string, 0, len(explanations))
	for _, e := range explanations {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if _, dup := seen[e]; dup {
			continue
		}
		seen[e] = struct{}{}
		kept = append(kept, e)
	}
	return strings.Join(kept, "\n\n")
}
