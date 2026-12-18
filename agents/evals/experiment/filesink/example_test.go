/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package filesink_test

import (
	"context"
	"fmt"

	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
)

type stubScorer struct{ name string }

func (s stubScorer) Name() string { return s.name }
func (s stubScorer) Score(_ context.Context, _ experiment.TaskResult[string, string]) (experiment.Score, error) {
	return experiment.Score{Name: s.name, Value: 1.0}, nil
}

func ExampleNew() {
	r := filesink.New[string, string](filesink.Config[string]{})
	_ = r
	fmt.Println("ok")
	// Output: ok
}

// ExampleRunner_RunExperiment demonstrates the end-to-end runner shape with
// stub task + scorer. Output is suppressed because the file runner also
// writes a timestamped summary file path to stdout.
func ExampleRunner_RunExperiment() {
	r := filesink.New[string, string](filesink.Config[string]{})
	opts := experiment.Opts[string, string]{
		ExperimentName: "smoke",
		Cases:          []experiment.Case[string, string]{{Name: "c1", Input: "x"}},
		Task:           func(_ context.Context, in string) (string, error) { return in + "-out", nil },
		Scorers:        []experiment.Scorer[string, string]{stubScorer{name: "ok"}},
	}
	if _, err := r.RunExperiment(context.Background(), opts); err != nil {
		fmt.Println("error:", err)
	}
}
