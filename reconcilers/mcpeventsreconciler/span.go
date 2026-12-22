/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpeventsreconciler

import (
	"context"
	"errors"
	"strconv"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// span is the span of one reconcile. Its polls carry its trace context, so the
// server's spans join it. It counts events, and records no key, argument,
// cursor, event ID or payload.
type span struct {
	trace.Span
	polls, returned, duplicates int
	resync                      bool
}

// startSpan starts the span of a reconcile that follows event. The name of the
// event comes from the configuration, so there are few span names.
func startSpan(ctx context.Context, event string) (context.Context, *span) {
	ctx, s := otel.Tracer("chainguard.dev/driftlessaf/reconcilers/mcpeventsreconciler").
		Start(ctx, "follow "+event, trace.WithAttributes(attribute.String("driftlessaf.mcp.event.name", event)))
	return ctx, &span{Span: s}
}

// add counts one poll.
func (s *span) add(res *mcpevents.PollEventsResult, batch Batch) {
	s.polls++
	s.returned += len(res.Events)
	s.duplicates += len(res.Events) - len(batch.Events)
	s.resync = s.resync || batch.Resync
}

// fail marks the span as failed with err. The status has no description: the
// text of err can quote an argument.
func (s *span) fail(err error) {
	errorType := "_OTHER"
	if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); ok {
		errorType = strconv.FormatInt(rpcErr.Code, 10)
	}
	s.SetAttributes(attribute.String("error.type", errorType))
	s.SetStatus(codes.Error, "")
}

// End records the counts and ends the span.
func (s *span) End(opts ...trace.SpanEndOption) {
	s.SetAttributes(
		attribute.Int("driftlessaf.mcp.events.polls", s.polls),
		attribute.Int("driftlessaf.mcp.events.returned", s.returned),
		attribute.Int("driftlessaf.mcp.events.duplicates", s.duplicates),
		attribute.Bool("driftlessaf.mcp.events.resync", s.resync),
	)
	s.Span.End(opts...)
}
