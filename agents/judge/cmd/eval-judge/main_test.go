/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/sethvargo/go-envconfig"

	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/evals/evalcli"
	"chainguard.dev/driftlessaf/agents/judge"
	"chainguard.dev/driftlessaf/agents/judge/quality"
)

type nopJudge struct{}

func (nopJudge) Judge(context.Context, *judge.Request) (*judge.Judgement, error) {
	return &judge.Judgement{}, nil
}

// The environment's eval settings reach evalcli.Run: EVAL_CONCURRENCY as the
// number of cases in flight, and EVAL_EFFORT as the effort the judge under
// test runs at, which Run accepts only when AppliesEffort is set. The
// meta-judge defaults to a Claude model unless JUDGE_MODEL names another,
// and the recorded model is the judge under test's.
func TestRunSettingsFromEnvironment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		env             map[string]string
		wantConcurrency int
		wantEffort      effort.Level
		wantMetaJudge   string
		wantModel       string
	}{{
		name:          "unset runs one case at a time at the model's own effort",
		env:           map[string]string{},
		wantMetaJudge: "claude-haiku-5-5",
		wantModel:     "gemini-3.5-flash",
	}, {
		name:            "an effort sweep at low, four cases at a time",
		env:             map[string]string{"EVAL_CONCURRENCY": "4", "EVAL_EFFORT": "low"},
		wantConcurrency: 4,
		wantEffort:      effort.Low,
		wantMetaJudge:   "claude-haiku-5-5",
		wantModel:       "gemini-3.5-flash",
	}, {
		name:          "JUDGE_MODEL overrides the meta-judge, JUDGE_UNDER_TEST_MODEL the judge",
		env:           map[string]string{"JUDGE_MODEL": "meta-model", "JUDGE_UNDER_TEST_MODEL": "judge-model"},
		wantMetaJudge: "meta-model",
		wantModel:     "judge-model",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var cfg config
			if err := envconfig.ProcessWith(t.Context(), &envconfig.Config{Target: &cfg, Lookuper: envconfig.MapLookuper(tc.env)}); err != nil {
				t.Fatal(err)
			}
			applyDefaults(&cfg)
			s := quality.New(quality.Config{ExperimentName: cfg.ExperimentName, Judge: nopJudge{}})
			rc := runConfig(&cfg, evalcli.Flags{Gate: true, Thresholds: "thresholds.yaml"}, s)
			if got := rc.Concurrency; got != tc.wantConcurrency {
				t.Errorf("Concurrency: got = %d, want = %d", got, tc.wantConcurrency)
			}
			if !rc.AppliesEffort {
				t.Error("AppliesEffort: got = false, want = true")
			}
			if got := rc.Info.Effort; got != tc.wantEffort {
				t.Errorf("Info.Effort: got = %q, want = %q", got, tc.wantEffort)
			}
			if got := rc.Info.JudgeModel; got != tc.wantMetaJudge {
				t.Errorf("Info.JudgeModel: got = %q, want = %q", got, tc.wantMetaJudge)
			}
			if got := rc.Info.Model; got != tc.wantModel {
				t.Errorf("Info.Model: got = %q, want = %q", got, tc.wantModel)
			}
			if rc.Info.Store != s.Store {
				t.Error("Info.Store: want the suite's trace store")
			}
			if len(rc.Cases) != len(s.Cases) || len(rc.Scorers) != len(s.Scorers) || rc.Task == nil {
				t.Errorf("run config: got %d cases and %d scorers, want the suite's %d and %d", len(rc.Cases), len(rc.Scorers), len(s.Cases), len(s.Scorers))
			}
			if !rc.Gate || rc.GateThresholdsPath != "thresholds.yaml" || rc.AgentName != "judge" {
				t.Errorf("gate: got Gate = %t, GateThresholdsPath = %q, AgentName = %q; want the flags and the judge agent", rc.Gate, rc.GateThresholdsPath, rc.AgentName)
			}
		})
	}
}

// Without a project the command stops before it builds a judge.
func TestRunRequiresProject(t *testing.T) {
	cfg = &config{}
	t.Cleanup(func() { cfg = nil })
	err := run(t.Context(), evalcli.Flags{})
	if err == nil || !strings.Contains(err.Error(), "GOOGLE_CLOUD_PROJECT") {
		t.Errorf("run with no GOOGLE_CLOUD_PROJECT: err = %v, want an error naming the variable", err)
	}
}
