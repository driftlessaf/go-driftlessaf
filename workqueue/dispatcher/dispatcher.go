/*
Copyright 2024 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chainguard-dev/clog"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"chainguard.dev/driftlessaf/workqueue"
)

// Callback is the function that Handle calls to process a particular key.
type Callback func(ctx context.Context, key string, opts workqueue.Options) error

// ServiceCallback returns a Callback that invokes the given service.
func ServiceCallback(client workqueue.WorkqueueServiceClient) Callback {
	return ProcessCallback(func(ctx context.Context, req *workqueue.ProcessRequest) (*workqueue.ProcessResponse, error) {
		return client.Process(ctx, req)
	})
}

// ProcessCallback invokes a local processor with the same response handling as
// ServiceCallback. Requeue delays, retry floors, and dependent keys retain
// their wire-protocol meaning when the handler runs without a gRPC transport.
func ProcessCallback(process func(context.Context, *workqueue.ProcessRequest) (*workqueue.ProcessResponse, error)) Callback {
	return func(ctx context.Context, key string, opts workqueue.Options) error {
		// Forward the attempt so the processor knows when a failure is its last.
		attempt, _ := workqueue.AttemptFromContext(ctx)
		resp, err := process(ctx, &workqueue.ProcessRequest{
			Key:         key,
			Priority:    opts.Priority,
			Attempts:    int32(attempt.Number), //nolint:gosec // G115: attempt counts are small
			MaxAttempts: int32(attempt.Max),    //nolint:gosec // G115: retry budgets are small
		})
		if err != nil {
			return err
		}

		// Handle requeue_after_seconds (backward compatibility).
		// This should NOT be combined with queue_keys.
		if resp.GetRequeueAfterSeconds() > 0 {
			delay := time.Duration(resp.GetRequeueAfterSeconds()) * time.Second
			if resp.GetRequeueFloor() {
				return workqueue.RequeueNotBefore(delay)
			}
			return workqueue.RequeueAfter(delay)
		}

		// Handle queue_keys from response.
		if len(resp.GetQueueKeys()) > 0 {
			keys := make([]workqueue.QueueKey, 0, len(resp.GetQueueKeys()))
			for _, qk := range resp.GetQueueKeys() {
				keys = append(keys, workqueue.QueueKey{
					Key:          qk.GetKey(),
					Priority:     qk.GetPriority(),
					DelaySeconds: qk.GetDelaySeconds(),
				})
			}
			return workqueue.QueueKeys(keys...)
		}

		return nil
	}
}

// Future is a function that can be used to block on the result of a round of
// dispatching work.
type Future func() error

// ErrOrphanRetryBudgetExhausted is the Err an ErrorContext carries when the
// orphan sweep dead-letters a key instead of returning it to the queue: the
// key's lease lapsed while its attempt count already met the dispatcher's
// maxRetry, so another attempt would only repeat the failure that killed the
// last owner. It is reported as an infrastructure failure: the callback never
// answered, so no application error exists to classify.
var ErrOrphanRetryBudgetExhausted = errors.New("orphaned key exhausted its retry budget")

// budgetedOrphan is the surface the orphan sweep needs to dead-letter an
// observed key over budget: its attempt count and the dead-letter move. Every
// in-tree queue's in-progress key carries both; a queue whose observed keys
// do not is swept as before, by requeueing.
type budgetedOrphan interface {
	workqueue.ObservedInProgressKey
	GetAttempts() int
	Deadletter(context.Context) error
}

// Handle is a synchronous form of HandleAsync.
func Handle(ctx context.Context, wq workqueue.Interface, concurrency, batchSize int, f Callback, opts ...Option) error {
	return HandleAsync(ctx, wq, concurrency, batchSize, f, 0, opts...)()
}

// HandleAsync initiates a single iteration of the dispatcher, possibly invoking
// the callback for several different keys.  It returns a future that can be
// used to block on the result.
//
// A key dead-lettered because its attempts reached maxRetry, by the callback
// or the orphan sweep, takes with it a copy a producer queued during that
// attempt (see workqueue.DeadletterOptions.AbsorbQueued), so the event is
// dropped. A key dead-lettered by a DeadLetterError keeps that copy, which
// runs as a fresh key.
func HandleAsync(ctx context.Context, wq workqueue.Interface, concurrency, batchSize int, f Callback, maxRetry int, opts ...Option) Future {
	future, _, _ := handleAsync(ctx, wq, concurrency, batchSize, f, maxRetry, opts...)
	return future
}

// handleAsync is HandleAsync that also reports whether the pass stopped at its
// batch cap with slots still open and eligible work still queued. Such a pass
// leaves capacity idle until some later trigger starts another one, so the
// Handler runs one more pass at its next limiter slot. The third result blocks
// until every claim the pass launched has settled, so a following pass
// enumerates its own in-progress keys rather than undercounting them, and
// returns how many of them succeeded: a pass whose claims all failed changed
// nothing, so repeating it would only repeat the failure.
func handleAsync(ctx context.Context, wq workqueue.Interface, concurrency, batchSize int, f Callback, maxRetry int, opts ...Option) (future Future, capped bool, settle func() int) {
	cfg := applyOptions(opts)
	launched := 0
	defer func() { cfg.launched(launched) }()
	identity := wq.Identity()
	if cfg.ownerConcurrency > 0 && identity == "" {
		return func() error { return fmt.Errorf("owner concurrency requires a non-empty queue identity") }, false, func() int { return 0 }
	}
	// Enumerate the state of the queue. Capacity-aware implementations can
	// avoid a full listing of the unbounded queued set when all worker slots are
	// already occupied, while still reading every in-progress key for orphan
	// recovery and any bounded telemetry reads they need.
	// Capacity-aware queues need the dispatcher's total capacity to decide
	// whether queued work can affect this pass. With an owner limit, a pass
	// whose owner already holds its share cannot launch either, so queues that
	// know the owner limit skip the queued listing then too.
	totalCapacity := concurrency
	var wip []workqueue.ObservedInProgressKey
	var next []workqueue.QueuedKey
	var err error
	if owned, ok := wq.(workqueue.OwnerCapacityAware); ok && cfg.ownerConcurrency > 0 {
		wip, next, _, err = owned.EnumerateWithOwnerCapacity(ctx, totalCapacity, cfg.ownerConcurrency)
	} else if bounded, ok := wq.(workqueue.CapacityAware); ok {
		wip, next, _, err = bounded.EnumerateWithCapacity(ctx, totalCapacity)
	} else {
		wip, next, _, err = wq.Enumerate(ctx)
	}
	if err != nil {
		return func() error { return fmt.Errorf("enumerate() = %w", err) }, false, func() int { return 0 }
	}
	if batchSize <= 0 || batchSize > concurrency {
		batchSize = concurrency
	}

	eg := errgroup.Group{}

	// Remove any orphaned work by returning it to the queue, or by
	// dead-lettering it when its attempt count already meets maxRetry: the
	// owner that claimed the last attempt died without reporting (a callback
	// crash takes the dispatcher down with it before Deadletter can run), so
	// the lease lapsed with the budget spent and a requeue would only claim
	// the same key again, attempts+1, and die the same way. Without this the
	// budget is unreachable for exactly the failures that kill the process.
	// Use context.WithoutCancel to ensure the move completes even if the
	// parent context is canceled.
	activeKeys := make(map[string]struct{}, len(wip))
	tenantWIP := make(map[string]int, len(wip))
	ownerWIP := 0
	for _, x := range wip {
		if !x.IsOrphaned() {
			activeKeys[x.Name()] = struct{}{}
			if tk, ok := x.(workqueue.TenantKey); ok {
				tenantWIP[tk.Tenant()]++
			}
			if cfg.ownerConcurrency > 0 && x.Owner() == identity {
				ownerWIP++
			}
			continue
		}
		eg.Go(func() error {
			sweepCtx := context.WithoutCancel(ctx)
			if b, ok := x.(budgetedOrphan); ok && maxRetry > 0 {
				if attempts := b.GetAttempts(); attempts >= maxRetry {
					clog.InfoContextf(ctx, "Orphaned key %q has exhausted its retry budget (%d/%d), dead-lettering instead of requeueing", x.Name(), attempts, maxRetry)
					if err := workqueue.DeadletterWithOptions(sweepCtx, b, workqueue.DeadletterOptions{AbsorbQueued: true}); err != nil {
						if errors.Is(err, workqueue.ErrDeadletterSkipped) {
							// The lease changed since the listing or the object is
							// gone: the key is not ours to retire, so nothing to
							// report as dead-lettered.
							clog.InfoContextf(ctx, "Orphaned key %q left alone, its lease changed since observation: %v", x.Name(), err)
							return nil
						}
						return fmt.Errorf("deadletter(orphan over max retries) = %w", err)
					}
					cfg.errors.emit(sweepCtx, ErrorContext{
						Key:            x.Name(),
						Err:            ErrOrphanRetryBudgetExhausted,
						Attempts:       attempts,
						Action:         ErrorDeadLettered,
						Infrastructure: true,
					})
					return nil
				}
			}
			// A floored key keeps its floor through the sweep, so its
			// attempt count carries over to a copy a producer queued
			// during the claim. Without it, that copy's claim starts at
			// attempt 1, and a key that keeps killing its pod is claimed
			// without limit.
			if cfg.backoffFloor != nil && cfg.backoffFloor(x.Name()) {
				return x.RequeueWithOptions(sweepCtx, workqueue.Options{NotBeforeFloor: true})
			}
			return x.Requeue(sweepCtx)
		})
	}

	// If our open slots are filled, then we can't launch any new work!
	// We explicitly check this here because if nWIP grows larger than
	// concurrency then the subtraction below will underflow and we'll
	// start to queue work without bounds.
	nWIP := len(activeKeys)
	if nWIP >= concurrency {
		return eg.Wait, false, func() int { return 0 } // Should generally be a no-op.
	}
	if cfg.ownerConcurrency > 0 && ownerWIP >= cfg.ownerConcurrency {
		return eg.Wait, false, func() int { return 0 }
	}

	// Attempt to launch a new piece of work for each open slot we have available
	// which is: N - active.
	openSlots := concurrency - nWIP
	if cfg.ownerConcurrency > 0 {
		openSlots = min(openSlots, cfg.ownerConcurrency-ownerWIP)
	}
	launchLimit := min(batchSize, openSlots)

	// An identity means sibling dispatchers may be reading this same ordering.
	if identity != "" {
		next = orderCandidates(next, activeKeys, tenantWIP, cfg.windowFactor*launchLimit, cfg.shuffle)
	}

	// Slots draw candidates from a shared cursor, so a slot whose claim is
	// lost to another dispatcher can try the next candidate in this pass.
	var cursor sync.Mutex
	idx := 0
	nextCandidate := func() (workqueue.QueuedKey, bool) {
		cursor.Lock()
		defer cursor.Unlock()
		for idx < len(next) {
			key := next[idx]
			idx++
			// A key that is already in progress is not a candidate.
			if _, ok := activeKeys[key.Name()]; !ok {
				return key, true
			}
		}
		return nil, false
	}

	var claims sync.WaitGroup
	var claimed atomic.Int64
	// Callbacks that returned success, a requeue request or keys to queue: the
	// reconciler took the key. Launched counts slots, before any claim.
	var succeeded atomic.Int64
	for launched < launchLimit {
		nextKey, ok := nextCandidate()
		if !ok {
			break
		}

		// At this point, we know that this slot gets launched, whether or not
		// any of its claims succeed. By incrementing the counter here, we
		// ensure we don't overlaunch keys due to a race.
		launched++
		claims.Add(1)

		// This is done in a Go routine so that we can process keys concurrently.
		eg.Go(func() error {
			// Start the work, moving it to be in-progress. If another
			// dispatcher beat us to it, claim the next candidate instead.
			key := nextKey
			oip, err := key.Start(ctx)
			for errors.Is(err, workqueue.ErrClaimLost) {
				clog.DebugContextf(ctx, "Lost claim on key %q, trying the next candidate: %v", key.Name(), err)
				candidate, ok := nextCandidate()
				if !ok {
					break
				}
				key = candidate
				oip, err = key.Start(ctx)
			}
			if err == nil {
				claimed.Add(1)
			}
			claims.Done()
			if err != nil {
				clog.DebugContextf(ctx, "Failed to start key %q: %v", key.Name(), err)
				cfg.settled(false)
				return nil
			}
			defer cfg.settled(true)

			// Attempt to perform the actual reconciler invocation.
			attemptCtx := workqueue.WithAttempt(oip.Context(), workqueue.Attempt{Number: oip.GetAttempts(), Max: maxRetry})
			err = f(attemptCtx, oip.Name(), workqueue.Options{
				Priority: oip.Priority(),
			})
			if _, _, requeue := workqueue.GetRequeueOptions(err); err == nil || requeue || len(workqueue.GetQueueKeys(err)) > 0 {
				succeeded.Add(1)
			}

			// Use context.WithoutCancel for all cleanup operations to ensure they
			// complete even if the parent context is canceled (e.g., SIGTERM).
			// This prevents work items from getting stuck in "in-progress" state
			// when the worker is terminated.
			cleanupCtx := context.WithoutCancel(ctx)

			// Check if this is a requeue error with custom delay
			if delay, floor, ok := workqueue.GetRequeueOptions(err); ok {
				// A floor can't be undercut by events or resync, so clamp it to
				// MaximumRequeueFloor to keep an over-large floor from starving the
				// key. RequeueAfter (non-floor) is left alone: it stays undercuttable.
				if floor && delay > workqueue.MaximumRequeueFloor {
					clog.InfoContextf(ctx, "Key %q floored requeue delay %v exceeds MaximumRequeueFloor %v, clamping", oip.Name(), delay, workqueue.MaximumRequeueFloor)
					delay = workqueue.MaximumRequeueFloor
				}
				clog.InfoContextf(ctx, "Key %q requested requeue after %v (floor=%t)", oip.Name(), delay, floor)
				if err := oip.RequeueWithOptions(cleanupCtx, workqueue.Options{
					Priority:       oip.Priority(),
					Delay:          delay,
					NotBeforeFloor: floor,
				}); err != nil {
					return fmt.Errorf("requeue(after delay request) = %w", err)
				}
				return nil
			}

			// Extract queue keys from sentinel error (if any).
			// If present, this is a success case - queue keys BEFORE completing current key.
			if queueKeys := workqueue.GetQueueKeys(err); len(queueKeys) > 0 {
				// Queue all keys BEFORE completing current key.
				// If any queue operation fails, fail the entire operation.
				// Note: If current key is in queueKeys, it enters "dual state" (queued + in-progress)
				// and will be processed again after we complete the current in-progress work.
				for _, qk := range queueKeys {
					opts := workqueue.Options{
						Priority: qk.Priority,
					}
					if qk.DelaySeconds > 0 {
						opts.NotBefore = time.Now().Add(time.Duration(qk.DelaySeconds) * time.Second)
					}

					if err := wq.Queue(cleanupCtx, qk.Key, opts); err != nil {
						// Fail the operation - current key will be retried
						clog.WarnContextf(ctx, "Failed to queue key %q: %v", qk.Key, err)
						if requeueErr := oip.Requeue(cleanupCtx); requeueErr != nil {
							return fmt.Errorf("requeue(after queue failure) = %w", requeueErr)
						}
						return nil // Don't bubble up as dispatcher error
					}
					clog.InfoContextf(ctx, "Queued key %q (priority=%d, delay=%ds)", qk.Key, qk.Priority, qk.DelaySeconds)
				}
			} else if err != nil {
				// Real error (not a sentinel) - handle failure.
				attempts := oip.GetAttempts()

				shutdownObserved := cfg.shutdown != nil && cfg.shutdown.Err() != nil
				refund := shutdownObserved && ctx.Err() == context.Canceled &&
					(errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled)
				clog.FromContext(ctx).With(
					"key", oip.Name(),
					"error", err,
					"attempt", attempts,
					"shutdown_observed", shutdownObserved,
					"refund_attempt", refund,
					"request_error", ctx.Err(),
					"callback_code", status.Code(err).String(),
				).Warnf("Failed callback for key %q: %v", oip.Name(), err)
				if ctx.Err() != nil && workqueue.GetNonRetriableDetails(err) == nil &&
					(refund || maxRetry <= 0 || attempts < maxRetry) {
					// A caller's deadline also cancels its HTTP request. Only confirmed
					// process shutdown can refund this attempt without hiding slow keys.
					delay := interruptionDelay()
					clog.FromContext(ctx).With(
						"key", oip.Name(),
						"attempt", attempts,
						"delay", delay.String(),
					).Infof("Key %q interrupted (attempt %d), requeueing in %v", oip.Name(), attempts, delay)
					if err := oip.RequeueWithOptions(cleanupCtx, workqueue.Options{Priority: oip.Priority(), BackoffDelay: delay, RefundAttempt: refund}); err != nil {
						return fmt.Errorf("requeue(after interrupted callback) = %w", err)
					}
					cfg.errors.emit(cleanupCtx, ErrorContext{
						Key:            oip.Name(),
						Err:            err,
						Attempts:       attempts,
						Action:         ErrorRequeued,
						Infrastructure: true,
					})
					return nil
				}

				// If maxRetry is configured and we've reached or exceeded it, use Deadletter() instead of Requeue()
				if maxRetry > 0 && attempts >= maxRetry {
					clog.InfoContextf(ctx, "Key %q has reached max retry limit (%d/%d), failing permanently",
						oip.Name(), attempts, maxRetry)

					if err := workqueue.DeadletterWithOptions(cleanupCtx, oip, workqueue.DeadletterOptions{AbsorbQueued: true}); err != nil {
						if errors.Is(err, workqueue.ErrDeadletterSkipped) {
							// Another attempt already moved the key; there is no
							// dead-letter of ours to report.
							clog.InfoContextf(ctx, "Key %q left alone, another attempt moved it: %v", oip.Name(), err)
							return nil
						}
						return fmt.Errorf("fail(after reaching max retries) = %w", err)
					}
					cfg.errors.emit(cleanupCtx, ErrorContext{
						Key:      oip.Name(),
						Err:      err,
						Attempts: attempts,
						Action:   ErrorDeadLettered,
						// A callback cut off by the dispatch context is
						// infrastructure's doing even though a bare
						// context.Canceled does not classify as such.
						Infrastructure: ctx.Err() != nil || workqueue.IsInfrastructureError(err),
					})
				} else if d := workqueue.GetDeadLetterDetails(err); d != nil {
					// Checked BEFORE the plain non-retriable branch: a
					// DeadLetterError carries NoRetryDetails too (so an older
					// dispatcher degrades to the drop, never a retry loop), and
					// matching that first here would silently complete a key the
					// callback asked to surface durably.
					clog.InfoContextf(ctx, "Key %q is marked for immediate dead-letter - reason: %s, err: %v", oip.Name(), d.GetMessage(), err)
					if err := oip.Deadletter(cleanupCtx); err != nil {
						if errors.Is(err, workqueue.ErrDeadletterSkipped) {
							clog.InfoContextf(ctx, "Key %q left alone, another attempt moved it: %v", oip.Name(), err)
							return nil
						}
						return fmt.Errorf("deadletter(after dead-letter error) = %w", err)
					}
					cfg.errors.emit(cleanupCtx, ErrorContext{
						Key:                oip.Name(),
						Err:                err,
						Attempts:           attempts,
						Action:             ErrorDeadLettered,
						NonRetriableReason: d.GetMessage(),
						Infrastructure:     workqueue.IsInfrastructureError(err),
					})
				} else if d := workqueue.GetNonRetriableDetails(err); d != nil {
					clog.InfoContextf(ctx, "Key %q is marked as non-retriable - reason: %s, err: %v", oip.Name(), d.GetMessage(), err)
					// If the error is marked as non-retriable, we should not requeue it.
					if err := oip.Complete(cleanupCtx); err != nil {
						return fmt.Errorf("complete(after non-retriable error) = %w", err)
					}
					cfg.errors.emit(cleanupCtx, ErrorContext{
						Key:                oip.Name(),
						Err:                err,
						Attempts:           attempts,
						Action:             ErrorDropped,
						NonRetriableReason: d.GetMessage(),
					})
				} else {
					// Every retriable failure requeues on a jittered doubling
					// curve: a fast first step keeps races and transient blips
					// cheap, and the widening keeps persistent failures
					// (infrastructure storms, deterministic errors awaiting a
					// fix) from burning the dead-letter budget in minutes.
					// Whether the failure was infrastructure no longer changes
					// scheduling — recovery horizons for both classes are
					// hours-scale — it is recorded for observability only.
					// BackoffDelay preserves the attempt count, so the
					// dead-letter cutoff above stays reachable. A WithBackoff
					// hook replaces the default curve when it returns a
					// positive duration.
					var delay time.Duration
					if cfg.backoff != nil {
						delay = cfg.backoff(attempts)
					}
					if delay <= 0 {
						delay = retryBackoff(attempts)
						if jitter := delay / 2; jitter > 0 {
							delay += rand.N(jitter) //nolint:gosec // G404: jitter, not security-sensitive
						}
					}
					floor := cfg.backoffFloor != nil && cfg.backoffFloor(oip.Name())
					infra := workqueue.IsInfrastructureError(err)
					clog.InfoContextf(ctx, "Key %q failed (attempt %d, infrastructure=%t), requeueing with %v backoff (floor=%t)", oip.Name(), attempts, infra, delay, floor)
					if err := oip.RequeueWithOptions(cleanupCtx, workqueue.Options{BackoffDelay: delay, NotBeforeFloor: floor}); err != nil {
						return fmt.Errorf("requeue(after failed callback) = %w", err)
					}
					cfg.errors.emit(cleanupCtx, ErrorContext{
						Key:            oip.Name(),
						Err:            err,
						Attempts:       attempts,
						Action:         ErrorRequeued,
						Infrastructure: infra,
					})
				}
				return nil // This isn't an error in the dispatcher itself.
			}

			// Delete the in-progress key (stops heartbeat).
			// Use context.WithoutCancel to ensure completion even if context is canceled.
			if err := oip.Complete(cleanupCtx); err != nil {
				return fmt.Errorf("complete() = %w", err)
			}
			return nil
		})
	}
	clog.InfoContextf(ctx, "Launched %d new keys (wip: %d, batch: %d)", launched, nWIP, batchSize)

	// Return the future to wait on outstanding work, then drain any
	// in-flight error events so they are not lost on shutdown.
	future = func() error {
		err := eg.Wait()
		cfg.errors.drain()
		// The only Info record of a callback that worked: a failed one logs a
		// warning, a success nothing, and a slot's lost claim only at Debug.
		if n := claimed.Load(); n > 0 {
			clog.InfoContextf(ctx, "Finished %d claimed keys: %d callbacks succeeded", n, succeeded.Load())
		}
		return err
	}
	// The batch cap, not the slots or the queue, ended the pass when slots
	// remain beyond this batch and a candidate is left that no one is running.
	more := launched == launchLimit && launchLimit < openSlots
	if more {
		more = false
		cursor.Lock()
		rest := next[idx:]
		cursor.Unlock()
		for _, k := range rest {
			if _, ok := activeKeys[k.Name()]; !ok {
				more = true
				break
			}
		}
	}
	return future, more, func() int {
		claims.Wait()
		return int(claimed.Load())
	}
}

// DefaultCandidateWindowFactor scales the shuffled candidate window with the
// number of keys a pass can launch: W = DefaultCandidateWindowFactor * L.
//
// The factor trades collisions against ordering. Raising it lowers the chance
// two dispatchers reach for the same key, and raises how long a key can sit in
// the window, because each key is picked with probability L/W per pass and so
// waits the factor in passes when it is the only dispatcher. Measured for
// three dispatchers, as lost share of claim attempts against that wait:
//
//	factor   aggregate   slowest   wait (1 dispatcher)
//	    16       6.1%     11.2%             16 passes
//	    24       4.0%      8.0%             24 passes
//	    32       3.2%      6.5%             32 passes
//	    48       2.0%      4.2%             47 passes
//	    64       1.7%      3.4%             60 passes
//
// 48 is the smallest that holds the slowest dispatcher under 5%, which is the
// bar this was built to, and it sits at the knee: 32 to 48 buys 2.3 points for
// 14 passes, 48 to 64 buys 0.8 points for another 14. Beyond about 96 the
// curve flattens because the window reaches the enumeration limit.
//
// The loss figures assume every dispatcher has the same L and a window shorter
// than the enumerated list. Where per-owner limits make L differ, or L grows
// until the window covers the whole list, loss rises toward
// 1-(1-L/limit)^(k-1). Every regime still beats taking the head, where all but
// one claim per contested key is lost.
//
// With tenant keys the window applies per group (see orderCandidates), not per
// priority run, so a group shorter than the window caps the spread and raises
// loss toward the head-taking figure. The rounds of a few tenants are short
// groups; the single-tenant tail of a flood is merged back into one.
const DefaultCandidateWindowFactor = 48

// orderCandidates returns the launchable keys from next, with the head of each
// group of keys sharing a priority and a round shuffled so that dispatchers
// sharing a queue tend to pick different keys. Without it every dispatcher
// reads the same ordering and races for the same head, and all but one lose
// the slot for the pass.
//
// A key's round is its tenant's count in inflight plus its index among the
// keys of that tenant and priority in next, the same round the queue ordered
// it by (see workqueue.TenantSelector). Keys that do not implement
// workqueue.TenantKey are all in round 0, so each priority run is one group.
// Consecutive one-key groups from the same tenant and priority are merged
// into one group, so the tail of a run that one tenant dominates still
// spreads across dispatchers. One-key groups from different tenants are not
// merged, and each is launched in queue order like taking the head.
//
// Keys in active are dropped rather than left in place, so they cannot spend
// window positions that no dispatcher can claim. A key appears both queued and
// in progress when the winner of an earlier claim failed to delete the queued
// object. With no shuffle source or no window the input is returned as it
// came, active keys included, and the caller's own skip handles them.
//
// Relative order across groups is preserved, so a lower-priority key never
// precedes a higher-priority one, and a later round never precedes an earlier
// one. Within one group only the first window keys are permuted, which bounds
// how far a key can be passed over in a single pass.
func orderCandidates(next []workqueue.QueuedKey, active map[string]struct{}, inflight map[string]int, window int, shuffle func(n int, swap func(i, j int))) []workqueue.QueuedKey {
	if shuffle == nil || window <= 0 {
		return next
	}

	// Rounds are counted over next before active keys are dropped, because
	// the queue counted those keys too.
	type tenantPriority struct {
		tenant   string
		priority int64
	}
	seen := make(map[tenantPriority]int, len(next))
	eligible := make([]workqueue.QueuedKey, 0, len(next))
	rounds := make([]int, 0, len(next))
	tenants := make([]string, 0, len(next))
	for _, key := range next {
		round, tenant := 0, ""
		if tk, ok := key.(workqueue.TenantKey); ok {
			tenant = tk.Tenant()
			tp := tenantPriority{tenant: tenant, priority: key.Priority()}
			round = inflight[tenant] + seen[tp]
			seen[tp]++
		}
		if _, ok := active[key.Name()]; ok {
			continue
		}
		eligible = append(eligible, key)
		rounds = append(rounds, round)
		tenants = append(tenants, tenant)
	}

	// groupEnd returns the end of the (priority, round) group starting at i.
	groupEnd := func(i int) int {
		end := i + 1
		for end < len(eligible) && eligible[end].Priority() == eligible[i].Priority() && rounds[end] == rounds[i] {
			end++
		}
		return end
	}
	for start := 0; start < len(eligible); {
		end := groupEnd(start)
		// A run of one-key groups from the same tenant, such as the tail of a
		// tenant holding most of the backlog, is shuffled as one group.
		// Reordering a tenant's own keys never moves another tenant's key
		// ahead of its round.
		if end == start+1 {
			for end < len(eligible) && eligible[end].Priority() == eligible[start].Priority() && tenants[end] == tenants[start] && groupEnd(end) == end+1 {
				end++
			}
		}
		if n := min(window, end-start); n > 1 {
			run := eligible[start : start+n]
			shuffle(n, func(i, j int) { run[i], run[j] = run[j], run[i] })
		}
		start = end
	}
	return eligible
}

// retryBackoff returns the base backoff for a failed dispatch on the given
// attempt: workqueue.BackoffPeriod doubling per recorded attempt, capped at
// workqueue.MaximumBackoffPeriod. Attempt counts below one (possible when a
// key's attempt metadata is malformed) yield the base period.
func retryBackoff(attempts int) time.Duration {
	delay := workqueue.BackoffPeriod
	for range attempts - 1 {
		if delay >= workqueue.MaximumBackoffPeriod {
			break
		}
		delay *= 2
	}
	return min(delay, workqueue.MaximumBackoffPeriod)
}

// interruptionDelay is the requeue delay for a callback the dispatcher's own
// shutdown interrupted: the drain schedule, jittered so a retiring dispatcher's
// in-flight keys do not all return at once.
func interruptionDelay() time.Duration {
	delay := workqueue.DrainRequeueDelay
	if workqueue.DrainRequeueJitter > 0 {
		delay += rand.N(workqueue.DrainRequeueJitter) //nolint:gosec // G404: jitter, not security-sensitive
	}
	return delay
}
