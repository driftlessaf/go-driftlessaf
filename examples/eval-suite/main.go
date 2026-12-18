/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// eval-suite is an example eval suite built on
// chainguard.dev/driftlessaf/agents/evals/evalcli. It runs a unit-conversion
// agent over the cases in testdata/, scores each run, and writes the results
// with the file sink. With --gate and --thresholds it fails when a score
// mean falls below the threshold contract. It needs no cloud project.
//
// Optional environment variables:
//
//	OUTPUT_DIR       – where the file sink writes its summary (default: the current directory)
//	TESTDATA_DIR     – the case directory (default: testdata/ beside this file)
//	EVAL_CONCURRENCY – cases in flight at once (default 1)
//	EXPERIMENT_NAME, AGENT_NAME, BRANCH, COMMIT_SHA – run metadata recorded in the summary
package main

import (
	"cmp"
	"context"
	"fmt"
	"math"

	"github.com/sethvargo/go-envconfig"

	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/evals/evalcli"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

type config struct {
	evalcli.BaseEnvConfig
}

func main() {
	cfg := &config{}
	envconfig.MustProcess(context.Background(), cfg)
	cfg.ApplyDefaults(evalcli.BaseDefaults{
		ExperimentName: "unit-converter-eval",
		AgentName:      "unit-converter",
	})
	evalcli.MainWithGate(cfg.EvalBackend, func(ctx context.Context, f evalcli.Flags) error {
		return run(ctx, cfg, f, convert)
	})
}

// run loads the cases, runs agent on each one, and scores the runs.
func run(ctx context.Context, cfg *config, f evalcli.Flags, agent agentFunc) error {
	cases, err := experiment.LoadYAMLDataset[Question, Answer](cmp.Or(cfg.TestdataDir, evalcli.DefaultTestdataDir("eval-suite/testdata", "testdata")), experiment.LoadOpts{
		InputSuffix:  ".input.yaml",
		GoldenSuffix: ".golden.yaml",
	})
	if err != nil {
		return fmt.Errorf("load cases: %w", err)
	}

	// The task records each case's trace in store, keyed by the case's
	// input, and the trace scorers read it from there.
	store := &experiment.TraceStore[*Answer]{}
	task := func(ctx context.Context, q *Question) (*Answer, error) {
		ctx = experiment.PrepareCaseContext(ctx, cfg.ExperimentName, caseName(cases, q), store, q)
		return agent(ctx, q)
	}

	return evalcli.Run(ctx, evalcli.RunConfig[*Question, *Answer]{
		ExperimentName: cfg.ExperimentName,
		Backend:        f.Backend,
		OutputDir:      cfg.OutputDir,
		Short:          f.Short,
		Cases:          cases,
		Task:           task,
		Scorers: []experiment.Scorer[*Question, *Answer]{
			// Trace scorers: the run had no errors and called its tool.
			experiment.FromCallback[*Question]("no-errors", evals.NoErrors[*Answer](), store),
			experiment.FromCallback[*Question]("calls-lookup", evals.RequiredToolCalls[*Answer]([]string{"lookup_conversion"}), store),
			// An output scorer: the answer matches the case's golden answer.
			correctAnswer{},
		},
		Concurrency:        cfg.EvalConcurrency,
		Info:               evalcli.RunInfoFrom(cfg.BaseEnvConfig, store),
		AgentName:          cfg.AgentName,
		Gate:               f.Gate,
		GateThresholdsPath: f.Thresholds,
		GateContractYAML:   cfg.GateContractYAML,
	})
}

// caseName returns the name of the case whose input is q, which labels the
// case's trace.
func caseName(cases []experiment.Case[*Question, *Answer], q *Question) string {
	for _, c := range cases {
		if c.Input == q {
			return c.Name
		}
	}
	return ""
}

// correctAnswer scores 1 when the answer has the golden unit and a value
// within 0.01 of the golden value, and 0 otherwise.
type correctAnswer struct{}

func (correctAnswer) Name() string { return "correct-answer" }

func (correctAnswer) Score(_ context.Context, r experiment.TaskResult[*Question, *Answer]) (experiment.Score, error) {
	s := experiment.Score{Name: "correct-answer"}
	switch {
	case r.Err != nil:
		s.Comment = "the agent failed: " + r.Err.Error()
	case r.Output == nil || r.Expected == nil:
		s.Comment = "no answer or no golden answer"
	case r.Output.Unit != r.Expected.Unit:
		s.Comment = fmt.Sprintf("unit %q, want %q", r.Output.Unit, r.Expected.Unit)
	case math.Abs(r.Output.Value-r.Expected.Value) > 0.01:
		s.Comment = fmt.Sprintf("value %g, want %g", r.Output.Value, r.Expected.Value)
	default:
		s.Value = 1
	}
	return s, nil
}
