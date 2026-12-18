/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"context"
	"fmt"

	"chainguard.dev/driftlessaf/agents/agenttrace"
)

// Question is one case's input: convert Value from one unit to another.
type Question struct {
	Value float64 `json:"value"`
	From  string  `json:"from"`
	To    string  `json:"to"`
}

// Answer is the agent's output, and a case's golden answer.
type Answer struct {
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

// agentFunc is the agent under test. The suite runs any function of this
// shape, so a real agent replaces convert without other changes.
type agentFunc func(ctx context.Context, q *Question) (*Answer, error)

// conversion is a linear conversion: to = from*scale + offset.
type conversion struct {
	scale, offset float64
}

// conversions is the table the lookup_conversion tool reads.
var conversions = map[[2]string]conversion{
	{"celsius", "fahrenheit"}: {scale: 9.0 / 5.0, offset: 32},
	{"fahrenheit", "celsius"}: {scale: 5.0 / 9.0, offset: -32 * 5.0 / 9.0},
	{"kilometers", "miles"}:   {scale: 0.621371},
	{"miles", "kilometers"}:   {scale: 1.609344},
}

// convert stands in for a model-backed agent. It records what an agent
// records: a trace of the run, with a call to its one tool. The evals score
// that trace, so the suite needs no model and no cloud project.
func convert(ctx context.Context, q *Question) (*Answer, error) {
	trace, done := agenttrace.StartTrace[*Answer](ctx, fmt.Sprintf("Convert %g %s to %s.", q.Value, q.From, q.To))

	params := map[string]any{"from": q.From, "to": q.To}
	call := trace.StartToolCall("call-1", "lookup_conversion", params)
	c, ok := conversions[[2]string{q.From, q.To}]
	if !ok {
		err := fmt.Errorf("no conversion from %q to %q", q.From, q.To)
		call.Complete(nil, err)
		done(nil, err)
		return nil, err
	}
	call.Complete(map[string]float64{"scale": c.scale, "offset": c.offset}, nil)

	a := &Answer{Value: q.Value*c.scale + c.offset, Unit: q.To}
	done(a, nil)
	return a, nil
}
