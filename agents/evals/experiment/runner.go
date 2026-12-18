/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"

	"chainguard.dev/driftlessaf/agents/evals/experiment/stats"
)

// ScorerStats is the per-scorer uncertainty summary [Result.StatsByScorer]
// returns. It lives in the stdlib-only [stats] package so light consumers such
// as the gate can use it without importing this package's dependencies.
type ScorerStats = stats.ScorerStats

// Runner runs a single evaluation experiment against a chosen sink.
//
// Each implementation records results in one sink, such as a JSON summary on
// disk or one event per score sent to a broker. Every implementation receives
// the same Opts and produces a Result whose Permalink and SummaryByScorer the
// caller treats opaquely.
type Runner[I, O any] interface {
	RunExperiment(ctx context.Context, opts Opts[I, O]) (Result, error)
}

// Opts configures a single experiment run.
type Opts[I, O any] struct {
	// ExperimentName is the human-readable label for this run. Runners
	// surface it however they record results, such as a summary file name
	// prefix or an experiment name column.
	ExperimentName string

	// Cases is the dataset to run. Order is preserved.
	Cases []Case[I, O]

	// Task is the function under evaluation. It receives one Case.Input at
	// a time and returns the agent's output. The task is responsible for
	// instrumenting itself (OTel spans, agenttrace.Trace capture) — the
	// runner does not wrap or intercept it.
	Task TaskFunc[I, O]

	// Scorers are evaluated after each Task invocation. Each scorer is
	// called once per case with the TaskResult; the returned Score is
	// written to the backend.
	Scorers []Scorer[I, O]

	// Concurrency is the maximum number of cases in flight at once in
	// [ExecuteCases]. Values <= 1 run cases sequentially, preserving the
	// historical behavior. Case throughput is API-bound (agent tool loops
	// and judge calls), so size this against provider quota, not CPU.
	Concurrency int
}

// Case is one input/expected-output pair plus optional metadata. Runners pass
// Metadata values through to their sink, such as fields in a JSON summary or
// filterable columns.
type Case[I, O any] struct {
	Name     string
	Input    I
	Expected O
	Metadata map[string]any
	// Identity is a digest of every fixture value the Task and scorers read
	// for this case, built with [CaseIdentity]. Two runs whose case has the
	// same Identity ran on the same fixture. Empty means the loader could not
	// identify everything the case reads.
	Identity string
}

// CaseIdentity returns a digest of an ordered list of fixture values, for
// [Case.Identity]. Each part is length-prefixed, so moving bytes from one part
// to the next changes the digest.
func CaseIdentity(parts ...[]byte) string {
	digest := sha256.New()
	var size [8]byte
	for _, part := range parts {
		binary.BigEndian.PutUint64(size[:], uint64(len(part)))
		digest.Write(size[:])
		digest.Write(part)
	}

	return "sha256:" + hex.EncodeToString(digest.Sum(nil))
}

// TaskFunc is the agent under test. The runner calls it once per Case with
// the case input and the run-scoped context.
type TaskFunc[I, O any] func(ctx context.Context, input I) (O, error)

// TaskResult is what a Scorer sees: the input, the expected output (zero
// value if the case has no golden), and the actual output produced by the
// Task. Scorers may pull additional context (e.g. captured agenttrace.Trace)
// out of side channels — see [TraceStore] for the canonical pattern.
type TaskResult[I, O any] struct {
	Input    I
	Output   O
	Expected O
	// Err is the error the Task returned, or nil when it succeeded.
	Err error
}

// Scorer evaluates a single TaskResult and returns one Score. Multiple
// scorers can run against the same TaskResult — they're listed in
// Opts.Scorers and applied sequentially.
type Scorer[I, O any] interface {
	Name() string
	Score(ctx context.Context, r TaskResult[I, O]) (Score, error)
}

// Score is a single named numeric grade in [0, 1]. Comment is optional
// adapter-recorded prose (judge reasoning, failure message, etc.).
type Score struct {
	Name    string
	Value   float64
	Comment string
}

// Result is what every runner returns from RunExperiment. The concrete
// type is runner-specific; callers use it through this interface.
type Result interface {
	// Permalink returns a URL to inspect this run, such as a file:// path to
	// a summary or a dashboard link.
	Permalink() (string, error)

	// SummaryByScorer returns the mean score per scorer name across all
	// cases in the run. Useful for CI threshold gates.
	SummaryByScorer() map[string]float64

	// StatsByScorer returns the sample size, mean, standard error and 95%
	// bootstrap confidence interval per scorer name, so a reader can tell a
	// regression from noise. It holds the same scorers as SummaryByScorer; a
	// scorer that produced no score is omitted rather than reported with N 0.
	StatsByScorer() map[string]ScorerStats
}
