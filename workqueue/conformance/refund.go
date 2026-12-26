/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package conformance

import (
	"context"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/workqueue"
)

// TestRefundAttempt checks that a refund preserves earlier failures and
// allows the interrupted attempt to run again with the same attempt number.
func TestRefundAttempt(t *testing.T, ctor func(int) workqueue.Interface, opts ...Option) {
	ct := newConformanceTester(t, ctor, 1, opts)
	for _, tt := range []struct {
		name          string
		priorFailures int
		priority      int64
		opts          workqueue.Options
		wantAttempts  int32
		wantDelay     time.Duration
	}{
		{name: "first attempt", opts: workqueue.Options{RefundAttempt: true}},
		{name: "earlier failures", priorFailures: 3, opts: workqueue.Options{RefundAttempt: true}, wantAttempts: 3},
		{name: "priority backoff uses refunded count", priority: 100, opts: workqueue.Options{Priority: 100, RefundAttempt: true}},
		{name: "explicit backoff preserves earlier failures", priorFailures: 3, opts: workqueue.Options{RefundAttempt: true, BackoffDelay: time.Minute}, wantAttempts: 3, wantDelay: time.Minute},
		{name: "periodic delay resets earlier failures", priorFailures: 3, opts: workqueue.Options{RefundAttempt: true, Delay: time.Minute}, wantDelay: time.Minute},
		{name: "backoff takes precedence over periodic delay", priorFailures: 3, opts: workqueue.Options{RefundAttempt: true, BackoffDelay: time.Minute, Delay: 2 * time.Minute}, wantAttempts: 3, wantDelay: time.Minute},
	} {
		ct.scenario(tt.name, func(ctx context.Context, t *testing.T, queue workqueue.Interface) {
			const key = "interrupted"
			if err := queue.Queue(ctx, key, workqueue.Options{Priority: tt.priority}); err != nil {
				t.Fatal(err)
			}
			var started time.Time
			for attempt := range tt.priorFailures + 1 {
				_, queued := checkQueue(t, queue, ExpectedState{Queued: []string{key}})
				owned, err := queued[0].Start(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if got := owned.GetAttempts(); got != attempt+1 {
					t.Fatalf("attempts: got = %d, want = %d", got, attempt+1)
				}
				opts := workqueue.Options{}
				if attempt == tt.priorFailures {
					opts = tt.opts
				}
				started = time.Now()
				if err := owned.RequeueWithOptions(ctx, opts); err != nil {
					t.Fatal(err)
				}
			}
			state, err := queue.Get(ctx, key)
			if err != nil || state.GetStatus() != workqueue.KeyState_QUEUED || state.GetAttempts() != tt.wantAttempts {
				t.Fatalf("refunded state: got = (%v, %v), want queued with %d attempts", state, err, tt.wantAttempts)
			}
			if tt.wantDelay > 0 || tt.priority > 0 {
				notBefore := time.Unix(state.GetNotBeforeTime(), 0)
				lo, hi := started.Add(tt.wantDelay).Truncate(time.Second), time.Now().Add(tt.wantDelay)
				if notBefore.Before(lo) || notBefore.After(hi) {
					t.Errorf("not-before: got = %v, want in [%v, %v]", notBefore, lo, hi)
				}
			}
			if tt.wantDelay > 0 {
				// New input clears the pending delay so the suite can clean up
				// without waiting for a real clock, including on durable queues.
				if err := queue.Queue(ctx, key, workqueue.Options{}); err != nil {
					t.Fatal(err)
				}
			}
			_, queued := checkQueue(t, queue, ExpectedState{Queued: []string{key}})
			owned, err := queued[0].Start(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := owned.GetAttempts(), int(tt.wantAttempts)+1; tt.wantDelay == 0 && got != want {
				t.Errorf("retry attempt: got = %d, want = %d", got, want)
			}
			if err := owned.Complete(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}
