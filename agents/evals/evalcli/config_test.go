/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli

import (
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

func TestApplyDefaultsFillsOnlyEmptyFields(t *testing.T) {
	c := BaseEnvConfig{
		ExperimentName: "from-env", // operator-set: must be preserved
	}
	c.ApplyDefaults(BaseDefaults{
		ExperimentName: "default-exp",
		JudgeModel:     "default-judge",
		AgentName:      "default-agent",
		Model:          "default-model",
		Concurrency:    4,
	})

	if c.ExperimentName != "from-env" {
		t.Errorf("ExperimentName = %q, want preserved %q", c.ExperimentName, "from-env")
	}
	if c.JudgeModel != "default-judge" {
		t.Errorf("JudgeModel = %q, want default %q", c.JudgeModel, "default-judge")
	}
	if c.AgentName != "default-agent" {
		t.Errorf("AgentName = %q, want default %q", c.AgentName, "default-agent")
	}
	if c.Model != "default-model" {
		t.Errorf("Model = %q, want default %q", c.Model, "default-model")
	}
	if c.EvalConcurrency != 4 {
		t.Errorf("EvalConcurrency = %d, want default 4", c.EvalConcurrency)
	}
}

func TestApplyDefaultsConcurrencyEnvOverrideWins(t *testing.T) {
	// EVAL_CONCURRENCY is operator-set (e.g. a local run throttling to
	// sequential or pushing past a CLI default); ApplyDefaults must not
	// clobber it with the CLI's default.
	c := BaseEnvConfig{EvalConcurrency: 2}
	c.ApplyDefaults(BaseDefaults{Concurrency: 4})
	if c.EvalConcurrency != 2 {
		t.Errorf("EvalConcurrency = %d, want preserved 2", c.EvalConcurrency)
	}
}

func TestApplyDefaultsConcurrencyUnsetStaysSequential(t *testing.T) {
	// A CLI that sets no Concurrency default keeps the zero value, which
	// the runners clamp to sequential execution.
	c := BaseEnvConfig{}
	c.ApplyDefaults(BaseDefaults{})
	if c.EvalConcurrency != 0 {
		t.Errorf("EvalConcurrency = %d, want 0 (sequential)", c.EvalConcurrency)
	}
}

func TestApplyDefaultsModelEnvOverrideWins(t *testing.T) {
	// MODEL is operator-set (e.g. an ad-hoc run pinning a model); ApplyDefaults
	// must not clobber it with the CLI's resolved agent model.
	c := BaseEnvConfig{Model: "from-env"}
	c.ApplyDefaults(BaseDefaults{Model: "default-model"})
	if c.Model != "from-env" {
		t.Errorf("Model = %q, want preserved %q", c.Model, "from-env")
	}
}

func TestRunInfoFrom(t *testing.T) {
	c := BaseEnvConfig{
		AgentName:  "agent",
		Model:      "agent-model",
		JudgeModel: "judge-model",
		Effort:     "low",
		Branch:     "main",
		CommitSHA:  "abc123",
	}
	store := &experiment.TraceStore[string]{}
	got := RunInfoFrom(c, store)
	want := &RunInfo[string]{
		Store:      store,
		AgentName:  "agent",
		Model:      "agent-model",
		JudgeModel: "judge-model",
		Branch:     "main",
		CommitSHA:  "abc123",
		Effort:     "low",
	}
	if diff := cmp.Diff(want, got, cmp.Comparer(func(a, b *experiment.TraceStore[string]) bool { return a == b })); diff != "" {
		t.Errorf("RunInfoFrom() mismatch (-want, +got):\n%s", diff)
	}
}

func TestBuildGoldenMap(t *testing.T) {
	type out struct {
		V int `json:"v"`
	}
	cases := []experiment.Case[*string, *out]{
		{Name: "a", Expected: &out{V: 1}},
		{Name: "b", Expected: &out{V: 2}},
	}
	m, err := BuildGoldenMap(cases)
	if err != nil {
		t.Fatal(err)
	}
	if m["a"] != `{"v":1}` || m["b"] != `{"v":2}` {
		t.Errorf("BuildGoldenMap = %v, want a={\"v\":1} b={\"v\":2}", m)
	}
}

func TestDefaultTestdataDir(t *testing.T) {
	// Called directly from this test file, so the caller frame is this file's
	// directory (the evalcli package dir). segs are joined onto it.
	got := DefaultTestdataDir("FALLBACK", "sub", "data")
	if filepath.Base(filepath.Dir(got)) != "sub" || filepath.Base(got) != "data" {
		t.Errorf("DefaultTestdataDir = %q, want it to end with sub/data", got)
	}
	if !filepath.IsAbs(got) {
		t.Errorf("DefaultTestdataDir = %q, want an absolute path resolved from the caller", got)
	}
}
