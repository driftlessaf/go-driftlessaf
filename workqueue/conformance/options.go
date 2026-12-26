/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package conformance

import (
	"testing"
	"testing/synctest"

	"chainguard.dev/driftlessaf/workqueue"
)

// Option configures how a suite runs its scenarios.
type Option func(*conformanceTester)

// WithFakeTime runs each scenario in a [synctest] bubble, where the delays it
// waits out take no real time. It suits an implementation that keeps its state
// in memory: one that does I/O can block outside the bubble, which stops the
// bubble's clock.
func WithFakeTime() Option {
	return func(ct *conformanceTester) {
		ct.run = func(t *testing.T, f func(*testing.T)) {
			synctest.Test(t, f)
		}
	}
}

func newConformanceTester(t *testing.T, ctor func(int) workqueue.Interface, concurrency int, opts []Option) *conformanceTester {
	ct := &conformanceTester{
		t:           t,
		ctor:        ctor,
		concurrency: concurrency,
		run:         func(t *testing.T, f func(*testing.T)) { f(t) },
	}
	for _, opt := range opts {
		opt(ct)
	}
	return ct
}
