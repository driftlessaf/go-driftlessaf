/*
Copyright 2024 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package conformance

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/workqueue"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type ExpectedState struct {
	WorkInProgress []string
	Queued         []string
}

func checkQueue(t *testing.T, wq workqueue.Interface, es ExpectedState) ([]workqueue.ObservedInProgressKey, []workqueue.QueuedKey) {
	t.Helper()
	// Derive from t.Context() but drop cancellation: checkQueue also runs from
	// t.Cleanup, and since Go 1.24 t.Context() is canceled before cleanup runs,
	// which would fail Enumerate on backends that honor the context (e.g. gcs).
	// WithoutCancel keeps any context values while surviving that cancellation.
	wip, qd, _, err := wq.Enumerate(context.WithoutCancel(t.Context()))
	if err != nil {
		t.Fatalf("Enumerate failed: %v", err)
	}

	var l []string //nolint: prealloc
	for _, k := range wip {
		l = append(l, k.Name())
	}
	if diff := cmp.Diff(es.WorkInProgress, l); diff != "" {
		t.Fatalf("Unexpected in-progress keys (-want, +got):\n%s", diff)
	}

	l = nil //nolint: prealloc
	for _, k := range qd {
		l = append(l, k.Name())
	}
	if diff := cmp.Diff(es.Queued, l); diff != "" {
		t.Fatalf("Unexpected queued keys (-want, +got):\n%s", diff)
	}
	return wip, qd
}

type conformanceTester struct {
	t           *testing.T
	ctor        func(int) workqueue.Interface
	concurrency int
	run         func(*testing.T, func(*testing.T))
}

func (ct *conformanceTester) scenario(name string, f func(context.Context, *testing.T, workqueue.Interface)) {
	ct.t.Run(name, func(t *testing.T) {
		ct.run(t, func(t *testing.T) {
			wq := ct.ctor(ct.concurrency)
			if wq == nil {
				t.Fatal("NewWorkQueue returned nil")
			}
			// For conformance, we always expect the queue to start empty, but drain
			// it because a durable queue will bleed across tests.
			if err := drain(t, wq); err != nil {
				t.Fatalf("Drain failed: %v", err)
			}

			_, _ = checkQueue(t, wq, ExpectedState{})

			t.Cleanup(func() {
				if err := drain(t, wq); err != nil {
					t.Fatalf("Drain failed: %v", err)
				}

				// Ensure we return to an empty queue.
				_, _ = checkQueue(t, wq, ExpectedState{})
			})

			f(t.Context(), t, wq)
		})
	})
}

func TestOwner(t *testing.T, ctor func(string) workqueue.Interface) {
	const identity = "conformance-test"
	wq := ctor(identity)
	if wq == nil {
		t.Fatal("NewWorkQueue returned nil")
	}
	if got := wq.Identity(); got != identity {
		t.Errorf("Identity() = %q, want %q", got, identity)
	}
	if err := drain(t, wq); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}
	t.Cleanup(func() {
		if err := drain(t, wq); err != nil {
			t.Fatalf("Drain failed: %v", err)
		}
	})

	if err := wq.Queue(t.Context(), "owner-conformance", workqueue.Options{}); err != nil {
		t.Fatalf("Queue failed: %v", err)
	}
	_, queued := checkQueue(t, wq, ExpectedState{Queued: []string{"owner-conformance"}})
	owned, err := queued[0].Start(t.Context())
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	inProgress, _ := checkQueue(t, wq, ExpectedState{WorkInProgress: []string{"owner-conformance"}})
	if got := inProgress[0].Owner(); got != identity {
		t.Errorf("Owner() = %q, want %q", got, identity)
	}
	if err := owned.Complete(t.Context()); err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
}

func TestSemantics(t *testing.T, ctor func(int) workqueue.Interface, opts ...Option) {
	ct := newConformanceTester(t, ctor, 5, opts)

	// Use this, which the implementations can adjust to a suitable delay.
	delay := workqueue.BackoffPeriod

	// Cap the maximum backoff to 2x the delay, so that tests run in a
	// reasonable amount of time.
	workqueue.MaximumBackoffPeriod = 2 * delay

	ct.scenario("simple queue ordering", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue a key!
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// After we queue something, we should have one thing queued.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Queue another key, it should appear after the first.
		time.Sleep(1 * time.Millisecond) // Ensure a diff timestamp.
		if err := wq.Queue(ctx, "bar", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// After we queue something, we should have two things queued.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo", "bar"},
		})
	})

	ct.scenario("queue more than concurrency limit", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue more keys than the limit, and then check that we only return the
		// expected number of keys (the limit).
		for i := range 5 * ct.concurrency {
			time.Sleep(1 * time.Millisecond)
			if err := wq.Queue(ctx, fmt.Sprintf("key-%d", i), workqueue.Options{}); err != nil {
				t.Fatalf("Queue failed: %v", err)
			}
		}

		// Now we should see the limit number of keys.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"key-0", "key-1", "key-2", "key-3", "key-4"},
		})
	})

	ct.scenario("simple deduplication", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue a key!
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// After we queue something, we should have one thing queued.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Queue the same key!
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// We should see exactly the same result.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	ct.scenario("priority ordering", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue a key!
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			// No priority.
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// After we queue something, we should have one thing queued.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Queue another key, it should appear after the first.
		time.Sleep(1 * time.Millisecond) // Ensure a diff timestamp.
		if err := wq.Queue(ctx, "bar", workqueue.Options{
			// No priority
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// After we queue something, we should have two things queued.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo", "bar"},
		})

		// Queue the same key, but with a high priority.
		if err := wq.Queue(ctx, "bar", workqueue.Options{
			Priority: 1000,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// After queuing with a higher priority, we should see the order flip.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"bar", "foo"},
		})

		// Queue the first key, but with the same high priority.
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			Priority: 1000,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// The order should flip back.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo", "bar"},
		})

		// Queue the second key, but with an even higher priority.
		if err := wq.Queue(ctx, "bar", workqueue.Options{
			Priority: 1001,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// The order should flip again.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"bar", "foo"},
		})
	})

	ct.scenario("start and complete with context check", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue a key!
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// After we queue something, we should have one thing queued.
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Start processing the first key.
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// Check that the key is now in progress.
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
		})

		// Check that we have a context that's live!
		select {
		case <-owned.Context().Done():
			t.Fatal("Context shouldn't complete yet!")
		default:
			// Good!
		}

		// Complete the first key.
		if err := owned.Complete(ctx); err != nil {
			t.Fatalf("Complete failed: %v", err)
		}

		// Check that the context was canceled.
		select {
		case <-owned.Context().Done():
			// Good!
		default:
			t.Fatal("Context should have completed!")
		}

		// Check that the queue is now empty.
		_, _ = checkQueue(t, wq, ExpectedState{})
	})

	ct.scenario("start and requeue", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue a key!
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// Queue a second key.
		time.Sleep(1 * time.Millisecond) // Ensure a diff timestamp.
		if err := wq.Queue(ctx, "bar", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// We should have both keys queued.
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo", "bar"},
		})

		// Start processing the first key.
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// Check that the key is now in progress.
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
			Queued:         []string{"bar"},
		})

		// Requeue the in-progress key.
		if err := owned.Requeue(ctx); err != nil {
			t.Fatalf("Requeue failed: %v", err)
		}

		// Check that the key is back in the queue, but after the other key.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"bar", "foo"},
		})
	})

	ct.scenario("start and queue", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue a key!
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// We should have the key queued.
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Start processing the first key.
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// Queue the in-progress key.
		if err := wq.Queue(ctx, owned.Name(), workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// Check that the key is queued and in-progress.
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
			Queued:         []string{"foo"},
		})
	})

	ct.scenario("concurrent starts of one key: one claims it, the other loses the claim", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		// Two dispatchers listing the queue see the same queued key.
		_, first := checkQueue(t, wq, ExpectedState{Queued: []string{"foo"}})
		_, second := checkQueue(t, wq, ExpectedState{Queued: []string{"foo"}})

		owned, err := first[0].Start(ctx)
		if err != nil {
			t.Fatalf("first Start failed: %v", err)
		}
		if _, err := second[0].Start(ctx); !errors.Is(err, workqueue.ErrClaimLost) {
			t.Errorf("second Start: got = %v, want = an error wrapping workqueue.ErrClaimLost", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{WorkInProgress: []string{"foo"}})

		if err := owned.Complete(ctx); err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})
	})

	ct.scenario("starting a key another dispatcher already completed loses the claim", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, first := checkQueue(t, wq, ExpectedState{Queued: []string{"foo"}})
		_, second := checkQueue(t, wq, ExpectedState{Queued: []string{"foo"}})

		owned, err := first[0].Start(ctx)
		if err != nil {
			t.Fatalf("first Start failed: %v", err)
		}
		if err := owned.Complete(ctx); err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		if _, err := second[0].Start(ctx); !errors.Is(err, workqueue.ErrClaimLost) {
			t.Errorf("Start after completion: got = %v, want = an error wrapping workqueue.ErrClaimLost", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})
	})

	ct.scenario("a key queued while it runs stays queued until the run settles", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd := checkQueue(t, wq, ExpectedState{Queued: []string{"foo"}})
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// New input arrives while the key runs.
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
			Queued:         []string{"foo"},
		})

		// It cannot be claimed while the earlier run holds the key, and the
		// failed claim must not drop the new input.
		if _, err := qd[0].Start(ctx); !errors.Is(err, workqueue.ErrClaimLost) {
			t.Errorf("Start while running: got = %v, want = an error wrapping workqueue.ErrClaimLost", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
			Queued:         []string{"foo"},
		})

		// Once the run settles, the queued input is claimable.
		if err := owned.Complete(ctx); err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		_, qd = checkQueue(t, wq, ExpectedState{Queued: []string{"foo"}})
		owned, err = qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start after settle failed: %v", err)
		}
		if err := owned.Complete(ctx); err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})
	})

	ct.scenario("start queue and requeue with priority", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue a key with a high priority.
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			Priority: 1000,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// Queue a second key with a low priority.
		time.Sleep(1 * time.Millisecond) // Ensure a diff timestamp.
		if err := wq.Queue(ctx, "bar", workqueue.Options{
			// No priority
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// We should have the key queued.
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo", "bar"},
		})

		// Start processing the high-priority key.
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// Requeue the in-progress high-priority key.
		// This will add backoff NotBefore.
		if err := owned.Requeue(ctx); err != nil {
			t.Fatalf("Requeue failed: %v", err)
		}

		// Check that "foo" has disappeared because it now has a NotBefore
		// set due to the backoff of the requeue.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"bar"},
		})

		// Sleep for the backoff period.
		time.Sleep(workqueue.BackoffPeriod)

		// Now "foo" should be back and before "bar" because it has a higher
		// priority.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo", "bar"},
		})
	})

	// A requeue writes the priority back onto the key. Whatever representation a
	// backend uses, it has to stay comparable with what Queue writes, or the
	// max-wins merge below silently stops working for requeued keys.
	ct.scenario("requeue keeps priority comparable for dedup", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		if err := wq.Queue(ctx, "foo", workqueue.Options{Priority: 50}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// Requeue carrying the priority forward, as the dispatcher does for a
		// reconciler-requested requeue.
		if err := owned.RequeueWithOptions(ctx, workqueue.Options{
			Priority: 50,
			Delay:    time.Minute,
		}); err != nil {
			t.Fatalf("RequeueWithOptions failed: %v", err)
		}

		// A fresh event at a higher priority must still escalate the key.
		if err := wq.Queue(ctx, "foo", workqueue.Options{Priority: 100}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		state, err := wq.Get(ctx, "foo")
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		if state.Priority != 100 {
			t.Errorf("Get(foo).Priority = %d after requeue at 50 then Queue at 100, want 100", state.Priority)
		}
	})

	ct.scenario("simple not before", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue a key with NotBefore.
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			NotBefore: time.Now().UTC().Add(delay),
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// The queue should appear empty.
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Sleep for the NotBefore delay.
		time.Sleep(delay)

		// The queue should now have the key.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Queue the same key again with a NotBefore.
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			NotBefore: time.Now().UTC().Add(delay),
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// The queue should still have the key because the earlier NotBefore won.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	ct.scenario("queue not before with priorities", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue the first key without NotBefore or Priority
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			// No NotBefore or Priority
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// The queue should have the key.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Queue a second key with a short NotBefore and higher Priority
		if err := wq.Queue(ctx, "bar", workqueue.Options{
			NotBefore: time.Now().UTC().Add(delay),
			Priority:  1000,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// Initially the queue doesn't show the key
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Sleep for the NotBefore delay.
		time.Sleep(delay)

		// Now the second key appears and jumps the queue.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"bar", "foo"},
		})
	})

	ct.scenario("requeue doesn't reset not before", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Test that lowest (earliest) NotBefore wins when merging.
		// Queue a key with a long NotBefore delay.
		longDelay := 10 * workqueue.BackoffPeriod
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			NotBefore: time.Now().UTC().Add(longDelay),
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// The queue should be empty (long delay not passed).
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Queue the same key again with a shorter NotBefore delay.
		shortDelay := workqueue.BackoffPeriod
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			NotBefore: time.Now().UTC().Add(shortDelay),
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// The queue should still be empty (short delay not passed yet).
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Sleep for the short delay.
		time.Sleep(shortDelay)

		// Now the key should show as queued (short delay won over long delay).
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	ct.scenario("requeue not before is a floor", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// A NotBeforeFloor requeue cannot be undercut by a subsequent Queue:
		// incoming enqueues coalesce onto the floor instead of pulling the key
		// forward. (This is the inverse of "requeue doesn't reset not before".)
		floorDelay := workqueue.BackoffPeriod

		// Leading edge: a fresh key is immediately eligible.
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Process it, then requeue with a floored NotBefore floorDelay out.
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
		})
		if err := owned.RequeueWithOptions(ctx, workqueue.Options{
			Delay:          floorDelay,
			NotBeforeFloor: true,
		}); err != nil {
			t.Fatalf("RequeueWithOptions failed: %v", err)
		}

		// Not eligible yet (floor not reached).
		_, _ = checkQueue(t, wq, ExpectedState{})

		// A fresh enqueue with no NotBefore must NOT pull the key earlier than
		// the floor; it is coalesced onto the existing entry.
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})

		// After the floor passes, the (single) key becomes eligible.
		time.Sleep(floorDelay)
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	ct.scenario("queue with floor is honored", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Options.NotBeforeFloor is honored on a direct Queue (not only on
		// requeue), consistently across backends.
		floorDelay := workqueue.BackoffPeriod
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			NotBefore:      time.Now().UTC().Add(floorDelay),
			NotBeforeFloor: true,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		// Not eligible, and a plain enqueue cannot undercut the floor.
		_, _ = checkQueue(t, wq, ExpectedState{})
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})
		// Eligible once the floor passes.
		time.Sleep(floorDelay)
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	ct.scenario("a later floor extends the floor", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Floor-vs-floor merging takes the later not-before.
		shortDelay := workqueue.BackoffPeriod
		longDelay := 3 * workqueue.BackoffPeriod
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			NotBefore:      time.Now().UTC().Add(shortDelay),
			NotBeforeFloor: true,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})
		// A later floor pushes the entry further out.
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			NotBefore:      time.Now().UTC().Add(longDelay),
			NotBeforeFloor: true,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		// Past the short delay it is still not eligible (the floor moved out).
		time.Sleep(shortDelay)
		_, _ = checkQueue(t, wq, ExpectedState{})
		// Past the long delay it becomes eligible.
		time.Sleep(longDelay)
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	ct.scenario("plain requeue clears the floor", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// After a floored requeue, a subsequent non-floor requeue drops the floor,
		// so a fresh enqueue can undercut the key again.
		floorDelay := workqueue.BackoffPeriod
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Floor it.
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if err := owned.RequeueWithOptions(ctx, workqueue.Options{
			Delay:          floorDelay,
			NotBeforeFloor: true,
		}); err != nil {
			t.Fatalf("RequeueWithOptions failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Wait out the floor, then requeue WITHOUT a floor.
		time.Sleep(floorDelay)
		_, qd = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
		owned, err = qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if err := owned.RequeueWithOptions(ctx, workqueue.Options{Delay: floorDelay}); err != nil {
			t.Fatalf("RequeueWithOptions failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})

		// The floor is gone, so a plain enqueue undercuts it and the key is
		// eligible immediately.
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	ct.scenario("incoming floor replaces a non-floor entry", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// An incoming floor wins outright over a non-floored entry (rather than
		// max-ing with it): a non-floored NotBefore is undercuttable anyway, so it
		// can be pulled to the floor.
		shortDelay := workqueue.BackoffPeriod
		longDelay := 3 * workqueue.BackoffPeriod

		// Non-floored entry far out.
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			NotBefore: time.Now().UTC().Add(longDelay),
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})

		// A floor with a SHORTER not-before replaces it (pulled forward), and the
		// entry becomes floored.
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			NotBefore:      time.Now().UTC().Add(shortDelay),
			NotBeforeFloor: true,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})

		// A plain enqueue can no longer undercut it (it is now a floor).
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})

		// It fires at the short floor, well before the original long not-before.
		time.Sleep(shortDelay)
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	ct.scenario("incoming floor replaces a non-floor entry on requeue", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Same rule via the requeue-collision path: a floored requeue replaces a
		// non-floored queued entry left by a concurrent enqueue (dual state).
		shortDelay := workqueue.BackoffPeriod
		longDelay := 3 * workqueue.BackoffPeriod

		if err := wq.Queue(ctx, "foo", workqueue.Options{Priority: 1}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// While in progress, a non-floored enqueue lands far out (dual state).
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			NotBefore: time.Now().UTC().Add(longDelay),
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// The in-progress key requeues with a shorter floor, which must win over
		// the queued non-floored entry.
		if err := owned.RequeueWithOptions(ctx, workqueue.Options{
			Delay:          shortDelay,
			NotBeforeFloor: true,
		}); err != nil {
			t.Fatalf("RequeueWithOptions failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Fires at the short floor, not the long non-floored time.
		time.Sleep(shortDelay)
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	ct.scenario("requeuing a priority task has backoff", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue a key without NotBefore set, but with a Priority
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			Priority: 1000,
			// No NotBefore.
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// The queue should have the key.
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Start processing the first key.
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// The key should now be in progress
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
		})

		// Requeue the key.
		if err := owned.Requeue(ctx); err != nil {
			t.Fatalf("Requeue failed: %v", err)
		}

		// The key shouldn't appear until the backoff period has passed.
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Sleep for the backoff period.
		time.Sleep(workqueue.BackoffPeriod)

		// Now the key should show as queued.
		_, qd = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Start processing the key again.
		owned, err = qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// The key should now be in progress
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
		})

		// Requeue the key.
		if err := owned.Requeue(ctx); err != nil {
			t.Fatalf("Requeue failed: %v", err)
		}

		// The key shouldn't appear until 2x the backoff period has passed.
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Sleep for the backoff period.
		time.Sleep(workqueue.BackoffPeriod)

		// The key shouldn't appear until 2x the backoff period has passed.
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Sleep for the backoff period AGAIN.
		time.Sleep(workqueue.BackoffPeriod)

		// Now the key should show as queued.
		_, qd = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Start processing the key a final time.
		owned, err = qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// The key should now be in progress
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
		})

		// Requeue the key.
		if err := owned.Requeue(ctx); err != nil {
			t.Fatalf("Requeue failed: %v", err)
		}

		// The key shouldn't appear until 2x the backoff period has passed
		// because we capped the maximum backoff at 2x.
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Sleep for the backoff period.
		time.Sleep(2 * workqueue.BackoffPeriod)

		// Now the key should show as queued.
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	ct.scenario("get key states", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Test getting a nonexistent key
		_, err := wq.Get(ctx, "nonexistent")
		if err == nil {
			t.Fatal("error for nonexistent key: got = nil, want = non-nil")
		}
		st, ok := status.FromError(err)
		if !ok || st.Code() != codes.NotFound {
			t.Fatalf("gRPC error: got = %v, want = NotFound", err)
		}

		// Queue a key
		if err := wq.Queue(ctx, "test-key", workqueue.Options{
			Priority: 100,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// Get the queued key
		state, err := wq.Get(ctx, "test-key")
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		if state.Key != "test-key" {
			t.Errorf("key: got = %q, want = %q", state.Key, "test-key")
		}
		if state.Status != workqueue.KeyState_QUEUED {
			t.Errorf("status: got = %v, want = %v", state.Status, workqueue.KeyState_QUEUED)
		}
		if state.Priority != 100 {
			t.Errorf("priority: got = %v, want = %v", state.Priority, 100)
		}
		if state.QueuedTime == 0 {
			t.Error("queued time: got = 0, want = non-zero")
		}

		// Start processing the key
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"test-key"},
		})
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// Get the in-progress key
		state, err = wq.Get(ctx, "test-key")
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		if state.Key != "test-key" {
			t.Errorf("key: got = %q, want = %q", state.Key, "test-key")
		}
		if state.Status != workqueue.KeyState_IN_PROGRESS {
			t.Errorf("status: got = %v, want = %v", state.Status, workqueue.KeyState_IN_PROGRESS)
		}

		// Complete the key
		if err := owned.Complete(ctx); err != nil {
			t.Fatalf("Complete failed: %v", err)
		}

		// Key should not be found after completion
		_, err = wq.Get(ctx, "test-key")
		if err == nil {
			t.Fatal("error for completed key: got = nil, want = non-nil")
		}
		st, ok = status.FromError(err)
		if !ok || st.Code() != codes.NotFound {
			t.Fatalf("gRPC error: got = %v, want = NotFound", err)
		}
	})

	ct.scenario("queued and in-progress", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Add the key as queued
		if err := wq.Queue(ctx, "test-key", workqueue.Options{
			Priority: 100,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		checkQueue(t, wq, ExpectedState{
			Queued: []string{"test-key"},
		})

		// Start processing the key
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"test-key"},
		})
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// While that's running, queue it again
		if err := wq.Queue(ctx, "test-key", workqueue.Options{
			Priority: 100,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// Check that it's still queued and in-progress
		checkQueue(t, wq, ExpectedState{
			Queued:         []string{"test-key"},
			WorkInProgress: []string{"test-key"},
		})
		// Check that IN_PROGRESS takes precedence over QUEUED
		state, err := wq.Get(ctx, "test-key")
		if err != nil {
			t.Fatalf("Get failed: %v", err)
		}
		if state.Key != "test-key" {
			t.Errorf("key: got = %q, want = %q", state.Key, "test-key")
		}
		if state.Status != workqueue.KeyState_IN_PROGRESS {
			t.Errorf("status: got = %v, want = %v", state.Status, workqueue.KeyState_IN_PROGRESS)
		}

		// Complete the key
		if err := owned.Complete(ctx); err != nil {
			t.Fatalf("Complete failed: %v", err)
		}

		// Key should not be found after completion
		checkQueue(t, wq, ExpectedState{
			Queued: []string{"test-key"},
		})
	})
}

// TestBackoffDelay verifies the Options.BackoffDelay failure-retry primitive:
// it defers a requeued key by the given duration, preserves the attempt count
// (unlike Options.Delay, which resets it), and applies regardless of priority.
func TestBackoffDelay(t *testing.T, ctor func(int) workqueue.Interface, opts ...Option) {
	ct := newConformanceTester(t, ctor, 5, opts)

	delay := workqueue.BackoffPeriod

	// Cap the maximum backoff to 2x the delay, so that tests run in a
	// reasonable amount of time.
	workqueue.MaximumBackoffPeriod = 2 * delay

	ct.scenario("backoff delay defers requeue regardless of priority", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// No priority: the standard priority backoff branch would NOT fire, so a
		// plain requeue makes the key immediately eligible. BackoffDelay must
		// still defer it.
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
		})

		// Requeue with a backoff delay; the key must disappear until it passes.
		if err := owned.RequeueWithOptions(ctx, workqueue.Options{BackoffDelay: delay}); err != nil {
			t.Fatalf("RequeueWithOptions failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Sleep past the offset with margin: a bare delay is borderline and the
		// visibility check can race NotBefore under parallel-test load.
		time.Sleep(2 * delay)
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})

	for _, twin := range []bool{false, true} {
		ct.scenario(fmt.Sprintf("protected backoff preserves attempts with queued twin=%t", twin), func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
			const key = "protected-backoff"
			if err := wq.Queue(ctx, key, workqueue.Options{}); err != nil {
				t.Fatalf("Queue(%q) returned %v, want nil", key, err)
			}
			var owned workqueue.OwnedInProgressKey
			for attempt := range 3 {
				_, queued := checkQueue(t, wq, ExpectedState{Queued: []string{key}})
				var err error
				owned, err = queued[0].Start(ctx)
				if err != nil {
					t.Fatalf("Start(%q) returned %v, want nil", key, err)
				}
				if got := owned.GetAttempts(); got != attempt+1 {
					t.Fatalf("GetAttempts(%q) returned %d, want %d", key, got, attempt+1)
				}
				if attempt < 2 {
					if err := owned.Requeue(ctx); err != nil {
						t.Fatalf("Requeue(%q) returned %v, want nil", key, err)
					}
				}
			}
			if twin {
				if err := wq.Queue(ctx, key, workqueue.Options{}); err != nil {
					t.Fatalf("Queue(%q, during callback) returned %v, want nil", key, err)
				}
			}
			if err := owned.RequeueWithOptions(ctx, workqueue.Options{BackoffDelay: delay, NotBeforeFloor: true}); err != nil {
				t.Fatalf("RequeueWithOptions(%q, protected backoff) returned %v, want nil", key, err)
			}
			before, err := wq.Get(ctx, key)
			if err != nil || before.GetAttempts() != 3 {
				t.Fatalf("Get(%q, protected backoff) returned (%v, %v), want attempts=3", key, before, err)
			}
			if err := wq.Queue(ctx, key, workqueue.Options{}); err != nil {
				t.Fatalf("Queue(%q, during backoff) returned %v, want nil", key, err)
			}
			after, err := wq.Get(ctx, key)
			if err != nil || after.GetAttempts() != 3 || after.GetNotBeforeTime() != before.GetNotBeforeTime() {
				t.Fatalf("Get(%q, after enqueue) returned (%v, %v), want attempts=3 and not-before=%d", key, after, err, before.GetNotBeforeTime())
			}
			waitCtx, cancel := context.WithTimeout(ctx, delay+30*time.Second)
			defer cancel()
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				_, queued, _, err := wq.Enumerate(waitCtx)
				if err != nil {
					t.Fatalf("Enumerate(%q, waiting for retry) returned %v, want nil", key, err)
				}
				if len(queued) != 0 {
					owned, err := queued[0].Start(ctx)
					if err != nil {
						t.Fatalf("Start(%q, after backoff) returned %v, want nil", key, err)
					}
					if got := owned.GetAttempts(); got != 4 {
						t.Errorf("GetAttempts(%q, after backoff) returned %d, want 4", key, got)
					}
					if err := owned.Complete(ctx); err != nil {
						t.Fatalf("Complete(%q) returned %v, want nil", key, err)
					}
					break
				}
				select {
				case <-waitCtx.Done():
					t.Fatalf("Enumerate(%q, after backoff) returned no key, want eligible retry: %v", key, waitCtx.Err())
				case <-ticker.C:
				}
			}
		})
	}

	ct.scenario("an enqueue that cuts a backoff short resets attempts", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// New input for a key backing off from a failure runs it promptly,
		// and as a fresh start: a key whose events keep arriving would
		// otherwise spend its whole retry budget within seconds and be
		// dead-lettered.
		if err := wq.Queue(ctx, "foo", workqueue.Options{Priority: 100}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if err := owned.RequeueWithOptions(ctx, workqueue.Options{BackoffDelay: 10 * delay}); err != nil {
			t.Fatalf("RequeueWithOptions failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})

		if err := wq.Queue(ctx, "foo", workqueue.Options{Priority: 100}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
		owned, err = qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if got := owned.GetAttempts(); got != 1 {
			t.Errorf("attempt count after an enqueue cut the backoff short: got = %d, want = 1", got)
		}
		if err := owned.Complete(ctx); err != nil {
			t.Fatalf("Complete failed: %v", err)
		}
	})

	ct.scenario("backoff delay preserves attempts so dead-letter stays reachable", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Drive the attempt count up via a plain (failure) requeue, then use a
		// BackoffDelay requeue and confirm the count keeps climbing rather than
		// resetting to zero. A reset would make attempts >= maxRetry unreachable
		// and let a poison key retry forever.
		if err := wq.Queue(ctx, "foo", workqueue.Options{Priority: 1000}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Attempt 1.
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if got := owned.GetAttempts(); got != 1 {
			t.Fatalf("attempt count: got = %d, want = 1", got)
		}

		// Plain requeue (failure path): increments attempts, applies priority
		// backoff, so wait it out with margin (2*delay is the MaximumBackoffPeriod
		// ceiling; a bare period is borderline and flakes under parallel-test load).
		if err := owned.Requeue(ctx); err != nil {
			t.Fatalf("Requeue failed: %v", err)
		}
		time.Sleep(2 * delay)
		_, qd = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Attempt 2.
		owned, err = qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if got := owned.GetAttempts(); got != 2 {
			t.Fatalf("attempt count: got = %d, want = 2", got)
		}

		// BackoffDelay requeue: MUST preserve the attempt count (unlike Delay).
		if err := owned.RequeueWithOptions(ctx, workqueue.Options{BackoffDelay: delay}); err != nil {
			t.Fatalf("RequeueWithOptions failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})
		time.Sleep(2 * delay)
		_, qd = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Attempt 3: count climbed through the BackoffDelay requeue.
		owned, err = qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if got := owned.GetAttempts(); got != 3 {
			t.Fatalf("attempt count after backoff requeue: got = %d, want = 3 (attempts must not reset)", got)
		}

		// Clean up: dead-letter the key (proves the cutoff path is usable).
		if err := owned.Deadletter(ctx); err != nil {
			t.Fatalf("Deadletter failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})
	})
}

func drain(t *testing.T, wq workqueue.Interface) error {
	t.Helper()
	// Match checkQueue: derive from t.Context() but drop cancellation, so drain
	// works from t.Cleanup, where since Go 1.24 t.Context() is already canceled.
	return drainContext(context.WithoutCancel(t.Context()), wq)
}

// drainContext starts and completes every key in wq until it is empty, or
// ctx ends.
func drainContext(ctx context.Context, wq workqueue.Interface) error {
	for {
		wip, qd, _, err := wq.Enumerate(ctx)
		if err != nil {
			return fmt.Errorf("enumerate failed: %w", err)
		}
		if len(wip) == 0 && len(qd) == 0 {
			return nil
		}
		for _, k := range wip {
			if err := k.Requeue(ctx); err != nil {
				return fmt.Errorf("requeue failed: %w", err)
			}
		}
		for _, k := range qd {
			owned, err := k.Start(ctx)
			if err != nil {
				return fmt.Errorf("start failed: %w", err)
			}
			if err := owned.Complete(ctx); err != nil {
				return fmt.Errorf("complete failed: %w", err)
			}
		}
	}
}

// TestMaxRetry tests the max retry functionality with Fail method
func TestMaxRetry(t *testing.T, ctor func(int) workqueue.Interface, opts ...Option) {
	ct := newConformanceTester(t, ctor, 5, opts)

	// Use this, which the implementations can adjust to a suitable delay.
	delay := workqueue.BackoffPeriod

	// Cap the maximum backoff to 2x the delay, so that tests run in a
	// reasonable amount of time.
	workqueue.MaximumBackoffPeriod = 2 * delay

	ct.scenario("max retry limit with fail", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		// Queue a key with a priority
		if err := wq.Queue(ctx, "foo", workqueue.Options{
			Priority: 1000,
		}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}

		// The queue should have the key.
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Start processing the key
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// The key should now be in progress
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
		})

		// Get the initial attempt count, should be 1
		attempts := owned.GetAttempts()
		if attempts != 1 {
			t.Fatalf("attempt count: got = %d, want = 1", attempts)
		}

		// Requeue the key to increment the retry count
		if err := owned.Requeue(ctx); err != nil {
			t.Fatalf("Requeue failed: %v", err)
		}

		// The key shouldn't appear until the backoff period has passed.
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Sleep for the backoff period.
		time.Sleep(workqueue.BackoffPeriod)

		// Now the key should show as queued.
		_, qd = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})

		// Start processing the key again
		owned, err = qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// The key should now be in progress
		_, _ = checkQueue(t, wq, ExpectedState{
			WorkInProgress: []string{"foo"},
		})

		// Get the attempt count, should now be 2
		attempts = owned.GetAttempts()
		if attempts != 2 {
			t.Fatalf("attempt count: got = %d, want = 2", attempts)
		}

		// Now fail the key instead of requeuing it
		if err := owned.Deadletter(ctx); err != nil {
			t.Fatalf("Fail failed: %v", err)
		}

		// After failing the task, it should be removed from both queued and in-progress
		_, _ = checkQueue(t, wq, ExpectedState{})

		// Make sure it doesn't show up again even after waiting
		time.Sleep(2 * workqueue.BackoffPeriod)
		_, _ = checkQueue(t, wq, ExpectedState{})
	})

	ct.scenario("dead-lettering absorbs a copy queued during the final attempt", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		// OptionsDeadletterer is optional, and without it
		// DeadletterWithOptions falls back to a plain Deadletter that
		// keeps the queued copy.
		if _, ok := owned.(workqueue.OptionsDeadletterer); !ok {
			t.Skip("queue does not implement workqueue.OptionsDeadletterer")
		}

		// A producer enqueues the key while its last attempt runs. If the
		// copy outlived the dead-letter, its next claim would start a fresh
		// retry budget.
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue during the final attempt failed: %v", err)
		}
		if err := workqueue.DeadletterWithOptions(ctx, owned, workqueue.DeadletterOptions{AbsorbQueued: true}); err != nil {
			t.Fatalf("DeadletterWithOptions failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{})
	})

	ct.scenario("a plain dead-letter keeps a copy queued during the attempt", func(ctx context.Context, t *testing.T, wq workqueue.Interface) {
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue failed: %v", err)
		}
		_, qd := checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
		owned, err := qd[0].Start(ctx)
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// A permanent error dead-letters a key with budget left. An event
		// queued during that attempt may carry the fix, so it must run.
		if err := wq.Queue(ctx, "foo", workqueue.Options{}); err != nil {
			t.Fatalf("Queue during the attempt failed: %v", err)
		}
		if err := owned.Deadletter(ctx); err != nil {
			t.Fatalf("Deadletter failed: %v", err)
		}
		_, _ = checkQueue(t, wq, ExpectedState{
			Queued: []string{"foo"},
		})
	})
}
