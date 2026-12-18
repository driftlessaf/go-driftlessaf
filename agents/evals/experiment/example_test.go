/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment_test

import (
	"context"
	"fmt"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

func ExampleFromGradedCallback() {
	store := &experiment.TraceStore[string]{}
	store.Store("case", &agenttrace.Trace[string]{Result: "review"})
	scorer := experiment.FromGradedCallback[string, string]("quality",
		func(evals.Observer, *agenttrace.Trace[string]) {
			// An unavailable judge emitted no grade.
		}, store)
	_, err := scorer.Score(context.Background(), experiment.TaskResult[string, string]{Input: "case"})
	fmt.Println("unmeasured:", err != nil)
	// Output: unmeasured: true
}

func ExampleCase() {
	c := experiment.Case[string, string]{
		Name:     "happy-path",
		Input:    "needs-fix.yaml",
		Expected: "fixed.yaml",
		Metadata: map[string]any{"skill": "go-mod"},
	}
	fmt.Printf("%s: %s -> %s\n", c.Name, c.Input, c.Expected)
	// Output: happy-path: needs-fix.yaml -> fixed.yaml
}

func ExampleScore() {
	s := experiment.Score{Name: "no-errors", Value: 1.0, Comment: "no errors observed"}
	fmt.Printf("%s=%.1f", s.Name, s.Value)
	// Output: no-errors=1.0
}

func ExampleOpts() {
	opts := experiment.Opts[string, string]{
		ExperimentName: "demo",
		Cases:          []experiment.Case[string, string]{{Name: "c1", Input: "in"}},
	}
	fmt.Printf("%s/%d", opts.ExperimentName, len(opts.Cases))
	// Output: demo/1
}
