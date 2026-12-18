/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli

import (
	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

// BaseEnvConfig is the envconfig block every eval CLI shares. A CLI embeds it
// and adds only its agent-specific model/region fields, e.g.:
//
//	type config struct {
//		evalcli.BaseEnvConfig
//		AgentModel  string `env:"AGENT_MODEL,required"`
//		AgentRegion string `env:"AGENT_MODEL_REGION,default=global"`
//	}
//
// The fields whose defaults vary per agent (ExperimentName, JudgeModel,
// AgentName, Model) carry no default tag here; the CLI supplies its own via
// [BaseEnvConfig.ApplyDefaults] after envconfig processing. An operator-set
// env var still wins, because ApplyDefaults only fills fields left empty.
type BaseEnvConfig struct {
	// GoogleProject is the Google Cloud project for a judge or agent on
	// Vertex AI. Evals that call no Vertex AI model leave it empty.
	GoogleProject string `env:"GOOGLE_CLOUD_PROJECT"`
	// ExperimentName names the eval run. Default supplied per CLI.
	ExperimentName string `env:"EXPERIMENT_NAME"`
	// JudgeModel is the model backing the LLM judge. Default supplied per
	// CLI. [RunConfig.ModelValidator] checks it before any case runs.
	JudgeModel string `env:"JUDGE_MODEL"`
	// TestdataDir overrides the fixture directory; empty falls back to the
	// CLI's [DefaultTestdataDir].
	TestdataDir string `env:"TESTDATA_DIR"`
	// OutputDir is where the file sink writes its JSON summary.
	OutputDir string `env:"OUTPUT_DIR"`
	// EvalBackend selects the sink when --backend is unset: file, or a key
	// of [RunConfig.Backends].
	EvalBackend string `env:"EVAL_BACKEND,default=file"`
	// EvalConcurrency is the maximum number of eval cases in flight at once.
	// Zero falls back to the CLI's default (see BaseDefaults.Concurrency),
	// then to sequential. Case throughput is API-bound, so size overrides
	// against provider quota, not runner CPU.
	EvalConcurrency int `env:"EVAL_CONCURRENCY"`
	// Effort is the reasoning effort the agent under test runs at, for an
	// effort sweep. Empty keeps the agent's own effort. A CLI applies it by
	// passing it to its agent and setting [RunConfig.AppliesEffort]; [Run]
	// refuses a set Effort that the CLI does not apply, and records an applied
	// one on every result row.
	Effort effort.Level `env:"EVAL_EFFORT"`
	// AgentName is the logical agent name recorded on every row. Default
	// supplied per CLI.
	AgentName string `env:"AGENT_NAME"`
	// Model is the model the agent under test runs on, recorded on every row
	// so a model bump can be compared against its predecessor. No default tag
	// here: each CLI threads its resolved agent model through [BaseDefaults]
	// via [BaseEnvConfig.ApplyDefaults]; an operator-set MODEL env var still
	// wins.
	Model string `env:"MODEL"`
	// Branch and CommitSHA are the code revision recorded on every row.
	Branch    string `env:"BRANCH"`
	CommitSHA string `env:"COMMIT_SHA"`
	// GateContractYAML supplies the inline threshold contract for `--gate` when
	// --thresholds is not set. The contract entry is resolved by matching this
	// eval's ExperimentName and AgentName.
	GateContractYAML string `env:"EVAL_GATE_CONTRACT_YAML"`
}

// BaseDefaults carries a CLI's defaults for the per-agent fields of
// [BaseEnvConfig] that have no default env tag.
type BaseDefaults struct {
	ExperimentName string
	JudgeModel     string
	AgentName      string
	// Model is the agent-under-test model the CLI defaults to. CLIs pass their
	// resolved agent model so the recorded row carries the actual model
	// rather than requiring a separate MODEL env var.
	Model string
	// Concurrency is the CLI's default for the maximum number of eval cases
	// in flight at once. Zero runs cases sequentially.
	Concurrency int
}

// ApplyDefaults fills the per-agent fields left empty by envconfig with the
// CLI's defaults. Call it after envconfig processing; operator-set env vars
// are already in place and are preserved (only empty fields are filled).
func (c *BaseEnvConfig) ApplyDefaults(d BaseDefaults) {
	if c.ExperimentName == "" {
		c.ExperimentName = d.ExperimentName
	}
	if c.JudgeModel == "" {
		c.JudgeModel = d.JudgeModel
	}
	if c.AgentName == "" {
		c.AgentName = d.AgentName
	}
	if c.Model == "" {
		c.Model = d.Model
	}
	if c.EvalConcurrency == 0 {
		c.EvalConcurrency = d.Concurrency
	}
}

// RunInfoFrom builds the [RunInfo] for [RunConfig.Info] from a
// [BaseEnvConfig] and the CLI's typed trace store.
func RunInfoFrom[O any](c BaseEnvConfig, store *experiment.TraceStore[O]) *RunInfo[O] {
	return &RunInfo[O]{
		Store:      store,
		AgentName:  c.AgentName,
		Model:      c.Model,
		JudgeModel: c.JudgeModel,
		Branch:     c.Branch,
		CommitSHA:  c.CommitSHA,
		Effort:     c.Effort,
	}
}
