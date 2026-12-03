/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package workqueue

import (
	"context"
	"errors"
	"sync"
)

type mutationKey struct{}
type mutationErrors struct {
	mu    sync.Mutex
	first error
}

// TrackMutationErrors records otherwise best-effort or swallowed queue mutation
// errors for a capture-sensitive pass. The returned function is called after all
// its queue work settles. Contexts without a tracker retain existing behavior.
func TrackMutationErrors(ctx context.Context) (context.Context, func() error) {
	state := new(mutationErrors)
	return context.WithValue(ctx, mutationKey{}, state), func() error {
		state.mu.Lock()
		defer state.mu.Unlock()
		return state.first
	}
}

// ReportMutationError preserves a failed mutation even if its ordinary queue
// API treats it as best effort. A known lost claim did not mutate and is safe.
func ReportMutationError(ctx context.Context, err error) {
	if err == nil || errors.Is(err, ErrClaimLost) {
		return
	}
	state, _ := ctx.Value(mutationKey{}).(*mutationErrors)
	if state == nil {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.first == nil {
		state.first = err
	}
}
