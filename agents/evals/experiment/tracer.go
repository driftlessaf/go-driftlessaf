/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment

import (
	"context"
	"fmt"

	"github.com/chainguard-dev/clog"

	"chainguard.dev/driftlessaf/agents/agenttrace"
)

// PrepareCaseContext returns a context wired for a single case execution:
//
//   - agenttrace.ExecutionContext{ReconcilerKey: "eval:" + label,
//     ReconcilerType: "eval"} — so the existing repository extraction in
//     ExecutionContext.EnrichAttributes still produces metric labels.
//   - agenttrace.WithDefaultNameFn returning label — sets the span name
//     surfaced as the experiment/case label in downstream sinks.
//   - agenttrace.ByCode tracer whose callback stores the captured Trace into
//     the supplied store under the input key.
//   - clog.WithValues("experiment", experiment, "case", caseName) — so log
//     lines emitted through this context name their experiment and case,
//     which is what separates the streams of the cases a concurrent run
//     ([Opts.Concurrency] > 1) executes at once.
//
// label is "<experiment>/<case>" by convention; callers that need a different
// shape can construct it themselves and pass the value as label.
//
// The store and inputKey are typically the [TraceStore] and the
// Case.Input pointer; the scorer side uses the same key.
func PrepareCaseContext[O any](
	ctx context.Context,
	experiment, caseName string,
	store *TraceStore[O],
	inputKey any,
) context.Context {
	label := fmt.Sprintf("%s/%s", experiment, caseName)
	ctx = agenttrace.WithExecutionContext(ctx, agenttrace.ExecutionContext{
		ReconcilerKey:  "eval:" + label,
		ReconcilerType: "eval",
	})
	ctx = agenttrace.WithDefaultNameFn(ctx, func(_ agenttrace.ExecutionContext) string {
		return label
	})
	if agenttrace.GetDefaultAgentName(ctx) == "" {
		ctx = agenttrace.WithDefaultAgentName(ctx, experiment)
	}
	ctx = clog.WithValues(ctx, "experiment", experiment, "case", caseName)

	tracer := agenttrace.ByCode(func(t *agenttrace.Trace[O]) {
		store.Store(inputKey, t)
	})

	// When the runner wired trace emission into ctx (a runner with a
	// broker client), wrap the capture tracer so this case's trace and its
	// per-turn spans are also emitted to the broker as CloudEvents. The span
	// emitter is installed at NewTrace time, so the wrap must happen here,
	// before the agent runs — emitting from the stored trace afterwards would
	// ship the per-trace event but drop every span. Register the wrapped
	// tracer's Drain so the runner can flush in-flight sends before exit.
	if te, ok := traceEmissionFrom(ctx); ok {
		emitting := agenttrace.WithCloudEventEmission(tracer, te.client, te.source)
		if d, ok := emitting.(interface{ Drain() }); ok {
			te.drainer.register(d.Drain)
		}
		tracer = emitting
	}

	return agenttrace.WithTracer(ctx, tracer)
}
