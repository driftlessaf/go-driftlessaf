/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// eval-judge runs the model-quality suite of the LLM judge
// (chainguard.dev/driftlessaf/agents/judge/quality) against a judge on Vertex
// AI, and writes the results with the file sink. Each case sends one
// judge.Request and scores the Judgement structurally (no-errors,
// valid-score, check-mode, has-reasoning, no-tool-calls) and against the
// case's expected score band (score-range). With META_JUDGE=true a second
// judge also grades the reasoning and suggestions against a golden Judgement
// (judge-reasoning, judge-suggestions).
//
// Run it with --gate and --thresholds to fail on scores below a threshold
// contract.
//
// Required environment variables:
//
//	GOOGLE_CLOUD_PROJECT    – Google Cloud project for Vertex AI (the judge
//	                          under test and the meta-judge)
//
// Optional environment variables:
//
//	JUDGE_UNDER_TEST_MODEL  – model of the judge under test (default gemini-3.5-flash)
//	JUDGE_UNDER_TEST_REGION – region of the judge under test (default global)
//	META_JUDGE              – "true" adds the meta-judge scorers, two extra
//	                          model calls per case (default false)
//	JUDGE_MODEL             – meta-judge model (default claude-haiku-5-5)
//	OUTPUT_DIR              – where the file sink writes its summary
//	EVAL_CONCURRENCY        – cases in flight at once (default 1)
//	EVAL_EFFORT             – effort the judge under test runs at (default: the model's own)
//	AGENT_NAME, MODEL, BRANCH, COMMIT_SHA – run metadata recorded in the summary
package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/chainguard-dev/clog"
	"github.com/sethvargo/go-envconfig"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals/evalcli"
	"chainguard.dev/driftlessaf/agents/judge"
	"chainguard.dev/driftlessaf/agents/judge/quality"
)

type config struct {
	evalcli.BaseEnvConfig
	// The agent under test is itself the LLM judge, so its model gets a
	// dedicated env var: JUDGE_MODEL (BaseEnvConfig) remains the meta-judge
	// that grades reasoning and suggestions. The default is the model the
	// cases' score bands were calibrated against. Grading another judge
	// model requires revisiting the bands.
	JudgeUnderTestModel  string `env:"JUDGE_UNDER_TEST_MODEL,default=gemini-3.5-flash"`
	JudgeUnderTestRegion string `env:"JUDGE_UNDER_TEST_REGION,default=global"`
	// MetaJudge enables the judge-reasoning and judge-suggestions scorers.
	// They cost two of the three model calls a case makes, so they are off
	// by default.
	MetaJudge bool `env:"META_JUDGE,default=false"`
}

// cfg is assigned in main rather than at package init so that building the
// test binary does not require the CLI's environment variables.
var cfg *config

func mustConfig() *config {
	c := &config{}
	envconfig.MustProcess(context.Background(), c)
	applyDefaults(c)
	return c
}

// applyDefaults fills the per-agent fields the environment left empty.
func applyDefaults(c *config) {
	c.ApplyDefaults(evalcli.BaseDefaults{
		ExperimentName: "judge-eval",
		// The meta-judge is a Claude model, so it does not share a family
		// with the Gemini judges under test that it grades.
		JudgeModel: "claude-haiku-5-5",
		AgentName:  "judge",
		// Record the model the judge under test runs on, so a model bump can
		// be compared against its predecessor. A MODEL override still wins.
		Model: c.JudgeUnderTestModel,
	})
}

func main() {
	cfg = mustConfig()
	evalcli.MainWithGate(cfg.EvalBackend, run)
}

func run(ctx context.Context, f evalcli.Flags) error {
	if cfg.GoogleProject == "" {
		return errors.New("GOOGLE_CLOUD_PROJECT is required: the judges run on Vertex AI")
	}
	ctx = agenttrace.WithPayloadsEnabled(ctx, true)

	// An unset EVAL_EFFORT sends no effort, so the model keeps its default.
	judgeUnderTest, err := judge.NewVertex(ctx, cfg.GoogleProject, cfg.JudgeUnderTestRegion, cfg.JudgeUnderTestModel,
		judge.WithEffort(cfg.Effort))
	if err != nil {
		return fmt.Errorf("judge.NewVertex: %w", err)
	}

	var metaJudge judge.Interface
	if cfg.MetaJudge {
		metaJudge, err = evalcli.NewVertexJudge(ctx, cfg.GoogleProject, cfg.JudgeModel)
		if err != nil {
			return fmt.Errorf("NewVertexJudge: %w", err)
		}
	}

	s := quality.New(quality.Config{ExperimentName: cfg.ExperimentName, Judge: judgeUnderTest, MetaJudge: metaJudge})
	clog.InfoContextf(ctx, "loaded %d judge cases", len(s.Cases))
	return evalcli.Run(ctx, runConfig(cfg, f, s))
}

// runConfig carries the suite and the run settings that come from flags and
// the environment, EVAL_CONCURRENCY and EVAL_EFFORT among them, into
// evalcli.Run. run passes EVAL_EFFORT to the judge under test, so the run
// applies it.
func runConfig(cfg *config, f evalcli.Flags, s quality.Suite) evalcli.RunConfig[*string, *judge.Judgement] {
	return evalcli.RunConfig[*string, *judge.Judgement]{
		ExperimentName:     cfg.ExperimentName,
		Backend:            f.Backend,
		OutputDir:          cfg.OutputDir,
		Short:              f.Short,
		Cases:              s.Cases,
		Task:               s.Task,
		Scorers:            s.Scorers,
		Concurrency:        cfg.EvalConcurrency,
		Info:               evalcli.RunInfoFrom(cfg.BaseEnvConfig, s.Store),
		AppliesEffort:      true,
		AgentName:          cfg.AgentName,
		Gate:               f.Gate,
		GateThresholdsPath: f.Thresholds,
		GateContractYAML:   cfg.GateContractYAML,
	}
}
