/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package quality

import (
	"slices"

	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/judge"
)

// judgeCase is one judge-quality case: a request for the judge under test,
// the score band its Judgement.Score must land in, and the golden Judgement
// the meta-judge grades the reasoning/suggestions against.
type judgeCase struct {
	name string
	req  judge.Request
	// minScore/maxScore bound the expected Judgement.Score (judge.ScoreRange).
	minScore, maxScore float64
	// golden is the reference Judgement JSON for the meta-judge graders.
	golden string
}

// reasoningCriterion is the per-mode meta-judge rubric for the judge-reasoning
// scorer.
var reasoningCriterion = map[judge.JudgmentMode]string{
	judge.GoldenMode:     "semantic accuracy of reasoning - Evaluate whether the 'reasoning' field correctly explains and justifies the score given. The actual reasoning may be more detailed than the golden answer. Additional accurate details should not be penalized. Focus on whether the core justification is correct, not whether it matches the golden answer's level of detail.",
	judge.BenchmarkMode:  "comparative reasoning accuracy - Evaluate whether the 'reasoning' field correctly explains the comparative assessment and justifies the score given. The reasoning should clearly articulate which response is better and why, comparing specific aspects like completeness, accuracy, clarity, or effectiveness. Focus on whether the comparative logic is sound, not whether it matches a specific reasoning style.",
	judge.StandaloneMode: "standalone reasoning accuracy - Evaluate whether the 'reasoning' field correctly explains how well the response meets the criterion and justifies the score given. The reasoning should focus on criterion compliance, identifying strengths and weaknesses relative to the criterion requirements. Focus on whether the assessment logic is sound for standalone evaluation.",
}

// suggestionsCriterion is the per-mode meta-judge rubric for the
// judge-suggestions scorer.
var suggestionsCriterion = map[judge.JudgmentMode]string{
	judge.GoldenMode:     "appropriateness of suggestions - Evaluate whether the 'suggestions' array follows the scoring rubric guidance. The suggestions should match the score given: 1.0 scores require empty array, 0.75-0.99 scores need specific minor improvements that justify the deduction, 0.50-0.74 scores need improvements addressing notable gaps, and lower scores need comprehensive improvements. Avoid redundant or overly general suggestions.",
	judge.BenchmarkMode:  "suggestion quality and appropriateness - Evaluate whether suggestions are useful and actionable when provided. For equivalent responses (score 0.0), suggestions are not required but may highlight different approaches or strengths. For non-equivalent responses, suggestions should target actual weaknesses in the lower-performing response with specific, actionable improvements. Focus on quality and usefulness of suggestions provided, not whether suggestions are present.",
	judge.StandaloneMode: "standalone suggestion quality - Evaluate whether the 'suggestions' array provides useful improvements for better meeting the criterion. Suggestions should be specific, actionable, and directly target criterion compliance gaps. Empty suggestions are appropriate only for perfect scores (1.0).",
}

// evalMap builds the scorer callback map for this case: the standard
// per-mode judge evals plus the case's score band, and — when a meta-judge
// is supplied — the meta-judge graders. A nil metaJudge omits
// judge-reasoning/judge-suggestions, saving two of the three LLM calls a case
// costs.
func (c judgeCase) evalMap(metaJudge judge.Interface) map[string]evals.ObservableTraceCallback[*judge.Judgement] {
	m := judge.Evals(c.req.Mode)
	m["score-range"] = judge.ScoreRange(c.minScore, c.maxScore)
	if metaJudge != nil {
		m["judge-reasoning"] = judge.NewGoldenEval[*judge.Judgement](metaJudge, reasoningCriterion[c.req.Mode], c.golden)
		m["judge-suggestions"] = judge.NewGoldenEval[*judge.Judgement](metaJudge, suggestionsCriterion[c.req.Mode], c.golden)
	}
	return m
}

// metricNames lists the logical scorer names registered for every case —
// exactly the keys of [judgeCase.evalMap] with no meta-judge; a run with a
// meta-judge registers metaMetricNames on top. PerCaseJudgeScorers
// scores a metric missing from that map as 0 with a "no per-case scorer"
// comment, and a map key missing from the registered list would never be
// scored at all, so TestMetricNamesMatchEvalMap fails if they drift.
var metricNames = []string{
	"no-errors", "valid-score", "check-mode", "has-reasoning", "no-tool-calls",
	"score-range",
}

// metaMetricNames are the meta-judge scorers layered on when a run has a
// meta-judge.
var metaMetricNames = []string{"judge-reasoning", "judge-suggestions"}

// shortNames pins the cases that lead the run order so a --short run (the
// first [evalcli.ShortCaseLimit] cases, the local smoke mode) covers one case
// per judgment mode with an unambiguous expected band. The names are matched against the real case
// names by string, so renaming or removing one of these cases must update
// this list too; TestJudgeCasesShortCoverage fails if they drift.
var shortNames = []string{
	"golden/exact_match",
	"benchmark/clear_bar_winner",
	"standalone/poor_professional_tone",
}

// judgeCases returns the full dataset in run order. The first
// [evalcli.ShortCaseLimit] cases are deliberately one per judgment mode with
// an unambiguous expected band, so a local --short smoke run keeps golden,
// benchmark, AND standalone coverage instead of truncating to golden-only.
func judgeCases() []judgeCase {
	all := slices.Concat(goldenCases(), benchmarkCases(), standaloneCases())
	front := make([]judgeCase, 0, len(shortNames))
	rest := make([]judgeCase, 0, len(all)-len(shortNames))
	for _, c := range all {
		if slices.Contains(shortNames, c.name) {
			front = append(front, c)
		} else {
			rest = append(rest, c)
		}
	}
	return append(front, rest...)
}
