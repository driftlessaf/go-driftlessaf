/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals"
)

// TraceStore holds completed agenttrace.Trace values produced inside a Task,
// keyed by the input pointer the Task received. It bridges the gap between
// Task execution and Scorer access: scorers want the trace, but [Scorer.Score]
// only gets a [TaskResult]. The Task captures the trace via [agenttrace.ByCode]
// and stores it here; the scorer pulls it back out by input pointer.
//
// A Task that retries its agent records one trace per attempt. The store
// keeps all of them so usage accounting can include every billed attempt,
// while scorers read the latest.
//
// TraceStore is safe for concurrent use.
type TraceStore[O any] struct {
	mu sync.Mutex
	m  map[any][]*agenttrace.Trace[O]
}

// Store appends a completed trace under the input pointer (passed as any).
func (s *TraceStore[O]) Store(key any, trace *agenttrace.Trace[O]) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.m == nil {
		s.m = make(map[any][]*agenttrace.Trace[O])
	}
	s.m[key] = append(s.m[key], trace)
}

// Load retrieves the latest trace stored under the input pointer. Returns nil
// if not found.
func (s *TraceStore[O]) Load(key any) *agenttrace.Trace[O] {
	s.mu.Lock()
	defer s.mu.Unlock()

	traces := s.m[key]
	if len(traces) == 0 {
		return nil
	}
	return traces[len(traces)-1]
}

// LoadAll retrieves every trace stored under the input pointer, in the order
// they were stored.
func (s *TraceStore[O]) LoadAll(key any) []*agenttrace.Trace[O] {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.m[key])
}

// FromCallback adapts a DriftlessAF [evals.ObservableTraceCallback] into a
// [Scorer]. The scorer looks up the trace produced by the Task (stored in
// store keyed by input pointer) and runs the callback, converting Grade and
// Fail calls into a numeric Score.
//
// Score semantics:
//   - Fail called                       -> 0.0
//   - Grade called                      -> grade.Score
//   - Grade outside finite [0, 1]        -> error (unmeasured)
//   - Neither (no Fail, no Grade)       -> 1.0 (structural pass)
//   - Trace not found in the store      -> 0.0 (task errored before recording)
//
// The Comment is set from the grade's reasoning when a Grade was emitted, or
// from the first failure message when Fail was called.
func FromCallback[I, O any](
	name string,
	cb evals.ObservableTraceCallback[O],
	store *TraceStore[O],
) Scorer[I, O] {
	return &callbackScorer[I, O]{name: name, cb: cb, store: store}
}

// FromGradedCallback adapts a callback that must emit a grade or an explicit
// failure. Unlike FromCallback, silence is an unmeasured score, not a
// structural pass. A missing trace is also unmeasured: there is no evidence
// for the judge to grade. Use it for judge callbacks, which emit neither when
// the judge is unavailable. The runner excludes unmeasured scores; contracts
// requiring complete coverage must also set min_cases.
func FromGradedCallback[I, O any](
	name string,
	cb evals.ObservableTraceCallback[O],
	store *TraceStore[O],
) Scorer[I, O] {
	return &callbackScorer[I, O]{name: name, cb: cb, store: store, requireGrade: true}
}

type callbackScorer[I, O any] struct {
	name         string
	cb           evals.ObservableTraceCallback[O]
	store        *TraceStore[O]
	requireGrade bool
}

func (s *callbackScorer[I, O]) Name() string { return s.name }

func (s *callbackScorer[I, O]) Score(_ context.Context, r TaskResult[I, O]) (Score, error) {
	trace := s.store.Load(r.Input)
	if trace == nil {
		if s.requireGrade {
			return Score{}, fmt.Errorf("scorer %q has no trace to grade; score is unmeasured", s.name)
		}
		return Score{Name: s.name, Value: 0, Comment: "no trace recorded"}, nil
	}

	collector := evals.NewResultCollector(&noopObserver{})
	s.cb(collector, trace)

	if failures := collector.Failures(); len(failures) > 0 {
		return Score{Name: s.name, Value: 0, Comment: failures[0]}, nil
	}
	if grades := collector.Grades(); len(grades) > 0 {
		score := Score{Name: s.name, Value: grades[0].Score, Comment: grades[0].Reasoning}
		if err := score.validate(); err != nil {
			return Score{}, err
		}
		return score, nil
	}
	if s.requireGrade {
		return Score{}, fmt.Errorf("scorer %q produced no grade or failure; score is unmeasured", s.name)
	}
	return Score{Name: s.name, Value: 1, Comment: "structural pass"}, nil
}

// validate rejects invalid measurements before they can enter an aggregate or
// a backend. In particular, NaN would bypass ordinary range comparisons.
func (s Score) validate() error {
	if math.IsNaN(s.Value) || math.IsInf(s.Value, 0) || s.Value < 0 || s.Value > 1 {
		return fmt.Errorf("scorer %q returned invalid score %v (want finite [0, 1]); score is unmeasured", s.Name, s.Value)
	}
	return nil
}

// noopObserver is a no-op evals.Observer used as the inner delegate of
// ResultCollector so that Grade/Fail calls are captured but not acted upon.
type noopObserver struct{}

func (noopObserver) Fail(string)           {}
func (noopObserver) Log(string)            {}
func (noopObserver) Grade(float64, string) {}
func (noopObserver) Increment()            {}
func (noopObserver) Total() int64          { return 0 }
