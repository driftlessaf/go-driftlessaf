/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package dispatcher

import (
	"context"
	"math/rand/v2"
	"time"
)

// ErrorAction describes the disposition of a key after a dispatch error.
type ErrorAction int

const (
	// ErrorRequeued indicates the key was returned to the queue for retry.
	ErrorRequeued ErrorAction = iota

	// ErrorDeadLettered indicates the key was moved to the dead-letter queue:
	// it exhausted its retry budget, or the callback asked for it directly
	// (workqueue.DeadLetterError). NonRetriableReason is set only in the
	// latter case.
	ErrorDeadLettered

	// ErrorDropped indicates the error was marked non-retriable and the key
	// was completed without further processing.
	ErrorDropped
)

func (a ErrorAction) String() string {
	switch a {
	case ErrorRequeued:
		return "requeued"
	case ErrorDeadLettered:
		return "dead-lettered"
	case ErrorDropped:
		return "dropped"
	default:
		return "unknown"
	}
}

// ErrorContext carries information about a dispatch error.
type ErrorContext struct {
	// Key is the workqueue key that failed.
	Key string

	// Err is the error returned by the callback.
	Err error

	// Attempts is the number of times the key has been attempted (including
	// the current attempt).
	Attempts int

	// Action is what the dispatcher did with the key after the error.
	Action ErrorAction

	// NonRetriableReason is set when Action is ErrorDropped (the reason the
	// error was marked non-retriable) and when Action is ErrorDeadLettered
	// because the callback asked for it directly (workqueue.DeadLetterError);
	// it is empty for a dead-letter on retry exhaustion.
	NonRetriableReason string

	// Infrastructure indicates Err was classified as an infrastructure
	// failure (see workqueue.IsInfrastructureError). The classification is
	// observability-only: scheduling treats every retriable failure alike.
	Infrastructure bool
}

// errorEmitter is an internal interface for emitting dispatch errors.
type errorEmitter interface {
	emit(ctx context.Context, ec ErrorContext)
	drain()
}

// nopErrorEmitter discards all errors silently.
type nopErrorEmitter struct{}

func (nopErrorEmitter) emit(context.Context, ErrorContext) {}
func (nopErrorEmitter) drain()                             {}

// Option configures optional dispatcher behavior.
type Option func(*config)

// PassGate admits a queue pass before it reads or mutates queue state. A nil
// completion function holds the pass successfully. A permitted pass returns a
// completion function, called with the queue outcome after its future settles.
// A failure before queue mutations can begin passes nil to completion;
// the returned future still reports that failure.
// Completion errors are returned too. Already admitted passes
// may finish after a hold. Admission errors prevent all queue access for that pass.
type PassGate func(context.Context) (complete func(error) error, err error)

// WithPassGate checks gate for each pass, including HTTP follow-up passes and
// long-mode claim-window polls. A nil gate preserves existing behavior.
func WithPassGate(gate PassGate) Option {
	return func(c *config) { c.gate = gate }
}

type config struct {
	gate             PassGate
	errors           errorEmitter
	shutdown         context.Context
	backoff          func(attempts int) time.Duration
	backoffFloor     func(key string) bool
	dispatchPeriod   time.Duration
	ownerConcurrency int
	shuffle          func(n int, swap func(i, j int))
	windowFactor     int
	launched         func(n int)
	settled          func(started bool)
}

// WithShutdownContext identifies orderly dispatcher shutdown for retry accounting.
// ctx must also parent the server's request contexts and cancel only when the
// process is shutting down. Canceled callbacks then refund their current attempt;
// caller disconnects without process shutdown still consume the retry budget.
func WithShutdownContext(ctx context.Context) Option {
	return func(c *config) { c.shutdown = ctx }
}

// WithOwnerConcurrency limits the number of active keys owned by the queue's
// identity when concurrency is greater than zero. The global concurrency limit
// still applies, so a dispatcher only launches work when both limits have
// capacity.
func WithOwnerConcurrency(concurrency int) Option {
	return func(c *config) {
		c.ownerConcurrency = concurrency
	}
}

// WithCandidateWindowFactor sets how far the per-pass candidate shuffle
// reaches, as a multiple of the number of keys the pass can launch. Zero
// disables the shuffle, so the dispatcher takes the head of the queue as it
// was enumerated. The default is DefaultCandidateWindowFactor.
//
// Dispatchers sharing a queue that all take the head race for the same keys,
// so this should only be zero where that contention does not exist or is
// being deliberately left in place.
func WithCandidateWindowFactor(factor int) Option {
	return func(c *config) {
		c.windowFactor = factor
	}
}

// WithDispatchPeriod sets the minimum interval between dispatch passes for
// a Handler: at most one pass is admitted per period, and triggers beyond
// that are acknowledged, except that one shed trigger at a time waits for the
// next admission and runs a pass then; a pass that stops at its batch cap with
// open slots and eligible work left is likewise followed by another at the
// next admission. The default is one second. It has no
// effect on Handle or HandleAsync, which initiate unconditionally.
func WithDispatchPeriod(d time.Duration) Option {
	return func(c *config) {
		c.dispatchPeriod = d
	}
}

// WithBackoff replaces the dispatcher's default failure-retry backoff curve.
// On each callback failure that is requeued (not dead-lettered, not dropped
// as non-retriable), the dispatcher calls fn with the key's current attempt
// count and, when fn returns a positive duration, requeues the key with that
// not-before delay while preserving the attempt count (so the dead-letter
// cutoff stays reachable).
//
// When fn is nil or returns a non-positive duration, the dispatcher falls
// back to its default curve: jittered doubling from workqueue.BackoffPeriod,
// capped at workqueue.MaximumBackoffPeriod. Use this option to install
// decorrelated exponential jitter or any other attempt-driven curve.
func WithBackoff(fn func(attempts int) time.Duration) Option {
	return func(c *config) { c.backoff = fn }
}

// WithLaunchHooks reports how many slots each pass launches and when each of
// them is let go, so a caller that reserves slots per pass can hand them back
// slot by slot rather than when the whole pass finishes.
//
// launched is called exactly once per pass, before HandleAsync returns, with
// the number of slots the pass launched; it is zero when the pass launched
// none, including when it failed. A slot whose claim is lost to another
// dispatcher tries the next candidate, so it may attempt several keys.
// settled is called exactly once for each slot, after its last claim
// attempt: with started false when no Start succeeded, otherwise with
// started true after its callback returned and its queue transition
// (Complete, Requeue, or Deadletter) finished or failed. settled runs on the
// slot's goroutine, so it must be safe for concurrent calls and can run before
// launched does. A nil hook is skipped.
func WithLaunchHooks(launched func(n int), settled func(started bool)) Option {
	return func(c *config) {
		c.launched = launched
		c.settled = settled
	}
}

func applyOptions(opts []Option) config {
	cfg := config{
		errors:       nopErrorEmitter{},
		shuffle:      rand.Shuffle,
		windowFactor: DefaultCandidateWindowFactor,
	}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.launched == nil {
		cfg.launched = func(int) {}
	}
	if cfg.settled == nil {
		cfg.settled = func(bool) {}
	}
	return cfg
}

// WithBackoffFloor protects selected keys' failure retries from incoming events.
// The ordinary backoff curve and retry budget still apply. Nil selects no keys.
func WithBackoffFloor(selectKey func(string) bool) Option {
	return func(c *config) { c.backoffFloor = selectKey }
}
