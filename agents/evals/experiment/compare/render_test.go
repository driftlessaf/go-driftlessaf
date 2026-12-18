/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package compare_test

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/evals/experiment/compare"
	"chainguard.dev/driftlessaf/agents/evals/experiment/internal/markdown"
	"chainguard.dev/driftlessaf/agents/evals/experiment/stats"
)

func TestRender(t *testing.T) {
	t.Parallel()

	report := compare.Report{
		MissingBaseline: []compare.Suite{{AgentName: "judge", Experiment: "judge-eval"}},
		Duplicates:      []compare.Suite{{AgentName: "summarizer", Experiment: "summarizer-eval"}},
		Results: []compare.Result{{
			Experiment: "summarizer-eval",
			AgentName:  "summarizer",
			Baseline:   compare.Run{Model: "gemini-3.5-flash-lite", JudgeModel: "claude-haiku-5-5", CommitSHA: "0123456789abcdef"},
			Candidate:  compare.Run{Model: "gemini-3.5-flash-lite", JudgeModel: "claude-haiku-5-5", CommitSHA: "fedcba9876543210"},
			Cases: compare.Cases{
				Compared: []string{"a", "b"},
				Changed:  []string{"c"},
				Added:    []string{"d"},
			},
			Scorers: []compare.ScorerChange{{
				Name:       "judge-summary-accuracy",
				Baseline:   stats.ScorerStats{N: 2, Mean: 0.75, CILow: 0.5, CIHigh: 1},
				Candidate:  stats.ScorerStats{N: 2, Mean: 0.875, CILow: 0.75, CIHigh: 1},
				Difference: stats.ScorerStats{N: 2, Mean: 0.125, CILow: 0, CIHigh: 0.25},
			}},
			UsageCases:     2,
			BaselineUsage:  compare.Usage{Attempts: 2, PromptTokens: 4000, CacheReadTokens: 1000, OutputTokens: 100},
			CandidateUsage: compare.Usage{Attempts: 2, PromptTokens: 3000, CacheReadTokens: 2400, OutputTokens: 120},
		}},
	}

	want := "### Change against the base revision\n" +
		"\n" +
		"No baseline summary for `judge` · `judge-eval`, so it was not compared.\n" +
		"\n" +
		"More than one summary for `summarizer` · `summarizer-eval`, so the latest was compared.\n" +
		"\n" +
		"#### `summarizer` · `summarizer-eval`\n" +
		"\n" +
		"| | Base | This PR |\n" +
		"|---|---|---|\n" +
		"| Commit | `0123456789ab` | `fedcba987654` |\n" +
		"| Model | `gemini-3.5-flash-lite` | `gemini-3.5-flash-lite` |\n" +
		"| Judge model | `claude-haiku-5-5` | `claude-haiku-5-5` |\n" +
		"\n" +
		"Compared 2 of 4 cases.\n" +
		"- Fixture changed: `c`\n" +
		"- Only in this PR: `d`\n" +
		"\n" +
		"| Scorer | Base | This PR | Change |\n" +
		"|---|---|---|---|\n" +
		"| `judge-summary-accuracy` | 0.750 (n=2) | 0.875 (n=2) | +0.125 (95% CI +0.000 to +0.250, n=2) |\n" +
		"\n" +
		"Model usage of the agent under test, over 2 cases. Judge calls are not included.\n" +
		"\n" +
		"| | Base | This PR | Change |\n" +
		"|---|---|---|---|\n" +
		"| Prompt tokens | 4000 | 3000 | -1000 (-25.0%) |\n" +
		"| Cache reads | 1000 | 2400 | +1400 (+140.0%) |\n" +
		"| Cache hit ratio | 25.0% | 80.0% | +55.0 points |\n" +
		"| Cache creation | 0 | 0 | +0 |\n" +
		"| Output tokens | 100 | 120 | +20 (+20.0%) |\n" +
		"| Attempts | 2 | 2 | +0 (+0.0%) |\n" +
		"\n" +
		"_Each revision ran once. A provider's prompt cache can be shared with other traffic, " +
		"so the cache rows show what these runs observed, not a controlled measurement._\n"

	if diff := cmp.Diff(want, compare.Render(report)); diff != "" {
		t.Errorf("Render (-want +got):\n%s", diff)
	}
}

// The candidate revision's code writes its summary, so every value from a
// summary must stay inside a code span, and a pipe must not split a table
// cell.
func TestRenderQuotesSummaryText(t *testing.T) {
	t.Parallel()

	hostile := "x` [link](https://example.com) | `y\n\n## heading"
	report := compare.Report{
		Results: []compare.Result{{
			Experiment: hostile,
			AgentName:  hostile,
			Baseline:   compare.Run{Model: hostile, JudgeModel: hostile, CommitSHA: hostile},
			Candidate:  compare.Run{Model: hostile, JudgeModel: hostile, CommitSHA: hostile},
			Cases:      compare.Cases{Compared: []string{hostile}, Changed: []string{hostile}},
			Scorers:    []compare.ScorerChange{{Name: hostile}},
		}},
	}

	out := compare.Render(report)
	// Commits are shortened to 12 characters before they are quoted.
	quotedForms := []string{markdown.CodeSpan(hostile), markdown.CodeSpan(hostile[:12])}

	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "## ") {
			t.Errorf("summary text started a heading: %q", line)
		}

		// The three-column tables have four separators, and the
		// four-column tables five.
		if strings.HasPrefix(line, "|") {
			separators := strings.Count(strings.ReplaceAll(line, `\|`, ""), "|")
			if separators != 4 && separators != 5 {
				t.Errorf("table row has %d separators: %q", separators, line)
			}
		}

		// Outside the quoted spans, no part of the text remains.
		rest := line
		for _, quoted := range quotedForms {
			rest = strings.ReplaceAll(rest, strings.ReplaceAll(quoted, "|", `\|`), "")
			rest = strings.ReplaceAll(rest, quoted, "")
		}
		if strings.Contains(rest, "link") {
			t.Errorf("summary text outside a code span: %q", line)
		}
	}
}
