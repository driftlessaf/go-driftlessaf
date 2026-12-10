/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package execshared

import (
	"errors"
	"fmt"
	"runtime/debug"
	"sync/atomic"

	"golang.org/x/sync/errgroup"
)

// SubmitPredicate returns the routing predicate for a run's terminal submit
// tool: a call routes to submit when its name is not registered as a regular
// tool, matches the submit tool's name, and a submit handler is configured
// (submitConfigured). Each executor builds one instance per Execute and uses
// it for both executeToolCall's dispatch switch and DispatchToolCalls'
// held-out-of-pool partition, so the two sites cannot drift.
func SubmitPredicate[Meta any](tools map[string]Meta, submitToolName string, submitConfigured bool) func(name string) bool {
	return func(name string) bool {
		_, registered := tools[name]
		return !registered && name == submitToolName && submitConfigured
	}
}

// DispatchToolCalls runs a single turn's tool calls under a bounded errgroup
// pool. The model may emit several independent tool calls in one turn
// (parallel tool use); a concurrency of 1 (or less) runs them strictly in
// order, higher values run them concurrently. run(i, call) must record its
// outcome in per-index slots so concurrent handlers never race on shared
// state, and must be safe for concurrent use when concurrency exceeds 1.
//
// The calls run in three tiers, each starting once the one before it has
// finished:
//
//  1. every call matching neither predicate, in the pool;
//  2. calls matching afterSiblings (tools that declare
//     toolcall.Definition.AfterSiblings), in a second pool of the same bound:
//     each reads state the first tier writes, so it must see that state
//     finished;
//  3. calls matching heldOut (submit, suspend), sequentially in slot order: a
//     submission claims the turn's work is complete, and its result validators
//     may read state the other handlers produce (worktrees, files), so they
//     must observe the finished state rather than race the handlers still
//     producing it, the second tier's included.
//
// Slot order is preserved, so the callers' in-order result consumption is
// unaffected.
//
// A call that panics fails the turn: calls already running finish, no other
// call starts, and DispatchToolCalls returns an error naming the call's tool
// (from name), with the panic value and stack. So does a pooled call that
// ends its goroutine with runtime.Goexit. The pools run calls on goroutines
// the caller cannot recover from, so an unrecovered panic there would end the
// process. On an error the caller must fail the run without reading the
// slots: the calls that did not run left theirs unset, and the call that
// panicked may have left its state half-written.
func DispatchToolCalls[Call any](calls []Call, concurrency int, name func(Call) string, afterSiblings, heldOut func(Call) bool, run func(i int, call Call)) error {
	errs := make([]error, len(calls))
	var failed atomic.Bool
	guarded := func(i int, call Call) {
		if failed.Load() {
			return
		}
		returned := false
		defer func() {
			// Guard recovers a panic but not a Goexit, which unwinds past the
			// assignment below.
			if !returned {
				errs[i] = fmt.Errorf("tool %q exited its goroutine without returning (runtime.Goexit)", name(call))
			}
			if errs[i] != nil {
				failed.Store(true)
			}
		}()
		errs[i] = Guard(name(call), func() error {
			run(i, call)
			return nil
		})
		returned = true
	}
	pool := func(pick func(Call) bool) {
		g := new(errgroup.Group)
		g.SetLimit(max(1, concurrency))
		for i, call := range calls {
			if !pick(call) {
				continue
			}
			g.Go(func() error {
				guarded(i, call)
				return nil
			})
		}
		_ = g.Wait()
	}
	pool(func(call Call) bool { return !heldOut(call) && !afterSiblings(call) })
	pool(func(call Call) bool { return !heldOut(call) && afterSiblings(call) })
	for i, call := range calls {
		if heldOut(call) {
			guarded(i, call)
		}
	}
	return errors.Join(errs...)
}

// Guard calls run, which executes the tool call name, and returns run's error.
// When run panics, Guard returns an error naming the tool, with the panic value
// and stack, the error DispatchToolCalls returns for a call that panics. A tool
// call made outside DispatchToolCalls, such as a seed call before the first
// turn, goes through Guard so that its panic also fails the run. Guard cannot
// stop a runtime.Goexit in run, which still ends the caller's goroutine.
func Guard(name string, run func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("tool %q panicked: %v\n%s", name, p, debug.Stack())
		}
	}()
	return run()
}
