/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import "context"

// TurnSink receives each LLM turn when it ends, with the context of the
// trace it belongs to and the trace's ID. Unlike the span sinks it is called
// for every turn, whether or not payloads were recorded, so a consumer that
// needs only token counts (usage metering) sees each turn as soon as it ends
// rather than when the trace completes, and loses at most the turn in flight
// if the process stops.
//
// It must not block or modify turn: LLMTurn.End calls it synchronously, and
// turns of concurrent agents call it in parallel. A returned error is logged
// and otherwise ignored, so the sink owns its own delivery and retries.
type TurnSink func(ctx context.Context, traceID string, turn RecordedTurn) error

const turnSinkKey contextKey = "turn_sink"

// WithTurnSink returns a context whose traces call sink for every turn they
// end. It is scoped by context, not installed process-wide, so a service
// running many agents' runs at once can give each run a sink that already
// knows the run's attribution. A nil sink clears any set on ctx.
func WithTurnSink(ctx context.Context, sink TurnSink) context.Context {
	return context.WithValue(ctx, turnSinkKey, sink)
}

// turnSinkFrom returns the sink set on ctx by WithTurnSink, or nil.
func turnSinkFrom(ctx context.Context) TurnSink {
	sink, _ := ctx.Value(turnSinkKey).(TurnSink)
	return sink
}
