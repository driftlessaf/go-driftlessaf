/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/clonemanager"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/runbudget"
)

func TestBudgetCheckerUsesRecordedRunBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := runbudget.Start(t.Context(), runbudget.Budget{
			Total:   55 * time.Minute,
			Reserve: 8 * time.Minute,
		}, time.Now())
		if _, ok := ctx.Deadline(); ok {
			t.Fatal("request context unexpectedly has a deadline")
		}
		withinBudget := budgetChecker(ctx, &fanReqBudget{margin: 10 * time.Minute})
		if !withinBudget() {
			t.Fatal("fresh run has no time for an agent pass")
		}
		time.Sleep(38 * time.Minute)
		if withinBudget() {
			t.Fatal("another agent pass can start after the recorded run's publication headroom is spent")
		}
	})
}

type budgetAgent struct {
	root           string
	calls          int
	interruptFirst bool
	cancelRequest  context.CancelFunc
}

func (a *budgetAgent) Execute(ctx context.Context, _ *fanReq, _ fanCB) (*fanResult, error) {
	a.calls++
	if a.calls == 1 && !a.interruptFirst {
		if err := os.WriteFile(filepath.Join(a.root, "finished.txt"), []byte("finished\n"), 0o600); err != nil {
			return nil, err
		}
		return &fanResult{msg: "fix: finish the first family"}, nil
	}
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("agent has no deadline before the platform request limit")
	}
	if err := os.WriteFile(filepath.Join(a.root, "unfinished.txt"), []byte("unfinished\n"), 0o600); err != nil {
		return nil, err
	}
	if a.cancelRequest != nil {
		a.cancelRequest()
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestRunAgentPassesBudgetPreservesCompletedWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wt, root := initCheckout(t, map[string]string{"base.txt": "base\n"})
		findings := []callbacks.Finding{finding("first"), finding("second"), finding("third")}
		req := &fanReq{findings: findings, groups: []FanOutGroup{
			{Key: "skill/first", Findings: findings[:1]},
			{Key: "skill/second", Findings: findings[1:2]},
			{Key: "skill/third", Findings: findings[2:]},
		}}
		agent := &budgetAgent{root: root}
		r := &PRReconciler[*fanReq, *fanResult, fanCB]{agent: agent}
		scope := &fakeScope{}
		ctx := runbudget.Start(t.Context(), runbudget.Budget{Total: 55 * time.Minute, Reserve: 8 * time.Minute}, time.Now())
		outcome, err := r.runAgentPasses(ctx, wt, fanCB{}, req, findings, scope.begin)
		if err != nil {
			t.Fatalf("completed work cannot be published: %v", err)
		}
		requireCheckout(t, root, map[string]string{"base.txt": "base\n", "finished.txt": "finished\n"}, []string{"unfinished.txt"})
		if agent.calls != 2 || len(outcome.entries) != 1 || scope.discarded != 1 {
			t.Errorf("calls=%d entries=%d discarded=%d, want 2, 1, 1", agent.calls, len(outcome.entries), scope.discarded)
		}
		if !strings.Contains(outcome.commitMessage, "skill/second") || !strings.Contains(outcome.commitMessage, "skill/third") {
			t.Errorf("commit message omits deferred families: %q", outcome.commitMessage)
		}
		if outcome.remainingNote == "" {
			t.Error("unfinished finding families were not recorded")
		}
	})
}

func TestRunAgentPassesBudgetRevertsVerification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		groups int
	}{
		{name: "last family", groups: 1},
		{name: "later family remains", groups: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				wt, root := initCheckout(t, map[string]string{"base.txt": "base\n"})
				findings := []callbacks.Finding{finding("first"), finding("second")}
				req := &fanReq{findings: findings, rounds: 1, verify: [][]callbacks.Finding{{finding("verify")}}, groups: []FanOutGroup{
					{Key: "skill/first", Findings: findings[:1]},
					{Key: "skill/second", Findings: findings[1:]},
				}[:tc.groups]}
				agent := &budgetAgent{root: root}
				r := &PRReconciler[*fanReq, *fanResult, fanCB]{agent: agent}
				scope := &fakeScope{}
				start := time.Now()
				ctx := runbudget.Start(t.Context(), runbudget.Budget{Total: 55 * time.Minute, Reserve: 8 * time.Minute}, start)
				outcome, err := r.runAgentPasses(ctx, wt, fanCB{}, req, findings, scope.begin)
				if err != nil {
					t.Fatalf("completed pass was discarded with interrupted verification: %v", err)
				}
				requireCheckout(t, root, map[string]string{"base.txt": "base\n", "finished.txt": "finished\n"}, []string{"unfinished.txt"})
				if !outcome.retryNoChanges {
					t.Error("known unfinished verification work lost its bounded retry")
				}
				if outcome.remainingNote == "" || scope.discarded != 1 || len(outcome.entries) != 1 {
					t.Errorf("remaining=%q discarded=%d entries=%d, want remaining families, one discard and one completed pass", outcome.remainingNote, scope.discarded, len(outcome.entries))
				}
				if strings.Contains(outcome.remainingNote, "skill/first") || !strings.Contains(outcome.remainingNote, "verification re-run was interrupted") {
					t.Errorf("completed family or verification status misreported: %q", outcome.remainingNote)
				}
				if req.finalizeErr != nil || !req.finalizeDeadline.Equal(start.Add(51*time.Minute)) {
					t.Errorf("publication context: error=%v deadline=%v, want live context until%v", req.finalizeErr, req.finalizeDeadline, start.Add(51*time.Minute))
				}
			})
		})
	}
}

func TestRunAgentPassesBudgetCannotPublishUnfinishedEdits(t *testing.T) {
	for _, tc := range []struct {
		name           string
		interruptFirst bool
		verifyRounds   int
		hasCheckout    bool
	}{
		{name: "no completed pass", interruptFirst: true, hasCheckout: true},
		{name: "verification cannot restore a missing checkout", verifyRounds: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				wt, root := initCheckout(t, map[string]string{"base.txt": "base\n"})
				if !tc.hasCheckout {
					wt = nil
				}
				findings := []callbacks.Finding{finding("first")}
				req := &fanReq{findings: findings, rounds: tc.verifyRounds, verify: [][]callbacks.Finding{{finding("verify")}}, groups: []FanOutGroup{{Key: "skill/first", Findings: findings}}}
				agent := &budgetAgent{root: root, interruptFirst: tc.interruptFirst}
				r := &PRReconciler[*fanReq, *fanResult, fanCB]{agent: agent}
				ctx := runbudget.Start(t.Context(), runbudget.Budget{Total: 55 * time.Minute, Reserve: 8 * time.Minute}, time.Now())
				if _, err := r.runAgentPasses(ctx, wt, fanCB{}, req, findings, nil); err == nil {
					t.Fatal("unfinished edits can be published without a completed pass or a successful rollback")
				}
				if tc.hasCheckout {
					requireCheckout(t, root, map[string]string{"base.txt": "base\n"}, []string{"unfinished.txt"})
				}
			})
		})
	}
}

func TestRunAgentPassesBudgetCompletedFamilyIsNotDeferred(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		agentDelay           time.Duration
		verifyDelay          time.Duration
		groups               int
		verifyRounds         int
		wantVerificationNote bool
	}{
		{name: "last pass returns after deadline", agentDelay: 48 * time.Minute, groups: 1, verifyRounds: 1, wantVerificationNote: true},
		{name: "more families after late pass", agentDelay: 48 * time.Minute, groups: 2, verifyRounds: 1, wantVerificationNote: true},
		{name: "last verification crosses deadline", verifyDelay: 48 * time.Minute, groups: 1, verifyRounds: 1, wantVerificationNote: true},
		{name: "more families after slow verification", verifyDelay: 48 * time.Minute, groups: 2, verifyRounds: 1, wantVerificationNote: true},
		{name: "late pass with verification disabled", agentDelay: 48 * time.Minute, groups: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				findings := []callbacks.Finding{finding("first"), finding("second")}
				req := &fanReq{findings: findings, rounds: tc.verifyRounds, verifyDelay: tc.verifyDelay, groups: []FanOutGroup{
					{Key: "skill/first", Findings: findings[:1]},
					{Key: "skill/second", Findings: findings[1:]},
				}[:tc.groups]}
				agent := &fanAgent{delay: tc.agentDelay, perCall: []*fanResult{{msg: "fix: complete first family", expl: "no change needed"}}}
				r := &PRReconciler[*fanReq, *fanResult, fanCB]{agent: agent}
				ctx := runbudget.Start(t.Context(), runbudget.Budget{Total: 55 * time.Minute, Reserve: 8 * time.Minute}, time.Now())
				outcome, err := r.runAgentPasses(ctx, nil, fanCB{}, req, findings, nil)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(outcome.remainingNote, "skill/first") {
					t.Errorf("completed family marked unfinished: %q", outcome.remainingNote)
				}
				if got, want := strings.Contains(outcome.remainingNote, "skill/second"), tc.groups > 1; got != want {
					t.Errorf("remaining families: got=%q want second=%v", outcome.remainingNote, want)
				}
				if got, want := outcome.retryNoChanges, tc.groups > 1; got != want {
					t.Errorf("retry no changes: got=%v want=%v", got, want)
				}
				if tc.wantVerificationNote && tc.groups == 1 && !strings.Contains(outcome.giveUpExplanation, "verification was cut short") {
					t.Errorf("give-up omits verification caveat: %q", outcome.giveUpExplanation)
				}
				if agent.calls != 1 || len(outcome.entries) != 1 {
					t.Fatalf("calls=%d entries=%d, want 1,1", agent.calls, len(outcome.entries))
				}
				for _, text := range []string{outcome.remainingNote, outcome.commitMessage, outcome.entries[0].summary} {
					if got := strings.Contains(text, "verification was cut short"); got != tc.wantVerificationNote {
						t.Errorf("verification interruption note: got=%q want present=%v", text, tc.wantVerificationNote)
					}
				}
			})
		})
	}
}

func TestRunAgentPassesMarginWithoutRecordedBudget(t *testing.T) {
	wt, _ := initCheckout(t, map[string]string{"base.txt": "base\n"})
	findings := []callbacks.Finding{finding("first"), finding("second")}
	req := &filteredBudgetRequest{fanReq{findings: findings, groups: []FanOutGroup{
		{Key: "skill/first", Findings: findings[:1]},
		{Key: "skill/second", Findings: findings[1:]},
	}}}
	agent := &filteredBudgetAgent{noop: true}
	r := &PRReconciler[*filteredBudgetRequest, *fanResult, callbacks.WorktreeCallbacks]{agent: agent}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	outcome, err := r.runAgentPasses(ctx, wt, clonemanager.WorktreeCallbacks(wt), req, findings, nil)
	if err != nil {
		t.Fatal(err)
	}
	if agent.calls != 1 || outcome.remainingNote != "" {
		t.Errorf("unbudgeted margin stop: calls=%d remaining=%q, want 1 and no budget retry note", agent.calls, outcome.remainingNote)
	}
}

func TestRunAgentPassesFinalizeLeavesPublicationTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		findings := []callbacks.Finding{finding("first")}
		req := &fanReq{findings: findings, waitFinalize: true, groups: []FanOutGroup{{Key: "skill/first", Findings: findings}}}
		agent := &fanAgent{delay: 47 * time.Minute, perCall: []*fanResult{{msg: "fix: complete first family"}}}
		r := &PRReconciler[*fanReq, *fanResult, fanCB]{agent: agent}
		ctx := runbudget.Start(t.Context(), runbudget.Budget{Total: 55 * time.Minute, Reserve: 8 * time.Minute}, time.Now())
		if _, err := r.runAgentPasses(ctx, nil, fanCB{}, req, findings, nil); err != nil {
			t.Fatal(err)
		}
		publicationCtx, cancel := runbudget.PublicationContext(ctx)
		defer cancel()
		deadline, _ := publicationCtx.Deadline()
		if publicationCtx.Err() != nil || time.Until(deadline) < 4*time.Minute {
			t.Errorf("slow finalizer consumed publication time: error=%v remaining=%v", publicationCtx.Err(), time.Until(deadline))
		}
	})
}

func TestRunAgentPassesParentCancellationPreservesCompletedWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wt, root := initCheckout(t, map[string]string{"base.txt": "base\n"})
		findings := []callbacks.Finding{finding("first"), finding("second")}
		req := &fanReq{findings: findings, groups: []FanOutGroup{
			{Key: "skill/first", Findings: findings[:1]},
			{Key: "skill/second", Findings: findings[1:]},
		}}
		parent, cancelRequest := context.WithCancel(t.Context())
		defer cancelRequest()
		agent := &budgetAgent{root: root, cancelRequest: cancelRequest}
		r := &PRReconciler[*fanReq, *fanResult, fanCB]{agent: agent}
		scope := &fakeScope{}
		ctx := runbudget.Start(parent, runbudget.Budget{Total: 55 * time.Minute, Reserve: 8 * time.Minute}, time.Now())
		outcome, err := r.runAgentPasses(ctx, wt, fanCB{}, req, findings, scope.begin)
		if err != nil {
			t.Fatal(err)
		}
		requireCheckout(t, root, map[string]string{"base.txt": "base\n", "finished.txt": "finished\n"}, []string{"unfinished.txt"})
		if parent.Err() != context.Canceled || agent.calls != 2 || scope.discarded != 1 {
			t.Errorf("parent=%v calls=%d discarded=%d, want canceled,2,1", parent.Err(), agent.calls, scope.discarded)
		}
		if !outcome.retryNoChanges || len(outcome.entries) != 1 || !strings.Contains(outcome.remainingNote, "skill/second") {
			t.Errorf("interrupted outcome: got=%+v want one completed pass and known unfinished second family", outcome)
		}
		if req.finalized != 1 || !errors.Is(req.finalizeErr, context.DeadlineExceeded) || req.finalizeDeadline.After(time.Now()) {
			t.Errorf("best-effort finalization: calls=%d error=%v deadline=%v, want one call with expired deadline", req.finalized, req.finalizeErr, req.finalizeDeadline)
		}
		publicationCtx, cancelPublication := runbudget.PublicationContext(ctx)
		defer cancelPublication()
		deadline, _ := publicationCtx.Deadline()
		if publicationCtx.Err() != nil || !deadline.Equal(time.Now().Add(runbudget.InterruptionBound)) {
			t.Errorf("publication after parent cancellation: error=%v deadline=%v, want live context through%v", publicationCtx.Err(), deadline, time.Now().Add(runbudget.InterruptionBound))
		}
	})
}
