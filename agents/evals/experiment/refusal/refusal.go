/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package refusal

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor"
)

// NoRefusalName is the name of the scorer [NoRefusal] returns.
const NoRefusalName = "no-refusal"

// refusalCommentPrefix starts the Comment of every refused case, so a sink can
// count refusals per category from the comment alone.
const refusalCommentPrefix = "refusal category="

// NoRefusal returns a scorer that reports whether a model safety classifier
// declined a call in the case. A declined Claude call ends with stop_reason
// "refusal", and the Claude executor ends the run with a
// [claudeexecutor.RefusalError] that names the policy category.
//
// The scorer reads every trace the case recorded in store, so a Task that
// retries after a refusal still counts it. When no trace holds a refusal, it
// reads the Task's error, which covers an agent whose traces store does not
// hold. store may be nil.
//
// Score semantics:
//   - no refusal found -> 1.0, no comment
//   - a refusal found  -> 0.0, Comment "refusal category=<c1>[,<c2>...][: <explanation>]"
//
// The comment lists one category per refused attempt, in attempt order, and
// ends with the explanation of the last one when the provider sent one. A
// refusal that named no category reports "unspecified".
func NoRefusal[I, O any](store *experiment.TraceStore[O]) experiment.Scorer[I, O] {
	return noRefusalScorer[I, O]{store: store}
}

type noRefusalScorer[I, O any] struct {
	store *experiment.TraceStore[O]
}

func (noRefusalScorer[I, O]) Name() string { return NoRefusalName }

func (s noRefusalScorer[I, O]) Score(_ context.Context, r experiment.TaskResult[I, O]) (experiment.Score, error) {
	var refusals []*claudeexecutor.RefusalError
	if s.store != nil {
		for _, trace := range s.store.LoadAll(r.Input) {
			if refusal, ok := errors.AsType[*claudeexecutor.RefusalError](trace.Error); ok {
				refusals = append(refusals, refusal)
			}
		}
	}
	// The executor records the same refusal on the trace and returns it from
	// the run, so the task error is read only when no trace holds one.
	if len(refusals) == 0 {
		if refusal, ok := errors.AsType[*claudeexecutor.RefusalError](r.Err); ok {
			refusals = append(refusals, refusal)
		}
	}
	if len(refusals) == 0 {
		return experiment.Score{Name: NoRefusalName, Value: 1}, nil
	}
	return experiment.Score{Name: NoRefusalName, Value: 0, Comment: refusalComment(refusals)}, nil
}

func refusalComment(refusals []*claudeexecutor.RefusalError) string {
	categories := make([]string, 0, len(refusals))
	for _, refusal := range refusals {
		categories = append(categories, cmp.Or(refusal.Category, "unspecified"))
	}
	comment := refusalCommentPrefix + strings.Join(categories, ",")
	if explanation := refusals[len(refusals)-1].Explanation; explanation != "" {
		comment += ": " + explanation
	}
	return comment
}
