/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package conformance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"chainguard.dev/driftlessaf/workqueue"
)

// ContentionOptions sizes TestContention. A zero field takes the small
// default, which runs in seconds against an in-memory queue.
type ContentionOptions struct {
	// Instances is how many independent instances claim keys concurrently.
	// Defaults to 4.
	Instances int

	// Keys is how many distinct keys each scenario enqueues. Defaults to 200.
	Keys int
}

const (
	// contentionPoll paces a claimer whose listing had nothing to start.
	contentionPoll = 100 * time.Millisecond

	// contentionStall is how long the claimers go without starting or
	// finishing any key, past a scenario's backoff, before the suite gives up
	// on the keys still unfinished.
	contentionStall = 30 * time.Second

	// contentionHold is the longest a run that enqueued its key again waits
	// for a claimer listing taken after that enqueue to try the key and lose.
	// A run that waits this long without one fails the scenario, as it never
	// tested a second claim against a held key.
	contentionHold = 30 * time.Second

	// contentionCall bounds each backend call of a run, so that a stuck one
	// can't keep the suite from noticing a stall and cleaning up.
	contentionCall = 2 * time.Minute
	// contentionDrain bounds emptying the queue before and after a run, so
	// that a backend failing that way fails the test rather than hanging it.
	contentionDrain = 15 * time.Minute
)

// TestContention checks that a key never runs in two places at once, and that
// no enqueue is lost, while several dispatchers race to claim every key. A
// key may run again after a run that already covered it: consumers are
// idempotent, so only concurrent runs and lost work are failures. Races of a
// single key against a single rival pass where real ones at volume do not, so
// every key here is contended by all instances at once, and each run but the
// last enqueues its key again, so other claimers keep finding it queued while
// it is in progress.
//
// ctor must return an independent instance over the same storage on every
// call, recording identity as the owner of the keys it starts, the way
// separate dispatchers would each hold their own client. Each instance starts
// every key of a listing concurrently, so the queue's enumeration limit sets
// how many keys each instance claims at a time.
func TestContention(t *testing.T, opts ContentionOptions, ctor func(identity string) workqueue.Interface) {
	ct := &contentionTester{
		t:         t,
		ctor:      ctor,
		instances: cmp.Or(opts.Instances, 4),
		keys:      cmp.Or(opts.Keys, 200),
	}
	ct.run()
}

// contentionRuns is how many runs each key needs: each but the last enqueues
// the key again while it runs.
const contentionRuns = 3

type contentionTester struct {
	t         *testing.T
	ctor      func(identity string) workqueue.Interface
	instances int
	keys      int
}

// run enqueues ct.keys keys and has ct.instances claimers race to run each
// of them contentionRuns times, against storage drained before and after.
func (ct *contentionTester) run() {
	ct.t.Run("a key enqueued while it runs runs again, never concurrently", func(t *testing.T) {
		ctx := t.Context()
		queues := make([]workqueue.Interface, ct.instances)
		for i := range queues {
			queues[i] = ct.ctor(fmt.Sprintf("claimer-%d", i))
			if queues[i] == nil {
				t.Fatal("NewWorkQueue returned nil")
			}
		}
		// Cleanup runs after t.Context() is canceled, so each drain takes its
		// own deadline.
		drained := func() {
			t.Helper()
			dctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), contentionDrain)
			defer cancel()
			// It returns once a listing is empty, so nothing is left to check.
			if err := drainContext(dctx, queues[0]); err != nil {
				t.Fatalf("Drain failed: %v", err)
			}
		}
		drained()
		t.Cleanup(drained)

		keys := make([]string, ct.keys)
		var eg errgroup.Group
		// Enqueueing one at a time would dominate the run against a remote
		// backend.
		eg.SetLimit(32)
		for i := range keys {
			keys[i] = fmt.Sprintf("contended-%05d", i)
			eg.Go(func() error {
				qctx, cancel := context.WithTimeout(ctx, contentionCall)
				defer cancel()
				if err := queues[i%len(queues)].Queue(qctx, keys[i], workqueue.Options{}); err != nil {
					return fmt.Errorf("Queue(%q) failed: %w", keys[i], err)
				}
				return nil
			})
		}
		if err := eg.Wait(); err != nil {
			t.Fatal(err)
		}

		tr := newContentionTracker(keys)
		var wg sync.WaitGroup
		for i, wq := range queues {
			identity := fmt.Sprintf("claimer-%d", i)
			enqueuer := queues[(i+1)%len(queues)]
			wg.Go(func() { claimKeys(ctx, t, wq, enqueuer, identity, tr) })
		}
		wg.Wait()

		tr.check(t)
		lctx, cancel := context.WithTimeout(ctx, contentionCall)
		defer cancel()
		if wip, qd, _, err := queues[0].Enumerate(lctx); err != nil {
			t.Errorf("Enumerate after the run failed: %v", err)
		} else if len(wip)+len(qd) > 0 {
			t.Errorf("keys left after every key finished: got = %d in progress and %d queued, want = none", len(wip), len(qd))
		}
	})
}

// claimKeys lists wq and starts every queued key it finds, until every key has
// finished or the claimers stop making progress. It lists again once a
// listing's runs end, or after contentionPoll while any still holds its key,
// so that it also contends for the keys other claimers hold.
func claimKeys(ctx context.Context, t *testing.T, wq, enqueuer workqueue.Interface, identity string, tr *contentionTracker) {
	var running sync.WaitGroup
	defer running.Wait()
	tick := time.NewTicker(contentionPoll)
	defer tick.Stop()
	for !tr.done() && !tr.stalled(contentionStall) {
		// A claim counts as contending for a held key only from a listing
		// taken after the key was enqueued again.
		listed := time.Now()
		lctx, cancel := context.WithTimeout(ctx, contentionCall)
		_, qd, _, err := wq.Enumerate(lctx)
		cancel()
		if err != nil {
			t.Logf("%s: Enumerate failed: %v", identity, err)
		}
		// settled stays nil, so never ready, when there was nothing to start.
		var settled chan struct{}
		if len(qd) > 0 {
			settled = make(chan struct{})
			var batch sync.WaitGroup
			for _, k := range qd {
				batch.Go(func() { runKey(ctx, t, k, listed, enqueuer, identity, tr) })
			}
			running.Go(func() {
				batch.Wait()
				close(settled)
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-settled:
		case <-tick.C:
		}
	}
}

// runKey starts k, listed at listed, and, if this claimer won it, runs and
// settles it.
func runKey(ctx context.Context, t *testing.T, k workqueue.QueuedKey, listed time.Time, enqueuer workqueue.Interface, identity string, tr *contentionTracker) {
	key := k.Name()
	// The claimed key's ownership derives from Start's context (the GCS
	// heartbeat does), so it lives until the run settles. A run holds its
	// key well under contentionCall.
	sctx, cancel := context.WithTimeout(ctx, contentionCall)
	defer cancel()
	owned, err := k.Start(sctx)
	if errors.Is(err, workqueue.ErrClaimLost) {
		tr.contested(identity, key, listed)
		return
	}
	if err != nil {
		// The key stays queued and is claimed again, so a transient failure
		// costs only a retry.
		tr.startFailed(err)
		return
	}
	run := tr.start(identity, key)

	if run < contentionRuns {
		// The priority puts the key ahead of the backlog in every listing,
		// so other claimers try it while this run holds it.
		qctx, cancel := context.WithTimeout(ctx, contentionCall)
		err := enqueuer.Queue(qctx, key, workqueue.Options{Priority: 1})
		cancel()
		if err != nil {
			t.Errorf("Queue(%q) while it runs failed: %v", key, err)
		} else {
			select {
			case <-tr.enqueued(key):
			case <-time.After(contentionHold):
				tr.uncontested(key, run)
			case <-ctx.Done():
			}
		}
	}

	// Release before settling: once the settle lands, another claimer may
	// rightly start the key before this one returns.
	tr.release(identity, key)
	// Bounded like the claim, so a settle that keeps retrying can't hold
	// the suite past its stall check.
	cctx, cancel := context.WithTimeout(ctx, contentionCall)
	defer cancel()
	if err := owned.Complete(cctx); err != nil {
		t.Errorf("settling run %d of %q failed: %v", run, key, err)
		return
	}
	if run == contentionRuns {
		tr.finish()
	}
}

// contentionTracker records the runs of every key across all claimers, to
// check them once the claimers stop.
type contentionTracker struct {
	mu        sync.Mutex
	keys      map[string]*keyRecord
	finished  int
	progress  time.Time
	startErrs int
	lastErr   error
	overlaps  []string
	// lonely lists the runs that enqueued their key again and saw no later
	// listing try the key while they held it.
	lonely []string
}

type keyRecord struct {
	starts  int
	holders []string
	// pending is set by an enqueue made while the key ran, and cleared by
	// its next start.
	pending bool
	// followUp is when the enqueue made while the key ran returned.
	followUp time.Time
	// tried is closed by the first lost claim of the key from a listing
	// taken after followUp, while a run still holds the key.
	tried chan struct{}
}

func newContentionTracker(keys []string) *contentionTracker {
	tr := &contentionTracker{
		keys:     make(map[string]*keyRecord, len(keys)),
		progress: time.Now(),
	}
	for _, key := range keys {
		tr.keys[key] = &keyRecord{}
	}
	return tr
}

// start records that identity started key, and returns which run of the key
// this is.
func (tr *contentionTracker) start(identity, key string) int {
	now := time.Now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.progress = now
	r := tr.keys[key]
	r.starts++
	r.pending = false
	if len(r.holders) > 0 {
		tr.overlaps = append(tr.overlaps, fmt.Sprintf("%q: started by %s while held by %v", key, identity, r.holders))
	}
	r.holders = append(r.holders, identity)
	return r.starts
}

// release records that identity is about to settle key.
func (tr *contentionTracker) release(identity, key string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	r := tr.keys[key]
	r.holders = slices.DeleteFunc(r.holders, func(h string) bool { return h == identity })
	// Claims after this one settles are no longer against a held key.
	r.tried = nil
}

// enqueued records an enqueue of key, made while it ran, that has just
// returned, and returns a channel closed once a claimer listing after it
// tries the key and loses while the run still holds it.
func (tr *contentionTracker) enqueued(key string) <-chan struct{} {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	r := tr.keys[key]
	r.pending = true
	r.followUp = time.Now()
	r.tried = make(chan struct{})
	return r.tried
}

// contested records a lost claim of key from a listing taken at listed. Only
// one from a listing after the follow-up enqueue, against a held key, shows
// that the key's queued entry was refused while it ran.
func (tr *contentionTracker) contested(identity, key string, listed time.Time) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	r := tr.keys[key]
	// A claimer whose own run holds the key proves nothing by losing it.
	if len(r.holders) > 0 && !slices.Contains(r.holders, identity) && listed.After(r.followUp) {
		r.closeTried()
	}
}

// uncontested records that run of key held it for contentionHold after
// enqueueing it again without any later listing trying it.
func (tr *contentionTracker) uncontested(key string, run int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.lonely = append(tr.lonely, fmt.Sprintf("%q: run %d saw no claim from a later listing in %v", key, run, contentionHold))
}

func (r *keyRecord) closeTried() {
	if r.tried != nil {
		close(r.tried)
		r.tried = nil
	}
}

// finish records that a key completed its last run.
func (tr *contentionTracker) finish() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.finished++
	tr.progress = time.Now()
}

func (tr *contentionTracker) startFailed(err error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.startErrs++
	tr.lastErr = err
}

func (tr *contentionTracker) done() bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.finished == len(tr.keys)
}

func (tr *contentionTracker) stalled(after time.Duration) bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return time.Since(tr.progress) > after
}

// check reports every key that ran in two places at once, never finished, or
// was enqueued while running and never ran again.
func (tr *contentionTracker) check(t *testing.T) {
	t.Helper()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.startErrs > 0 {
		t.Logf("Start failed %d times other than by losing the claim, last: %v", tr.startErrs, tr.lastErr)
	}
	if tr.finished != len(tr.keys) {
		t.Errorf("finished keys: got = %d, want = %d (no key started or finished for %v)", tr.finished, len(tr.keys), contentionStall)
	}
	var pending []string
	for key, r := range tr.keys {
		if r.pending {
			pending = append(pending, fmt.Sprintf("%q: enqueued while running, got = no later run, want = one", key))
		}
	}
	reportKeys(t, "keys started while another claimer held them", tr.overlaps)
	reportKeys(t, "keys enqueued while running that never ran again", pending)
	reportKeys(t, "runs held without a competing claim", tr.lonely)
}

// reportKeys fails the test with a sample of problems, as a widespread bug
// would otherwise report every one of thousands of keys.
func reportKeys(t *testing.T, what string, problems []string) {
	t.Helper()
	if len(problems) == 0 {
		return
	}
	slices.Sort(problems)
	t.Errorf("%s: got = %d, want = 0, for example:\n%s", what, len(problems), strings.Join(problems[:min(len(problems), 10)], "\n"))
}
