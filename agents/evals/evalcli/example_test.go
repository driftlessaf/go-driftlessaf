/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli_test

import (
	"context"
	"fmt"
	"os"
	"slices"

	"chainguard.dev/driftlessaf/agents/evals/evalcli"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

type exactScorer struct{}

func (exactScorer) Name() string { return "exact" }

func (exactScorer) Score(_ context.Context, r experiment.TaskResult[string, string]) (experiment.Score, error) {
	v := 0.0
	if r.Output == r.Expected {
		v = 1
	}
	return experiment.Score{Name: "exact", Value: v}, nil
}

// ExampleRun_modelValidator shows a run on the built-in file sink that
// ModelValidator stops before any case runs, because the judge model is not
// one the program allows.
func ExampleRun_modelValidator() {
	dir, err := os.MkdirTemp("", "evalcli-example-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)

	allowed := []string{"judge-a", "judge-b"}
	err = evalcli.Run(context.Background(), evalcli.RunConfig[string, string]{
		ExperimentName: "upper",
		OutputDir:      dir,
		Cases: []experiment.Case[string, string]{
			{Name: "a", Input: "a", Expected: "a"},
			{Name: "b", Input: "b", Expected: "B"},
		},
		Task:    func(_ context.Context, in string) (string, error) { return in, nil },
		Scorers: []experiment.Scorer[string, string]{exactScorer{}},
		Info:    &evalcli.RunInfo[string]{JudgeModel: "judge-c"},
		ModelValidator: func(m string) error {
			if !slices.Contains(allowed, m) {
				return fmt.Errorf("not one of %v", allowed)
			}
			return nil
		},
	})
	fmt.Println(err)
	// Output:
	// judge model "judge-c": not one of [judge-a judge-b]
}

func ExampleBaseEnvConfig_ApplyDefaults() {
	// Operator-set value is preserved; unset fields get CLI defaults.
	c := evalcli.BaseEnvConfig{
		ExperimentName: "from-env",
	}
	c.ApplyDefaults(evalcli.BaseDefaults{
		ExperimentName: "default-exp",
		JudgeModel:     "judge-model",
		AgentName:      "fixer",
		Concurrency:    4,
	})
	fmt.Println(c.ExperimentName) // operator-set value preserved
	fmt.Println(c.AgentName)      // default applied
	fmt.Println(c.EvalConcurrency)
	// Output:
	// from-env
	// fixer
	// 4
}
