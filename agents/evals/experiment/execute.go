/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment

import (
	"context"

	"golang.org/x/sync/errgroup"
)

// ScoredCase is the outcome of running one case's Task and every Scorer
// against its output. [ExecuteCases] produces one per input case, in input
// order, so runner adapters can aggregate and emit sequentially regardless of
// how the cases themselves were scheduled.
type ScoredCase[I, O any] struct {
	// Case is the input case this outcome belongs to.
	Case Case[I, O]
	// Output is what the Task returned (zero value when TaskErr is set and
	// the Task produced nothing).
	Output O
	// TaskErr is the Task's error, if any. Scorers still run against the
	// (possibly zero-value) Output, matching the sequential runners'
	// historical behavior.
	TaskErr error
	// Scores holds one entry per registered Scorer, in registration order.
	// Entries with Err set produced no usable value and are skipped by
	// aggregation.
	Scores []ScoredValue
}

// ScoredValue is a single scorer's result for one case.
type ScoredValue struct {
	// Name is the score name ([Score.Name] when the scorer succeeded, the
	// scorer's registered name when it errored).
	Name string
	// Value is the numeric score in [0,1].
	Value float64
	// Comment is the scorer's optional free-text reasoning.
	Comment string
	// Err is the scorer's error. When set, Value and Comment are meaningless
	// and the entry must not count toward means.
	Err error
}

// ExecuteCases runs every case's Task and Scorers with at most
// opts.Concurrency cases in flight, and returns the outcomes in input order.
// Values of Concurrency <= 1 run the cases one at a time.
//
// Task and Scorer errors are recorded on the outcome, never returned: a
// failing case is a scored fact about the run, not a reason to abandon the
// experiment. Scorers must therefore tolerate concurrent Score calls across
// distinct cases when Concurrency > 1 — the shipped scorers are pure
// functions over the per-case trace ([TraceStore] is documented as
// concurrency-safe, keyed by input pointer).
func ExecuteCases[I, O any](ctx context.Context, opts Opts[I, O]) []ScoredCase[I, O] {
	out := make([]ScoredCase[I, O], len(opts.Cases))

	var eg errgroup.Group
	eg.SetLimit(max(1, opts.Concurrency))
	for i, c := range opts.Cases {
		eg.Go(func() error {
			sc := ScoredCase[I, O]{Case: c}
			sc.Output, sc.TaskErr = opts.Task(ctx, c.Input)

			sc.Scores = make([]ScoredValue, 0, len(opts.Scorers))
			for _, s := range opts.Scorers {
				score, err := s.Score(ctx, TaskResult[I, O]{
					Input: c.Input, Output: sc.Output, Expected: c.Expected, Err: sc.TaskErr,
				})
				if err == nil {
					err = score.validate()
				}
				if err != nil {
					sc.Scores = append(sc.Scores, ScoredValue{Name: s.Name(), Err: err})
					continue
				}
				sc.Scores = append(sc.Scores, ScoredValue{
					Name: score.Name, Value: score.Value, Comment: score.Comment,
				})
			}
			out[i] = sc
			return nil
		})
	}
	// Workers never return errors; Wait is only the completion barrier.
	_ = eg.Wait()
	return out
}
