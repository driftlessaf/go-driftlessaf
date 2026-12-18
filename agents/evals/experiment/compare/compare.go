/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package compare

import (
	"fmt"
	"maps"
	"slices"

	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
	"chainguard.dev/driftlessaf/agents/evals/experiment/stats"
)

// Run identifies one side of a comparison.
type Run struct {
	Model      string
	JudgeModel string
	CommitSHA  string
}

// Cases lists the case names of the two summaries by how they were matched.
// Only Compared cases contribute to quality and usage.
type Cases struct {
	// Compared cases have the same identity in both runs, and neither run
	// recorded a task or scorer error for them.
	Compared []string
	// Changed cases have different identities, so their fixtures differ.
	Changed []string
	// Unidentified cases have no identity in at least one run, so they cannot
	// be shown to have run on the same fixture.
	Unidentified []string
	// Incomplete cases recorded a task or scorer error in at least one run.
	Incomplete []string
	// Added cases exist only in the candidate, and Removed only in the
	// baseline.
	Added   []string
	Removed []string
}

// ScorerChange compares one scorer over the compared cases.
type ScorerChange struct {
	Name      string
	Baseline  stats.ScorerStats
	Candidate stats.ScorerStats
	// Difference summarises the per-case candidate score minus the baseline
	// score, over the cases both runs scored. Its interval is the uncertainty
	// of the change itself.
	Difference stats.ScorerStats
}

// Usage is the model usage of one run, summed over the compared cases.
type Usage struct {
	Attempts            int
	PromptTokens        int64
	CacheReadTokens     int64
	CacheCreationTokens int64
	OutputTokens        int64
}

// CacheHitRatio is the fraction of prompt tokens served from cache. It is 0
// when the run processed no prompt tokens.
func (u Usage) CacheHitRatio() float64 {
	if u.PromptTokens == 0 {
		return 0
	}
	return float64(u.CacheReadTokens) / float64(u.PromptTokens)
}

// Result compares one suite between a baseline and a candidate run.
type Result struct {
	Experiment string
	AgentName  string
	Baseline   Run
	Candidate  Run
	Cases      Cases
	// JudgeChanged reports that the runs were graded by different judge
	// models. Their scores then measure different things, so Scorers is
	// empty.
	JudgeChanged bool
	Scorers      []ScorerChange
	// UsageCases is the number of compared cases for which both runs recorded
	// usage. BaselineUsage and CandidateUsage sum those cases.
	UsageCases     int
	BaselineUsage  Usage
	CandidateUsage Usage
}

// Compare compares two summaries of the same suite.
func Compare(baseline, candidate filesink.Summary) (Result, error) {
	if baseline.Experiment != candidate.Experiment {
		return Result{}, fmt.Errorf("experiments differ: baseline %q, candidate %q", baseline.Experiment, candidate.Experiment)
	}
	if baseline.AgentName != candidate.AgentName {
		return Result{}, fmt.Errorf("agents differ: baseline %q, candidate %q", baseline.AgentName, candidate.AgentName)
	}

	baseCases, err := indexCases(baseline)
	if err != nil {
		return Result{}, fmt.Errorf("baseline: %w", err)
	}
	candCases, err := indexCases(candidate)
	if err != nil {
		return Result{}, fmt.Errorf("candidate: %w", err)
	}

	r := Result{
		Experiment:   baseline.Experiment,
		AgentName:    baseline.AgentName,
		Baseline:     Run{Model: baseline.Model, JudgeModel: baseline.JudgeModel, CommitSHA: baseline.CommitSHA},
		Candidate:    Run{Model: candidate.Model, JudgeModel: candidate.JudgeModel, CommitSHA: candidate.CommitSHA},
		JudgeChanged: baseline.JudgeModel != candidate.JudgeModel,
	}

	names := make(map[string]struct{}, len(baseCases)+len(candCases))
	for name := range baseCases {
		names[name] = struct{}{}
	}
	for name := range candCases {
		names[name] = struct{}{}
	}

	var compared [][2]filesink.CaseRecord
	for _, name := range slices.Sorted(maps.Keys(names)) {
		base, inBase := baseCases[name]
		cand, inCand := candCases[name]
		switch {
		case !inBase:
			r.Cases.Added = append(r.Cases.Added, name)
		case !inCand:
			r.Cases.Removed = append(r.Cases.Removed, name)
		case base.Identity == "" || cand.Identity == "":
			r.Cases.Unidentified = append(r.Cases.Unidentified, name)
		case base.Identity != cand.Identity:
			r.Cases.Changed = append(r.Cases.Changed, name)
		case !complete(base) || !complete(cand):
			r.Cases.Incomplete = append(r.Cases.Incomplete, name)
		default:
			r.Cases.Compared = append(r.Cases.Compared, name)
			compared = append(compared, [2]filesink.CaseRecord{base, cand})
		}
	}

	if !r.JudgeChanged {
		r.Scorers = compareScorers(compared)
	}
	r.UsageCases, r.BaselineUsage, r.CandidateUsage = compareUsage(compared)

	return r, nil
}

func indexCases(s filesink.Summary) (map[string]filesink.CaseRecord, error) {
	cases := make(map[string]filesink.CaseRecord, len(s.Cases))
	for _, c := range s.Cases {
		if _, ok := cases[c.Name]; ok {
			return nil, fmt.Errorf("duplicate case %q", c.Name)
		}
		cases[c.Name] = c
	}
	return cases, nil
}

func complete(c filesink.CaseRecord) bool {
	return c.Error == "" && len(c.ScorerErrors) == 0
}

func compareScorers(cases [][2]filesink.CaseRecord) []ScorerChange {
	scorers := map[string]struct{}{}
	for _, pair := range cases {
		for _, c := range pair {
			for name := range c.Scores {
				scorers[name] = struct{}{}
			}
		}
	}

	changes := make([]ScorerChange, 0, len(scorers))
	for _, name := range slices.Sorted(maps.Keys(scorers)) {
		var base, cand, diff []float64
		for _, pair := range cases {
			b, inBase := pair[0].Scores[name]
			c, inCand := pair[1].Scores[name]
			if inBase {
				base = append(base, b)
			}
			if inCand {
				cand = append(cand, c)
			}
			if inBase && inCand {
				diff = append(diff, c-b)
			}
		}

		changes = append(changes, ScorerChange{
			Name:       name,
			Baseline:   stats.Compute(base),
			Candidate:  stats.Compute(cand),
			Difference: stats.Compute(diff),
		})
	}

	return changes
}

func compareUsage(cases [][2]filesink.CaseRecord) (int, Usage, Usage) {
	var n int
	var base, cand Usage
	for _, pair := range cases {
		if pair[0].Usage == nil || pair[1].Usage == nil {
			continue
		}
		n++
		base.add(*pair[0].Usage)
		cand.add(*pair[1].Usage)
	}
	return n, base, cand
}

func (u *Usage) add(c experiment.Usage) {
	u.Attempts += c.Attempts
	u.PromptTokens += c.PromptTokens
	u.CacheReadTokens += c.CacheReadTokens
	u.CacheCreationTokens += c.CacheCreationTokens
	u.OutputTokens += c.OutputTokens
}
