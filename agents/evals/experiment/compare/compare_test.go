/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package compare_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/compare"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
	"chainguard.dev/driftlessaf/agents/evals/experiment/stats"
)

func summary(commit, judge string, cases ...filesink.CaseRecord) filesink.Summary {
	return filesink.Summary{
		Experiment: "summarizer-eval",
		AgentName:  "summarizer",
		Model:      "gemini-3.5-flash-lite",
		JudgeModel: judge,
		CommitSHA:  commit,
		Cases:      cases,
	}
}

func scored(name, identity string, quality float64, usage *experiment.Usage) filesink.CaseRecord {
	return filesink.CaseRecord{Name: name, Identity: identity, Scores: map[string]float64{"quality": quality}, Usage: usage}
}

func TestCompare(t *testing.T) {
	t.Parallel()

	baseRun := compare.Run{Model: "gemini-3.5-flash-lite", JudgeModel: "claude-haiku-5-5", CommitSHA: "base"}
	candRun := compare.Run{Model: "gemini-3.5-flash-lite", JudgeModel: "claude-haiku-5-5", CommitSHA: "head"}

	tests := []struct {
		name      string
		baseline  filesink.Summary
		candidate filesink.Summary
		want      compare.Result
	}{{
		name: "cases are classified by how they match",
		baseline: summary("base", "claude-haiku-5-5",
			scored("compared", "id-a", 0.5, nil),
			scored("changed", "id-b", 0.5, nil),
			scored("unidentified", "", 0.5, nil),
			filesink.CaseRecord{Name: "task-error", Identity: "id-d", Error: "timeout", Scores: map[string]float64{}},
			scored("scorer-error", "id-e", 0.5, nil),
			scored("removed", "id-f", 0.5, nil),
		),
		candidate: summary("head", "claude-haiku-5-5",
			scored("compared", "id-a", 1, nil),
			scored("changed", "id-b2", 1, nil),
			scored("unidentified", "", 1, nil),
			scored("task-error", "id-d", 1, nil),
			filesink.CaseRecord{Name: "scorer-error", Identity: "id-e", Scores: map[string]float64{}, ScorerErrors: map[string]string{"quality": "judge unavailable"}},
			scored("added", "id-g", 1, nil),
		),
		want: compare.Result{
			Experiment: "summarizer-eval",
			AgentName:  "summarizer",
			Baseline:   baseRun,
			Candidate:  candRun,
			Cases: compare.Cases{
				Compared:     []string{"compared"},
				Changed:      []string{"changed"},
				Unidentified: []string{"unidentified"},
				Incomplete:   []string{"scorer-error", "task-error"},
				Added:        []string{"added"},
				Removed:      []string{"removed"},
			},
			Scorers: []compare.ScorerChange{{
				Name:       "quality",
				Baseline:   stats.ScorerStats{N: 1, Mean: 0.5, CILow: 0.5, CIHigh: 0.5},
				Candidate:  stats.ScorerStats{N: 1, Mean: 1, CILow: 1, CIHigh: 1},
				Difference: stats.ScorerStats{N: 1, Mean: 0.5, CILow: 0.5, CIHigh: 0.5},
			}},
		},
	}, {
		name: "scores and usage are compared per case",
		baseline: summary("base", "claude-haiku-5-5",
			scored("a", "id-a", 0.5, &experiment.Usage{Attempts: 1, PromptTokens: 1000, CacheReadTokens: 200, OutputTokens: 50}),
			scored("b", "id-b", 1, &experiment.Usage{Attempts: 2, PromptTokens: 3000, CacheCreationTokens: 100, OutputTokens: 70}),
			scored("no-usage", "id-c", 1, nil),
		),
		candidate: summary("head", "claude-haiku-5-5",
			scored("a", "id-a", 0.75, &experiment.Usage{Attempts: 1, PromptTokens: 1000, CacheReadTokens: 900, OutputTokens: 40}),
			scored("b", "id-b", 1, &experiment.Usage{Attempts: 1, PromptTokens: 2000, CacheReadTokens: 1500, OutputTokens: 60}),
			scored("no-usage", "id-c", 1, &experiment.Usage{Attempts: 1, PromptTokens: 9999}),
		),
		want: compare.Result{
			Experiment: "summarizer-eval",
			AgentName:  "summarizer",
			Baseline:   baseRun,
			Candidate:  candRun,
			Cases:      compare.Cases{Compared: []string{"a", "b", "no-usage"}},
			Scorers: []compare.ScorerChange{{
				Name:       "quality",
				Baseline:   stats.Compute([]float64{0.5, 1, 1}),
				Candidate:  stats.Compute([]float64{0.75, 1, 1}),
				Difference: stats.Compute([]float64{0.25, 0, 0}),
			}},
			UsageCases:     2,
			BaselineUsage:  compare.Usage{Attempts: 3, PromptTokens: 4000, CacheReadTokens: 200, CacheCreationTokens: 100, OutputTokens: 120},
			CandidateUsage: compare.Usage{Attempts: 2, PromptTokens: 3000, CacheReadTokens: 2400, OutputTokens: 100},
		},
	}, {
		// A scorer that one run did not record contributes to that run's
		// stats only, and to no difference.
		name: "scorer in one run only",
		baseline: summary("base", "claude-haiku-5-5",
			filesink.CaseRecord{Name: "a", Identity: "id-a", Scores: map[string]float64{"quality": 1}},
		),
		candidate: summary("head", "claude-haiku-5-5",
			filesink.CaseRecord{Name: "a", Identity: "id-a", Scores: map[string]float64{"quality": 1, "new-scorer": 0.5}},
		),
		want: compare.Result{
			Experiment: "summarizer-eval",
			AgentName:  "summarizer",
			Baseline:   baseRun,
			Candidate:  candRun,
			Cases:      compare.Cases{Compared: []string{"a"}},
			Scorers: []compare.ScorerChange{{
				Name:      "new-scorer",
				Candidate: stats.ScorerStats{N: 1, Mean: 0.5, CILow: 0.5, CIHigh: 0.5},
			}, {
				Name:       "quality",
				Baseline:   stats.ScorerStats{N: 1, Mean: 1, CILow: 1, CIHigh: 1},
				Candidate:  stats.ScorerStats{N: 1, Mean: 1, CILow: 1, CIHigh: 1},
				Difference: stats.ScorerStats{N: 1, CILow: 0, CIHigh: 0},
			}},
		},
	}, {
		name:      "a different judge leaves quality uncompared",
		baseline:  summary("base", "claude-haiku-5-5", scored("a", "id-a", 0.5, nil)),
		candidate: summary("head", "claude-sonnet-5", scored("a", "id-a", 1, nil)),
		want: compare.Result{
			Experiment:   "summarizer-eval",
			AgentName:    "summarizer",
			Baseline:     baseRun,
			Candidate:    compare.Run{Model: "gemini-3.5-flash-lite", JudgeModel: "claude-sonnet-5", CommitSHA: "head"},
			Cases:        compare.Cases{Compared: []string{"a"}},
			JudgeChanged: true,
		},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := compare.Compare(tt.baseline, tt.candidate)
			if err != nil {
				t.Fatalf("Compare: %v", err)
			}
			if diff := cmp.Diff(tt.want, got, cmpopts.EquateApprox(0, 1e-9)); diff != "" {
				t.Errorf("Compare (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCompareRefusesMismatchedSummaries(t *testing.T) {
	t.Parallel()

	otherExperiment := summary("head", "claude-haiku-5-5")
	otherExperiment.Experiment = "other"
	otherAgent := summary("head", "claude-haiku-5-5")
	otherAgent.AgentName = "other"

	tests := []struct {
		name      string
		candidate filesink.Summary
	}{
		{name: "different experiment", candidate: otherExperiment},
		{name: "different agent", candidate: otherAgent},
		{name: "duplicate case", candidate: summary("head", "claude-haiku-5-5", scored("a", "id-a", 1, nil), scored("a", "id-a", 1, nil))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := compare.Compare(summary("base", "claude-haiku-5-5"), tt.candidate); err == nil {
				t.Error("Compare: got nil error, want the summaries refused")
			}
		})
	}
}

func TestUsageCacheHitRatio(t *testing.T) {
	t.Parallel()

	tests := []struct {
		usage compare.Usage
		want  float64
	}{
		{usage: compare.Usage{}, want: 0},
		{usage: compare.Usage{PromptTokens: 2000, CacheReadTokens: 500}, want: 0.25},
	}
	for _, tt := range tests {
		if got := tt.usage.CacheHitRatio(); got != tt.want {
			t.Errorf("CacheHitRatio(%+v): got = %v, want = %v", tt.usage, got, tt.want)
		}
	}
}
