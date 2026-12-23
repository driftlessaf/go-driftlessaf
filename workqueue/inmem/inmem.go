/*
Copyright 2024 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package inmem

import (
	"context"
	"fmt"
	"sync"
	"time"

	"chainguard.dev/driftlessaf/workqueue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Option configures an in-memory workqueue created by NewWorkQueue.
type Option func(*wq)

// WithIdentity sets the identity recorded on each in-progress key this queue
// starts. Defaults to "", which records nothing.
func WithIdentity(identity string) Option {
	return func(w *wq) { w.identity = identity }
}

// WithTenant orders the keys of each priority fairly across the tenants fn
// assigns them to (see workqueue.TenantSelector), and makes the keys this
// queue enumerates implement workqueue.TenantKey.
func WithTenant(fn workqueue.TenantFunc) Option {
	return func(w *wq) { w.tenant = fn }
}

// NewWorkQueue creates a new in-memory workqueue.
// This is intended for testing, and is not suitable for production use.
func NewWorkQueue(limit int, opts ...Option) workqueue.Interface {
	w := &wq{
		limit: limit,

		wip:   make(map[string]queueItem, limit),
		queue: make(map[string]queueItem, 10),
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

type wq struct {
	limit    int
	identity string
	// tenant assigns keys to tenants; nil disables tenant-fair ordering.
	tenant workqueue.TenantFunc

	// rw guards the key sets.
	rw    sync.RWMutex
	wip   map[string]queueItem
	queue map[string]queueItem
}

type queueItem struct {
	workqueue.Options
	attempts int
	queued   time.Time
	owner    string
}

var _ workqueue.Interface = (*wq)(nil)

// Identity implements workqueue.Interface.
func (w *wq) Identity() string {
	return w.identity
}

// Queue implements workqueue.Interface.
func (w *wq) Queue(_ context.Context, key string, opts workqueue.Options) error {
	w.rw.Lock()
	defer w.rw.Unlock()
	qi, ok := w.queue[key]
	if !ok {
		w.queue[key] = queueItem{
			Options: opts,
			queued:  time.Now().UTC(),
		}
		return nil
	}
	pending := qi.NotBefore
	mergeOptions(&qi.Options, opts)
	if qi.NotBefore.Before(pending) && pending.After(time.Now()) {
		// New input cut a pending wait (a failure backoff) short: the key
		// starts a fresh retry budget. Keeping the count would let a key whose
		// events keep arriving spend every retry within seconds and be
		// dead-lettered.
		qi.attempts = 0
	}
	w.queue[key] = qi
	return nil
}

// mergeOptions merges an incoming enqueue's options (src) into an already-queued
// entry (dst). Priority always rises to the highest of the two. The NotBefore
// merge follows the floor semantics documented on Options.NotBeforeFloor:
//   - both are floors: the later NotBefore wins.
//   - src is a floor and dst is not: src replaces dst's NotBefore outright (in
//     either direction) and dst becomes floored; the non-floor time was
//     undercuttable anyway.
//   - dst is a floor and src is not: keep dst untouched (a non-floor enqueue can
//     neither pull a floored entry earlier nor push it later).
//   - neither is a floor: the earliest NotBefore wins, so a fresh enqueue
//     processes the key promptly.
func mergeOptions(dst *workqueue.Options, src workqueue.Options) {
	if dst.Priority < src.Priority {
		dst.Priority = src.Priority
	}
	switch {
	case src.NotBeforeFloor && dst.NotBeforeFloor:
		// Two floors: the later (max) NotBefore wins.
		if dst.NotBefore.Before(src.NotBefore) {
			dst.NotBefore = src.NotBefore
		}
	case src.NotBeforeFloor:
		// Incoming floor over a non-floor entry: the floor wins outright,
		// replacing the (undercuttable) NotBefore in either direction.
		dst.NotBefore = src.NotBefore
		dst.NotBeforeFloor = true
	case dst.NotBeforeFloor:
		// Existing floor, non-floor incoming: keep the floored entry as-is.
	case dst.NotBefore.After(src.NotBefore):
		// Neither is a floor: the earliest NotBefore wins.
		dst.NotBefore = src.NotBefore
	}
}

// Get implements workqueue.Interface.
func (w *wq) Get(_ context.Context, key string) (*workqueue.KeyState, error) {
	w.rw.RLock()
	defer w.rw.RUnlock()

	if qi, ok := w.wip[key]; ok {
		return &workqueue.KeyState{
			Key:           key,
			Status:        workqueue.KeyState_IN_PROGRESS,
			Priority:      qi.Priority,
			Attempts:      int32(qi.attempts), //nolint:gosec  // we're not worried about this overflowing
			NotBeforeTime: qi.NotBefore.Unix(),
		}, nil
	}

	if qi, ok := w.queue[key]; ok {
		return &workqueue.KeyState{
			Key:           key,
			Status:        workqueue.KeyState_QUEUED,
			Priority:      qi.Priority,
			Attempts:      int32(qi.attempts), //nolint:gosec  // we're not worried about this overflowing
			QueuedTime:    qi.queued.Unix(),
			NotBeforeTime: qi.NotBefore.Unix(),
		}, nil
	}

	return nil, status.Errorf(codes.NotFound, "key %q not found", key)
}

// Enumerate implements workqueue.Interface.
func (w *wq) Enumerate(_ context.Context) ([]workqueue.ObservedInProgressKey, []workqueue.QueuedKey, []workqueue.DeadLetteredKey, error) {
	w.rw.RLock()
	defer w.rw.RUnlock()
	wip := make([]workqueue.ObservedInProgressKey, 0, len(w.wip))
	sel := workqueue.NewTenantSelector[*queuedKey](w.limit)

	for k, item := range w.wip {
		ipk := &inProgressKey{
			wq:    w,
			key:   k,
			owner: item.owner,
		}
		if w.tenant == nil {
			wip = append(wip, ipk)
			continue
		}
		tenant := w.tenant(k)
		sel.InProgress(tenant)
		wip = append(wip, tenantInProgressKey{inProgressKey: ipk, tenant: tenant})
	}

	// Collect the next "limit" queued keys.
	for k, item := range w.queue {
		if time.Now().UTC().Before(item.NotBefore) {
			// Skip keys that are not ready to be processed.
			continue
		}
		tenant := ""
		if w.tenant != nil {
			tenant = w.tenant(k)
		}
		sel.Add(&queuedKey{
			Options:  item.Options,
			wq:       w,
			key:      k,
			attempts: item.attempts,
			tenant:   tenant,
		}, tenant, k, item.Priority, item.queued)
	}

	selected := sel.Select()
	qk := make([]workqueue.QueuedKey, 0, len(selected))
	for _, q := range selected {
		if w.tenant != nil {
			qk = append(qk, tenantQueuedKey{q})
		} else {
			qk = append(qk, q)
		}
	}
	// In-memory implementation doesn't support dead-lettering, return empty slice
	return wip, qk, nil, nil
}

type inProgressKey struct {
	workqueue.Options

	attempts int

	wq    *wq
	key   string
	owner string

	ownerCtx    context.Context
	ownerCancel context.CancelFunc
}

var _ workqueue.ObservedInProgressKey = (*inProgressKey)(nil)
var _ workqueue.OwnedInProgressKey = (*inProgressKey)(nil)

// Name implements workqueue.Key.
func (o *inProgressKey) Name() string {
	return o.key
}

// Priority implements workqueue.Key.
func (o *inProgressKey) Priority() int64 {
	return o.Options.Priority
}

// Owner implements workqueue.ObservedInProgressKey.
func (o *inProgressKey) Owner() string {
	return o.owner
}

// Requeue implements workqueue.InProgressKey.
func (o *inProgressKey) Requeue(ctx context.Context) error {
	// Use RequeueWithOptions with an empty options struct to get default behavior
	return o.RequeueWithOptions(ctx, workqueue.Options{})
}

// RequeueWithOptions implements workqueue.InProgressKey.
func (o *inProgressKey) RequeueWithOptions(_ context.Context, opts workqueue.Options) error {
	if o.ownerCancel != nil {
		o.ownerCancel()
	}

	// If no priority specified in opts, use the current priority
	if opts.Priority == 0 {
		opts.Priority = o.Priority()
	}

	// Determine the attempt count to use when requeueing
	attempts := o.attempts
	if opts.RefundAttempt {
		attempts = max(0, attempts-1)
	}

	// Handle custom delay if specified
	switch {
	case opts.BackoffDelay > 0:
		// Failure-retry backoff: wait BackoffDelay before reprocessing WITHOUT
		// resetting the attempt count and regardless of priority, so the
		// dispatcher's attempts >= maxRetry dead-letter cutoff stays reachable.
		// The caller owns the backoff curve (e.g. decorrelated exponential
		// jitter); this only translates it into a not-before.
		opts.NotBefore = time.Now().UTC().Add(opts.BackoffDelay)
	case opts.Delay > 0:
		// Reset attempts when using custom delay, as this indicates periodic revisit pattern
		// rather than retry due to failure
		attempts = 0
		opts.NotBefore = time.Now().UTC().Add(opts.Delay)
	case opts.Priority > 0:
		// If no custom delay and priority is set, use the standard backoff
		backoffDelay := min(time.Duration(attempts*int(workqueue.BackoffPeriod)), workqueue.MaximumBackoffPeriod)
		opts.NotBefore = time.Now().UTC().Add(backoffDelay)
	}

	o.wq.rw.Lock()
	defer o.wq.rw.Unlock()
	if qi, ok := o.wq.queue[o.key]; !ok {
		o.wq.queue[o.key] = queueItem{
			Options:  opts,
			attempts: attempts,
			queued:   time.Now().UTC(),
		}
	} else {
		mergeOptions(&qi.Options, opts)
		if opts.NotBeforeFloor {
			qi.attempts = max(qi.attempts, attempts)
		}
		o.wq.queue[o.key] = qi
	}

	delete(o.wq.wip, o.key)
	return nil
}

// GetAttempts implements workqueue.OwnedInProgressKey.
func (o *inProgressKey) GetAttempts() int {
	return o.attempts
}

// Deadletter implements workqueue.OwnedInProgressKey.
func (o *inProgressKey) Deadletter(ctx context.Context) error {
	return o.DeadletterWithOptions(ctx, workqueue.DeadletterOptions{})
}

var _ workqueue.OptionsDeadletterer = (*inProgressKey)(nil)

// DeadletterWithOptions implements workqueue.OptionsDeadletterer.
func (o *inProgressKey) DeadletterWithOptions(_ context.Context, opts workqueue.DeadletterOptions) error {
	if o.ownerCancel != nil {
		o.ownerCancel()
	}

	// For in-memory implementation, we simply remove the task without
	// requeueing it. With AbsorbQueued, a copy queued during this attempt
	// goes with it: its claim would start a fresh retry budget for a key
	// that just spent one.
	o.wq.rw.Lock()
	defer o.wq.rw.Unlock()
	delete(o.wq.wip, o.key)
	if opts.AbsorbQueued {
		delete(o.wq.queue, o.key)
	}
	return nil
}

// IsOrphaned implements workqueue.ObservedInProgressKey.
func (o *inProgressKey) IsOrphaned() bool {
	return false
}

// Complete implements workqueue.OwnedInProgressKey.
func (o *inProgressKey) Complete(_ context.Context) error {
	o.ownerCancel()
	o.wq.rw.Lock()
	defer o.wq.rw.Unlock()
	delete(o.wq.wip, o.key)
	return nil
}

// Context implements workqueue.OwnedInProgressKey.
func (o *inProgressKey) Context() context.Context {
	return o.ownerCtx
}

type queuedKey struct {
	workqueue.Options

	attempts int

	wq     *wq
	key    string
	tenant string
}

var _ workqueue.QueuedKey = (*queuedKey)(nil)

// tenantQueuedKey is a queuedKey enumerated by a queue with a TenantFunc.
type tenantQueuedKey struct{ *queuedKey }

var _ workqueue.TenantKey = (*tenantQueuedKey)(nil)

// Tenant implements workqueue.TenantKey.
func (q tenantQueuedKey) Tenant() string { return q.tenant }

// tenantInProgressKey is an inProgressKey observed by a queue with a
// TenantFunc.
type tenantInProgressKey struct {
	*inProgressKey
	tenant string
}

var _ workqueue.TenantKey = (*tenantInProgressKey)(nil)

// Tenant implements workqueue.TenantKey.
func (o tenantInProgressKey) Tenant() string { return o.tenant }

// Name implements workqueue.Key.
func (q *queuedKey) Name() string {
	return q.key
}

// Priority implements workqueue.Key.
func (q *queuedKey) Priority() int64 {
	return q.Options.Priority
}

// Start implements workqueue.QueuedKey.
func (q *queuedKey) Start(ctx context.Context) (workqueue.OwnedInProgressKey, error) {
	q.wq.rw.Lock()
	defer q.wq.rw.Unlock()
	if _, ok := q.wq.wip[q.key]; ok {
		// Another dispatcher sharing this queue claimed the key first.
		return nil, fmt.Errorf("%w: key %q already in progress", workqueue.ErrClaimLost, q.key)
	}
	if _, ok := q.wq.queue[q.key]; !ok {
		// Another dispatcher sharing this queue claimed and finished the key.
		return nil, fmt.Errorf("%w: key %q has disappeared from the backlog", workqueue.ErrClaimLost, q.key)
	}

	delete(q.wq.queue, q.key)
	q.wq.wip[q.key] = queueItem{
		Options:  q.Options,
		attempts: q.attempts,
		queued:   time.Now().UTC(),
		owner:    q.wq.identity,
	}

	ctx, cancel := context.WithCancel(ctx)
	return &inProgressKey{
		Options:     q.Options,
		wq:          q.wq,
		key:         q.key,
		attempts:    q.attempts + 1,
		owner:       q.wq.identity,
		ownerCtx:    ctx,
		ownerCancel: cancel,
	}, nil
}
