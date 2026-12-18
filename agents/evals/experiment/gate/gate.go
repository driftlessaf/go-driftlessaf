/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gate

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"chainguard.dev/driftlessaf/agents/evals/experiment/internal/markdown"
	"chainguard.dev/driftlessaf/agents/evals/experiment/stats"
)

// SummaryVersion is the newest summary schema_version the gate reads.
// [ParseSummary] reads a summary without one as version 1 and rejects any other
// version, because the gate may misread a format it does not know. Teach the
// gate a new version before any runner writes it: a gate built from an older
// revision than the runner rejects the newer summary.
const SummaryVersion = 1

// Summary is the eval summary shape the gate reads.
type Summary struct {
	// SchemaVersion is the summary's format version. ParseSummary sets it to
	// SummaryVersion when the summary has none.
	SchemaVersion int                `json:"schema_version,omitempty"`
	Experiment    string             `json:"experiment"`
	Timestamp     string             `json:"timestamp"`
	Means         map[string]float64 `json:"means"`
	// Cases carries the per-case scorer results, used to count how many cases
	// each scorer actually scored for the min_cases guardrail.
	Cases []SummaryCase `json:"cases"`
	// Model is the model the agent under test ran on (e.g.
	// "claude-sonnet-4-6@default"). Optional: older summaries omit it, in which
	// case the comment leaves out the model fragment.
	Model string `json:"model,omitempty"`
	// Comments carries each scorer's reasoning text, keyed case name then scorer
	// name. Optional: older summaries omit it, in which case the comment renders
	// the means table alone.
	Comments map[string]map[string]string `json:"comments,omitempty"`
}

// SummaryCase is one eval case's scores in the summary.
type SummaryCase struct {
	Name   string             `json:"name"`
	Scores map[string]float64 `json:"scores"`
}

// scorerCounts returns, per scorer, the number of cases that produced a score.
func (s Summary) scorerCounts() map[string]int {
	counts := make(map[string]int, len(s.Means))
	for _, c := range s.Cases {
		for scorer := range c.Scores {
			counts[scorer]++
		}
	}
	return counts
}

// scorerStats returns, per scorer, the sample size, standard error and
// bootstrap confidence interval over the cases that produced a score.
func (s Summary) scorerStats() map[string]stats.ScorerStats {
	scores := make(map[string][]float64, len(s.Means))
	for _, c := range s.Cases {
		for scorer, v := range c.Scores {
			scores[scorer] = append(scores[scorer], v)
		}
	}
	out := make(map[string]stats.ScorerStats, len(scores))
	for scorer, vs := range scores {
		out[scorer] = stats.Compute(vs)
	}
	return out
}

// scorerComments returns, per scorer, that scorer's per-case comments sorted by
// case name.
func (s Summary) scorerComments() map[string][]CaseComment {
	if len(s.Comments) == 0 {
		return nil
	}
	names := make([]string, 0, len(s.Comments))
	for name := range s.Comments {
		names = append(names, name)
	}
	sort.Strings(names)

	byScorer := make(map[string][]CaseComment, len(s.Means))
	for _, name := range names {
		for scorer, comment := range s.Comments[name] {
			byScorer[scorer] = append(byScorer[scorer], CaseComment{Case: name, Comment: comment})
		}
	}
	return byScorer
}

// ParseSummary decodes an eval summary, such as one the file sink wrote, and
// validates that it is a version the gate reads and carries per-scorer means.
func ParseSummary(data []byte) (Summary, error) {
	var s Summary
	if err := json.Unmarshal(data, &s); err != nil {
		return Summary{}, fmt.Errorf("decode eval summary: %w", err)
	}
	s.SchemaVersion = cmp.Or(s.SchemaVersion, SummaryVersion)
	if s.SchemaVersion != SummaryVersion {
		return Summary{}, fmt.Errorf("eval summary schema version %d is not supported, want %d", s.SchemaVersion, SummaryVersion)
	}
	if len(s.Means) == 0 {
		return Summary{}, fmt.Errorf("eval summary has no scorer means")
	}
	return s, nil
}

// epsilon is the noise floor for the min_pass comparison so a mean that equals
// its floor within float rounding still passes.
const epsilon = 1e-9

// Row is the gate's per-scorer assessment.
type Row struct {
	Scorer     string
	Mean       float64
	Contracted bool
	MinPass    float64
	// Cases is the number of eval cases that produced a score for this scorer.
	Cases int
	// MinCases is the effective min_cases guardrail for this scorer (the
	// scorer-level override when set, otherwise the agent-level value). Zero
	// means the guardrail is disabled.
	MinCases int
	// Stats is the scorer's uncertainty over the summary's cases, for the
	// comment only: the gate decides on Mean. Zero (N 0) when the summary
	// carries no per-case scores, in which case the comment shows the mean alone.
	Stats stats.ScorerStats
	// Pass is true unless this is a contracted scorer whose mean is below its
	// min_pass floor or whose case count is below its min_cases guardrail.
	Pass bool
	// Comments carries this scorer's per-case reasoning, sorted by case name.
	// Collected for contracted scorers only, and empty when the summary recorded
	// no comment for the scorer.
	Comments []CaseComment
}

// withinNoise reports whether the row's gate result hinges on a mean whose
// interval straddles the floor. It is false when the result does not depend on
// the mean: an uncontracted scorer, a zero floor that no score can cross, or a
// row already failing its min_cases guardrail.
func (r Row) withinNoise() bool {
	if !r.Contracted || r.MinPass <= 0 {
		return false
	}
	if r.MinCases > 0 && r.Cases < r.MinCases {
		return false
	}
	return r.Stats.WithinNoise(r.MinPass)
}

// CaseComment is one case's comment from one scorer, carried into the PR comment
// so the detail behind a score (for example the recovered tool-call errors a
// no-errors run saw) reaches a reader who does not open the run artifact.
type CaseComment struct {
	Case    string
	Comment string
}

// Assessment is the full gate decision for one agent.
type Assessment struct {
	Agent      string
	Experiment string
	// Model is the model the agent ran on, carried through from the summary for
	// the comment. Empty when the summary did not record it.
	Model string
	Rows  []Row
	// Blocked is true when any contracted scorer fell below its floor, scored
	// fewer cases than its min_cases guardrail, or is missing from the run.
	Blocked bool
	// Missing lists contracted scorers absent from the summary means, with the
	// floor the contract promised.
	Missing []MissingScorer
}

// MissingScorer is a contracted scorer that produced no score in the run.
type MissingScorer struct {
	Scorer  string
	MinPass float64
}

// Evaluate applies an agent's contract to an eval summary.
func Evaluate(agent string, th AgentThresholds, s Summary) Assessment {
	a := Assessment{Agent: agent, Experiment: s.Experiment, Model: s.Model}

	counts := s.scorerCounts()
	comments := s.scorerComments()
	scorerStats := s.scorerStats()
	for scorer, mean := range s.Means {
		ct, contracted := th.Scorers[scorer]
		row := Row{
			Scorer:     scorer,
			Mean:       mean,
			Contracted: contracted,
			Cases:      counts[scorer],
			Stats:      scorerStats[scorer],
			Pass:       true,
		}
		if contracted {
			row.MinPass = ct.MinPass
			row.MinCases = cmp.Or(ct.MinCases, th.MinCases)
			row.Comments = comments[scorer]
			if mean < ct.MinPass-epsilon {
				row.Pass = false
				a.Blocked = true
			}
			if row.MinCases > 0 && row.Cases < row.MinCases {
				row.Pass = false
				a.Blocked = true
			}
		}
		a.Rows = append(a.Rows, row)
	}

	for scorer, ct := range th.Scorers {
		if _, ok := s.Means[scorer]; !ok {
			a.Missing = append(a.Missing, MissingScorer{Scorer: scorer, MinPass: ct.MinPass})
			a.Blocked = true
		}
	}

	slices.SortFunc(a.Rows, func(x, y Row) int { return cmp.Compare(x.Scorer, y.Scorer) })
	slices.SortFunc(a.Missing, func(x, y MissingScorer) int { return cmp.Compare(x.Scorer, y.Scorer) })
	return a
}

// CommentMarker is the default first line of a rendered comment: a hidden
// marker a workflow searches for to update its own sticky comment rather than
// post a new one on every push.
const CommentMarker = "<!-- agent-evals-gate -->"

// CommentOption configures RenderComment.
type CommentOption func(*commentConfig)

type commentConfig struct {
	marker string
}

// WithMarker sets the marker line RenderComment writes first, in place of
// CommentMarker, so several workflows can each keep their own sticky comment.
// An empty marker writes no marker line.
func WithMarker(marker string) CommentOption {
	return func(c *commentConfig) {
		c.marker = marker
	}
}

// RenderComment produces the means-table PR comment markdown for an
// assessment. Its first line is CommentMarker unless WithMarker sets another.
func RenderComment(a Assessment, opts ...CommentOption) string {
	cfg := commentConfig{marker: CommentMarker}
	for _, opt := range opts {
		opt(&cfg)
	}
	var b bytes.Buffer
	if cfg.marker != "" {
		fmt.Fprintln(&b, cfg.marker)
	}

	// Glyph in the header (so a multi-agent comment scans at a glance) and on the
	// status line.
	glyph := "✅"
	if a.Blocked {
		glyph = "❌"
	}
	fmt.Fprintf(&b, "## %s Eval gate — %s\n\n", glyph, markdown.CodeSpan(a.Agent))

	if a.Blocked {
		fmt.Fprintf(&b, "❌ **Merge blocked: a contracted scorer failed its gate.**\n\n")
	} else {
		fmt.Fprintf(&b, "✅ All contracted scorers met their `min_pass` floor.\n\n")
	}

	if a.Experiment != "" {
		if a.Model != "" {
			fmt.Fprintf(&b, "Experiment %s · model %s (file backend, single run).\n\n", markdown.CodeSpan(a.Experiment), markdown.CodeSpan(a.Model))
		} else {
			fmt.Fprintf(&b, "Experiment %s (file backend, single run).\n\n", markdown.CodeSpan(a.Experiment))
		}
	}

	fmt.Fprintln(&b, "| Scorer | mean | min_pass | gate |")
	fmt.Fprintln(&b, "|---|---|---|---|")
	for _, r := range a.Rows {
		minPass := "—"
		gate := "informational"
		switch {
		case r.Contracted && !r.Pass:
			minPass = fmt.Sprintf("%.3f", r.MinPass)
			gate = "FAIL"
			if r.MinCases > 0 && r.Cases < r.MinCases {
				gate = fmt.Sprintf("FAIL: %d case(s) scored, min_cases %d", r.Cases, r.MinCases)
			}
		case r.Contracted:
			minPass = fmt.Sprintf("%.3f", r.MinPass)
			gate = "pass"
		}
		mean := fmt.Sprintf("%.3f", r.Mean)
		if r.Stats.N > 0 {
			// Show the gated mean from the summary's means, with the spread from
			// its cases.
			st := r.Stats
			st.Mean = r.Mean
			mean = st.String()
		}
		if r.withinNoise() {
			gate += " (within noise)"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", cell(r.Scorer), mean, minPass, gate)
	}

	for _, m := range a.Missing {
		fmt.Fprintf(&b, "| %s | — | %.3f | FAIL — no score in run |\n", cell(m.Scorer), m.MinPass)
	}

	renderComments(&b, a.Rows)

	fmt.Fprintf(&b, "\n_Absolute single-run threshold._\n")
	return b.String()
}

// cell quotes s, a scorer name from the summary or the contract, as a code span
// for a table cell, so a name cannot add rows, links or other markup to the
// comment. A pipe ends a table cell even inside a code span, so pipes are
// escaped as well.
func cell(s string) string {
	return strings.ReplaceAll(markdown.CodeSpan(s), "|", `\|`)
}

// commentCap is the maximum number of runes in one rendered comment. A no-errors
// comment can name many tool calls, and a sampled scorer adds its median text.
const commentCap = 500

// commentsCap is the maximum number of runes one assessment's comments block
// spends, markup included. A large corpus renders one block per contracted
// scorer and case, so the per comment cap alone leaves the block unbounded. This
// cap bounds one assessment. A caller that joins several assessments into one
// comment bounds the joined body, for example to GitHub's 65536 character
// limit. Every comment survives in the run's summary, so a cut loses no data.
const commentsCap = 16000

// renderComments writes the collected comments of every row, passing and failing,
// as a collapsed details block. The model writes the comment text, so each
// comment goes in a fenced code block, never in a table cell. Comments render in
// row order until the block reaches commentsCap, and a closing line names how
// many the block left out.
func renderComments(b *bytes.Buffer, rows []Row) {
	var body bytes.Buffer
	spent, omitted := 0, 0
	for _, r := range rows {
		if len(r.Comments) == 0 {
			continue
		}
		header := fmt.Sprintf("**%s**\n\n", markdown.CodeSpan(r.Scorer))
		for _, c := range r.Comments {
			text := truncate(c.Comment, commentCap)
			fence := markdown.CodeFence(text)
			block := fmt.Sprintf("%s\n\n%s\n%s\n%s\n\n", markdown.CodeSpan(c.Case), fence, text, fence)
			cost := utf8.RuneCountInString(block)
			if header != "" {
				cost += utf8.RuneCountInString(header)
			}
			if spent+cost > commentsCap {
				omitted++
				continue
			}
			fmt.Fprint(&body, header, block)
			spent += cost
			header = ""
		}
	}
	if body.Len() == 0 {
		return
	}
	if omitted > 0 {
		fmt.Fprintf(&body, "_%d more comment(s) omitted to keep this section inside its size budget. The run's summary carries every comment._\n\n", omitted)
	}
	fmt.Fprint(b, "\n<details><summary>Scorer comments</summary>\n\n")
	fmt.Fprint(b, body.String())
	fmt.Fprint(b, "</details>\n")
}

// truncate shortens s to n runes and adds an ellipsis when it cuts.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// BlockError returns a human-readable error summarising why the gate blocked,
// or nil when the assessment did not block.
func BlockError(a Assessment) error {
	if !a.Blocked {
		return nil
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "agent %q: contracted scorer(s) failed the gate:", a.Agent)
	for _, r := range a.Rows {
		if !r.Contracted || r.Pass {
			continue
		}
		if r.Mean < r.MinPass-epsilon {
			fmt.Fprintf(&b, "\n  - %q: mean %.3f below min_pass %.3f", r.Scorer, r.Mean, r.MinPass)
		}
		if r.MinCases > 0 && r.Cases < r.MinCases {
			fmt.Fprintf(&b, "\n  - %q: only %d case(s) scored, below min_cases %d", r.Scorer, r.Cases, r.MinCases)
		}
	}
	for _, m := range a.Missing {
		fmt.Fprintf(&b, "\n  - %q: no score in run", m.Scorer)
	}
	return fmt.Errorf("%s", b.String())
}
