/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package compare

import (
	"fmt"
	"strings"

	"chainguard.dev/driftlessaf/agents/evals/experiment/internal/markdown"
	"chainguard.dev/driftlessaf/agents/evals/experiment/stats"
)

// Heading is the first line of a rendered report. The sticky PR comment uses a
// section's first heading as the section's collapsed title, so it is fixed
// text.
const Heading = "### Change against the base revision"

// Render returns the report as Markdown for the sticky PR comment. The
// candidate revision's code writes its summary, so every value read from a
// summary is quoted as a code span.
func Render(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", Heading)

	for _, s := range r.MissingBaseline {
		fmt.Fprintf(&b, "No baseline summary for %s, so it was not compared.\n\n", suiteName(s.AgentName, s.Experiment))
	}
	for _, s := range r.MissingCandidate {
		fmt.Fprintf(&b, "No candidate summary for %s, so it was not compared.\n\n", suiteName(s.AgentName, s.Experiment))
	}
	for _, s := range r.Duplicates {
		fmt.Fprintf(&b, "More than one summary for %s, so the latest was compared.\n\n", suiteName(s.AgentName, s.Experiment))
	}

	for _, res := range r.Results {
		renderResult(&b, res)
	}

	fmt.Fprint(&b, "_Each revision ran once. A provider's prompt cache can be shared with other traffic, "+
		"so the cache rows show what these runs observed, not a controlled measurement._\n")

	return b.String()
}

func renderResult(b *strings.Builder, r Result) {
	fmt.Fprintf(b, "#### %s\n\n", suiteName(r.AgentName, r.Experiment))

	fmt.Fprintln(b, "| | Base | This PR |")
	fmt.Fprintln(b, "|---|---|---|")
	fmt.Fprintf(b, "| Commit | %s | %s |\n", cell(shortSHA(r.Baseline.CommitSHA)), cell(shortSHA(r.Candidate.CommitSHA)))
	fmt.Fprintf(b, "| Model | %s | %s |\n", cell(r.Baseline.Model), cell(r.Candidate.Model))
	fmt.Fprintf(b, "| Judge model | %s | %s |\n\n", cell(r.Baseline.JudgeModel), cell(r.Candidate.JudgeModel))

	renderCases(b, r.Cases)

	switch {
	case len(r.Cases.Compared) == 0:
		fmt.Fprint(b, "_No case could be compared._\n\n")
		return
	case r.JudgeChanged:
		fmt.Fprint(b, "_Quality is not compared, because a different judge model graded each run._\n\n")
	default:
		renderScorers(b, r.Scorers)
	}

	renderUsage(b, r)
}

func renderCases(b *strings.Builder, c Cases) {
	total := len(c.Compared) + len(c.Changed) + len(c.Unidentified) + len(c.Incomplete) + len(c.Added) + len(c.Removed)
	fmt.Fprintf(b, "Compared %d of %d cases.\n", len(c.Compared), total)

	for _, group := range []struct {
		label string
		names []string
	}{
		{"Fixture changed", c.Changed},
		{"Fixture not identified", c.Unidentified},
		{"Task or scorer error", c.Incomplete},
		{"Only in this PR", c.Added},
		{"Only in the base", c.Removed},
	} {
		if len(group.names) == 0 {
			continue
		}
		spans := make([]string, 0, len(group.names))
		for _, name := range group.names {
			spans = append(spans, span(name))
		}
		fmt.Fprintf(b, "- %s: %s\n", group.label, strings.Join(spans, ", "))
	}
	fmt.Fprintln(b)
}

func renderScorers(b *strings.Builder, scorers []ScorerChange) {
	fmt.Fprintln(b, "| Scorer | Base | This PR | Change |")
	fmt.Fprintln(b, "|---|---|---|---|")
	for _, s := range scorers {
		fmt.Fprintf(b, "| %s | %s | %s | %s |\n", cell(s.Name), meanCell(s.Baseline), meanCell(s.Candidate), changeCell(s.Difference))
	}
	fmt.Fprintln(b)
}

func renderUsage(b *strings.Builder, r Result) {
	if r.UsageCases == 0 {
		fmt.Fprint(b, "_No compared case recorded usage in both runs._\n\n")
		return
	}

	base, cand := r.BaselineUsage, r.CandidateUsage
	fmt.Fprintf(b, "Model usage of the agent under test, over %d cases. Judge calls are not included.\n\n", r.UsageCases)
	fmt.Fprintln(b, "| | Base | This PR | Change |")
	fmt.Fprintln(b, "|---|---|---|---|")
	tokenRow(b, "Prompt tokens", base.PromptTokens, cand.PromptTokens)
	tokenRow(b, "Cache reads", base.CacheReadTokens, cand.CacheReadTokens)
	fmt.Fprintf(b, "| Cache hit ratio | %.1f%% | %.1f%% | %+.1f points |\n",
		100*base.CacheHitRatio(), 100*cand.CacheHitRatio(), 100*(cand.CacheHitRatio()-base.CacheHitRatio()))
	tokenRow(b, "Cache creation", base.CacheCreationTokens, cand.CacheCreationTokens)
	tokenRow(b, "Output tokens", base.OutputTokens, cand.OutputTokens)
	tokenRow(b, "Attempts", int64(base.Attempts), int64(cand.Attempts))
	fmt.Fprintln(b)
}

func tokenRow(b *strings.Builder, label string, base, cand int64) {
	change := fmt.Sprintf("%+d", cand-base)
	if base != 0 {
		change += fmt.Sprintf(" (%+.1f%%)", 100*float64(cand-base)/float64(base))
	}
	fmt.Fprintf(b, "| %s | %d | %d | %s |\n", label, base, cand, change)
}

func meanCell(s stats.ScorerStats) string {
	if s.N == 0 {
		return "no score"
	}
	return fmt.Sprintf("%.3f (n=%d)", s.Mean, s.N)
}

// changeCell renders the mean per-case difference with its interval. The
// interval comes from the paired differences, so it describes the change
// itself, not either run alone.
func changeCell(d stats.ScorerStats) string {
	switch d.N {
	case 0:
		return "no case scored in both"
	case 1:
		return fmt.Sprintf("%+.3f (n=1)", d.Mean)
	}
	return fmt.Sprintf("%+.3f (95%% CI %+.3f to %+.3f, n=%d)", d.Mean, d.CILow, d.CIHigh, d.N)
}

func suiteName(agent, experiment string) string {
	return span(agent) + " · " + span(experiment)
}

// cell quotes s for a table cell. A pipe ends a GitHub table cell even inside
// a code span, so pipes are escaped as well.
func cell(s string) string {
	return strings.ReplaceAll(span(s), "|", `\|`)
}

// span quotes s as a code span, or renders a dash when s is empty.
func span(s string) string {
	if s == "" {
		return "–"
	}
	return markdown.CodeSpan(s)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
