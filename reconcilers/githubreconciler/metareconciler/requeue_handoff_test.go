/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metareconciler

import (
	"context"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/go-git/go-git/v5/plumbing"
)

// TestReconcileIssueRequeueHandsOff drives the handoff a bot uses to rerun an
// issue on another model: on its final attempt the agent edits the worktree and
// then asks for a requeue. That reconcile must publish nothing, so the next
// one starts from the default branch, and a later duplicate reconcile of the
// published PR must not run the agent again.
func TestReconcileIssueRequeueHandsOff(t *testing.T) {
	h := newIssueHarness(t)
	opts := []Option[*testRequest, *publishResult, struct{}]{withGiveUp(), withRetriesExhausted()}

	handOff := func(ctx context.Context) error {
		if err := writes("partial")(ctx); err != nil {
			return err
		}
		return workqueue.RequeueAfter(30 * time.Second)
	}
	final := workqueue.WithAttempt(t.Context(), workqueue.Attempt{Number: 5, Max: 5})
	err := h.reconcileErr(t, final, handOff, opts...)
	if !githubreconciler.Reschedules(err) {
		t.Fatalf("handoff reconcile: got = %v, want a requeue", err)
	}
	if h.agentCalls != 1 || h.prCreates != 0 {
		t.Errorf("handoff: agent calls, PRs created: got = %d, %d, want = 1, 0", h.agentCalls, h.prCreates)
	}
	if notes := h.notes(); len(notes) != 0 {
		t.Errorf("handoff notes: got = %q, want none", notes)
	}
	if ref, err := h.remote.Reference(plumbing.NewBranchReferenceName("test-bot/issue-123"), true); err == nil {
		t.Errorf("handoff pushed the PR branch at %s, want no push", ref.Hash())
	}

	h.verdict, h.summary = "changed", "did the thing"
	h.reconcile(t, writes("one"), opts...)
	if h.agentCalls != 2 || h.prCreates != 1 {
		t.Fatalf("successor: agent calls, PRs created: got = %d, %d, want = 2, 1", h.agentCalls, h.prCreates)
	}

	h.openPR(t, "MERGEABLE", "[]")
	h.mu.Lock()
	h.prText = h.prBodies[0]
	h.prLabels = []string{requiredLabel, readyLabel}
	h.mu.Unlock()
	h.reconcile(t, writes("two"), opts...)
	if h.agentCalls != 2 || h.prCreates != 1 {
		t.Errorf("duplicate: agent calls, PRs created: got = %d, %d, want = 2, 1", h.agentCalls, h.prCreates)
	}
}
