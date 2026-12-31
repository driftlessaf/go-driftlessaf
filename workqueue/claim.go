/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package workqueue

import (
	"context"
	"time"
)

// ClaimTiming says when the key a callback runs for was queued and claimed.
// It is for diagnostics. Claiming and Claimed are this process's clock.
type ClaimTiming struct {
	// Queued is when the key could first be claimed: when it was queued or
	// requeued, or its not-before if that is later. The time of queueing is the
	// storage service's clock. A not-before is the clock of whoever set it, in
	// whole seconds.
	Queued time.Time

	// Claiming and Claimed bound the claim that won the key.
	Claiming, Claimed time.Time
}

type claimTimingKey struct{}

// WithClaimTiming returns ctx carrying t. A queue that measures its claims
// sets it on the context of the keys it hands out. A zero t takes the timing
// away, for work the claim no longer explains, such as a retry in place.
func WithClaimTiming(ctx context.Context, t ClaimTiming) context.Context {
	return context.WithValue(ctx, claimTimingKey{}, t)
}

// ClaimTimingFromContext returns the timing ctx carries, and false when it
// carries none or a zero one.
func ClaimTimingFromContext(ctx context.Context) (ClaimTiming, bool) {
	t, ok := ctx.Value(claimTimingKey{}).(ClaimTiming)
	return t, ok && t != ClaimTiming{}
}
