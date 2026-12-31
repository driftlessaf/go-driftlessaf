/*
Copyright 2024 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package workqueue

import (
	"context"
	"time"
)

// Note that these are variables, so that they can be modified by tests and
// made flags in binary entrypoints.
var (
	// BackoffPeriod is the first step of the dispatcher's failure-retry
	// backoff. Every retriable dispatch failure requeues on a jittered
	// doubling curve starting here: the fast first step keeps races and
	// transient blips cheap, and the widening keeps persistent failures
	// (infrastructure storms, deterministic errors awaiting a fix) from
	// burning the dead-letter budget in minutes. Failures still count
	// against that budget regardless of spacing. The storage
	// implementations also use this as the unit of their legacy linear
	// backoff on bare Requeue (e.g. orphan recovery).
	BackoffPeriod = 30 * time.Second

	// MaximumBackoffPeriod caps the failure-retry backoff.
	MaximumBackoffPeriod = 10 * time.Minute

	// MaximumRequeueFloor caps the delay of a floored requeue (RequeueNotBefore).
	// A floor cannot be undercut by events or resync, so an unbounded floor would
	// starve a key indefinitely; the dispatcher clamps floored requeue delays to
	// this value. It is a variable so binaries can adjust it (e.g. to a resync
	// period) and tests can shrink it.
	MaximumRequeueFloor = time.Hour
)

// Interface is the interface that workqueue implementations must implement.
type Interface interface {
	// Identity returns the identity recorded as the owner of keys started by
	// this queue, or an empty string if no identity was configured.
	Identity() string

	// Queue adds an item to the workqueue.
	Queue(ctx context.Context, key string, opts Options) error

	// Enumerate returns:
	// - a list of all of the in-progress keys,
	// - a list of the next "N" keys in the queue (according to its configured
	//   ordering: priority, then age, with a TenantFunc ordering the keys of
	//   each priority by round as TenantSelector describes),
	// - a list of all dead-lettered keys, or
	// - an error if the workqueue is unable to enumerate the keys.
	Enumerate(ctx context.Context) ([]ObservedInProgressKey, []QueuedKey, []DeadLetteredKey, error)

	// Get retrieves the current state and metadata for a specific key.
	Get(ctx context.Context, key string) (*KeyState, error)
}

// CapacityAware is an optional optimization for dispatchers that can avoid a
// full queued listing when all worker slots are occupied. Implementations may
// still use a bounded or scoped read for fresh telemetry, and must enumerate
// every in-progress key so orphaned work can be recovered. Implementations that
// do not provide this optimization are handled by the dispatcher through
// Interface.Enumerate.
type CapacityAware interface {
	// totalCapacity is the dispatcher's total worker capacity, before any
	// per-owner limit is applied.
	EnumerateWithCapacity(ctx context.Context, totalCapacity int) ([]ObservedInProgressKey, []QueuedKey, []DeadLetteredKey, error)
}

// OwnerCapacityAware extends CapacityAware for dispatchers that also cap the
// keys each owner holds. A dispatcher whose owner already holds ownerCapacity
// keys cannot launch work, so implementations may skip the full queued listing
// in that case too, with the same in-progress and telemetry reads as when the
// total capacity is occupied.
type OwnerCapacityAware interface {
	// totalCapacity is the dispatcher's total worker capacity; ownerCapacity
	// is the most keys the queue's identity may hold in progress.
	EnumerateWithOwnerCapacity(ctx context.Context, totalCapacity, ownerCapacity int) ([]ObservedInProgressKey, []QueuedKey, []DeadLetteredKey, error)
}

// KeyEnumerator is an optional optimization for dispatchers that know which
// keys were just queued, so they can claim them without listing the queue.
type KeyEnumerator interface {
	// EnumerateKeys returns every in-progress key, as Enumerate does, and
	// those of keys that are queued and due, at most the "N" that Enumerate
	// would return and in its order. It leaves out the rest of keys without an
	// error.
	EnumerateKeys(ctx context.Context, keys []string) ([]ObservedInProgressKey, []QueuedKey, error)
}

// Options is a set of options that can be passed when queuing a key.
type Options struct {
	// Priority is the priority of the key.
	// Higher values are processed first.
	Priority int64

	// NotBefore is the earliest time that the key should be processed.
	// When deduplicating, the earliest time is used unless NotBeforeFloor is set
	// on the queued entry (see NotBeforeFloor). A Queue that pulls a queued
	// entry's future NotBefore earlier (cutting a failure backoff short) is new
	// input, and resets the key's attempt count.
	NotBefore time.Time

	// Delay is an optional duration to wait before processing the key.
	// This is used when requeueing with a custom delay.
	Delay time.Duration

	// BackoffDelay is an optional duration to wait before reprocessing a key
	// on a failure retry. Unlike Delay it does NOT reset the attempt count,
	// so the dispatcher's attempts >= maxRetry dead-letter cutoff keeps
	// firing, and it is applied regardless of priority. When zero (the
	// default) the requeue path is unchanged: callers that never set it get
	// the existing linear/priority backoff behavior. A caller that wants
	// custom failure-retry backoff (e.g. decorrelated exponential jitter)
	// computes the delay itself and passes it here, leaving the attempt
	// counter intact. Takes precedence over Delay and the priority backoff
	// when set.
	BackoffDelay time.Duration

	// RefundAttempt subtracts the current attempt when requeueing interrupted
	// work, without clearing earlier failures. The count cannot fall below zero.
	// A positive Delay without BackoffDelay still resets the entire count.
	// A backend must support this option before its dispatcher opts in to
	// dispatcher.WithShutdownContext.
	RefundAttempt bool

	// NotBeforeFloor, when true, marks NotBefore as a floor that a non-floor
	// enqueue of the same key cannot dedup to an earlier time. Merge rules for a
	// queued entry:
	//   - a floored enqueue over a non-floored entry replaces its NotBefore
	//     outright (in either direction) and marks it floored — the non-floored
	//     time was undercuttable anyway;
	//   - a floored enqueue over a floored entry takes the later NotBefore;
	//   - a non-floor enqueue over a floored entry leaves it untouched (neither
	//     earlier nor later);
	//   - between two non-floor enqueues the earliest NotBefore wins (the default).
	// A floored requeue also preserves the higher attempt count when merging
	// into an entry queued while the key was in progress.
	// Set via RequeueNotBefore or RequeueWithOptions.
	NotBeforeFloor bool
}

// Key is a shared interface that all key types must implement.
type Key interface {
	// Name is the name of the key.
	Name() string

	// Priority is the priority of the key.
	Priority() int64
}

// QueuedKey is a key that is in the queue, waiting to be processed.
type QueuedKey interface {
	Key

	// Start initiates processing of the key, returning an OwnedInProgressKey
	// on success and an error on failure. The error wraps ErrClaimLost when
	// another dispatcher claimed the key first.
	Start(context.Context) (OwnedInProgressKey, error)
}

// InProgressKey is a shared interface that all in-progress key types must implement.
type InProgressKey interface {
	Key

	// Requeue returns this key to the queue.
	Requeue(context.Context) error

	// RequeueWithOptions returns this key to the queue with custom options.
	RequeueWithOptions(context.Context, Options) error
}

// ObservedInProgressKey is a key that we have observed to be in progress,
// but that we are not the owner of.
type ObservedInProgressKey interface {
	InProgressKey

	// Owner returns the identity recorded when the key was claimed, or an empty
	// string if no owner was recorded.
	Owner() string

	// IsOrphaned checks whether the key has been orphaned by it's owner.
	IsOrphaned() bool
}

// OwnedInProgressKey is an in-progress key where we have initiated the work,
// and own until it completes either successfully (Complete),
// or unsuccessfully (Requeue or Fail).
type OwnedInProgressKey interface {
	InProgressKey

	// Complete marks the key as successfully completed, and removes it from
	// the in-progress key set.
	Complete(context.Context) error

	// Deadletter permanently removes this key from the queue, indicating it has
	// failed after exceeding the maximum retry attempts. It returns an error
	// wrapping ErrDeadletterSkipped when the key is no longer under the lease
	// this handle holds or observed (replaced or removed before the copy), so
	// nothing was moved; this covers owned and observed keys alike.
	//
	// Deadletter leaves a copy of the key queued during this attempt in
	// place, so that event still runs. To drop it as well, use
	// DeadletterWithOptions with AbsorbQueued.
	Deadletter(context.Context) error

	// GetAttempts returns the current attempt count for the key.
	GetAttempts() int

	// Context is the context of the process heartbeating the key.
	Context() context.Context
}

// DeadletterOptions configures DeadletterWithOptions.
type DeadletterOptions struct {
	// AbsorbQueued also removes a copy of the key that a producer queued
	// while this attempt ran, so an event enqueued during the attempt is
	// dropped rather than run. Set it only when the key is dead-lettered
	// because its retry budget is spent: left behind, that copy carries no
	// attempts, and its claim would start a fresh budget. A copy queued
	// after the dead-letter is untouched either way.
	AbsorbQueued bool
}

// OptionsDeadletterer is implemented by in-progress keys that can
// dead-letter with DeadletterOptions. It is separate from
// OwnedInProgressKey so existing implementations and wrappers keep
// compiling; use DeadletterWithOptions to call it.
type OptionsDeadletterer interface {
	// DeadletterWithOptions is Deadletter configured by opts.
	DeadletterWithOptions(context.Context, DeadletterOptions) error
}

// DeadletterWithOptions dead-letters k with opts when k implements
// OptionsDeadletterer, and falls back to k.Deadletter otherwise, which
// leaves a copy queued during the attempt in place.
func DeadletterWithOptions(ctx context.Context, k interface {
	Deadletter(context.Context) error
}, opts DeadletterOptions) error {
	if d, ok := k.(OptionsDeadletterer); ok {
		return d.DeadletterWithOptions(ctx, opts)
	}
	return k.Deadletter(ctx)
}

// DeadLetteredKey is a key that has been moved to the dead-letter queue
// after exceeding the maximum retry attempts.
type DeadLetteredKey interface {
	Key

	// GetFailedTime returns the time when the key was dead-lettered.
	GetFailedTime() time.Time

	// GetAttempts returns the number of attempts before the key was dead-lettered.
	GetAttempts() int
}

// QueueServiceBackend is implemented by backends that can serve QueueService:
// enqueue results and listings.
type QueueServiceBackend interface {
	// Enqueue queues key as Queue does, and reports whether it merged into
	// an already queued entry.
	Enqueue(ctx context.Context, key string, opts Options) (EnqueueResponse_Result, error)

	// ListKeys returns a page of keys, as ListKeysRequest describes. Its
	// queue is ignored, a page size of zero or less means 100, and one over
	// 1000 means 1000.
	ListKeys(ctx context.Context, req *ListKeysRequest) (*ListKeysResponse, error)
}
