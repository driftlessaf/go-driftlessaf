/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gate

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"

	"chainguard.dev/driftlessaf/agents/evals/experiment/stats"
)

const sampleContract = `
agents:
  reviewer:
    experiment: reviewer-eval
    agent_name: reviewer
    scorers:
      no-errors:
        min_pass: 1.0
      judge-diagnostic-correctness:
        min_pass: 0.80
`

func TestParseContract(t *testing.T) {
	c, err := ParseContract([]byte(sampleContract))
	if err != nil {
		t.Fatalf("ParseContract: %v", err)
	}
	th, ok := c.Agent("reviewer")
	if !ok {
		t.Fatalf("agent reviewer not found")
	}
	if th.Experiment != "reviewer-eval" {
		t.Errorf("experiment = %q, want reviewer-eval", th.Experiment)
	}
	if got := th.Scorers["judge-diagnostic-correctness"].MinPass; got != 0.80 {
		t.Errorf("judge-diagnostic-correctness min_pass = %v, want 0.80", got)
	}
	if _, ok := c.Agent("nope"); ok {
		t.Errorf("unexpected agent nope found")
	}
}

func TestParseContractMinCases(t *testing.T) {
	c, err := ParseContract([]byte(`
agents:
  reviewer:
    experiment: reviewer-eval
    min_cases: 3
    scorers:
      no-errors:
        min_pass: 1.0
        min_cases: 5
      judge-diagnostic-correctness:
        min_pass: 0.80
`))
	if err != nil {
		t.Fatalf("ParseContract: %v", err)
	}
	th, _ := c.Agent("reviewer")
	if th.MinCases != 3 {
		t.Errorf("agent min_cases = %d, want 3", th.MinCases)
	}
	if got := th.Scorers["no-errors"].MinCases; got != 5 {
		t.Errorf("no-errors min_cases = %d, want 5", got)
	}
	if got := th.Scorers["judge-diagnostic-correctness"].MinCases; got != 0 {
		t.Errorf("judge-diagnostic-correctness min_cases = %d, want 0 (omitted)", got)
	}
}

func TestParseContractSamples(t *testing.T) {
	c, err := ParseContract([]byte(`
agents:
  reviewer:
    experiment: reviewer-eval
    scorers:
      no-errors:
        min_pass: 1.0
      judge-diagnostic-correctness:
        min_pass: 0.80
        samples: 5
`))
	if err != nil {
		t.Fatalf("ParseContract: %v", err)
	}
	th, _ := c.Agent("reviewer")
	if got := th.Scorers["judge-diagnostic-correctness"].Samples; got != 5 {
		t.Errorf("judge-diagnostic-correctness samples = %d, want 5", got)
	}
	if got := th.Scorers["no-errors"].Samples; got != 0 {
		t.Errorf("no-errors samples = %d, want 0 (omitted)", got)
	}
}

func TestParseContractRejectsSamples(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want string
	}{
		"negative": {
			in:   "agents:\n  a:\n    experiment: x\n    scorers:\n      s:\n        min_pass: 1.0\n        samples: -1\n",
			want: `agent "a" scorer "s": samples -1 must not be negative`,
		},
		"even": {
			in:   "agents:\n  a:\n    experiment: x\n    scorers:\n      s:\n        min_pass: 1.0\n        samples: 4\n",
			want: `agent "a" scorer "s": samples 4 must be odd`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseContract([]byte(tc.in))
			if err == nil {
				t.Fatalf("ParseContract: got = nil error, want validation error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestParseContractRejectsUnknownFields(t *testing.T) {
	for name, in := range map[string]string{
		"agent level":  "agents:\n  a:\n    experiment: x\n    bogus: true\n    scorers:\n      s:\n        min_pass: 1.0\n",
		"scorer level": "agents:\n  a:\n    experiment: x\n    scorers:\n      s:\n        min_pass: 1.0\n        samples: 5\n        bogus: true\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseContract([]byte(in)); err == nil {
				t.Errorf("ParseContract: got = nil error, want error on unknown field")
			}
		})
	}
}

func TestParseContractValidates(t *testing.T) {
	for name, in := range map[string]string{
		"no agents":                 "agents: {}\n",
		"no experiment":             "agents:\n  a:\n    scorers:\n      s:\n        min_pass: 1.0\n",
		"no scorers":                "agents:\n  a:\n    experiment: x\n    scorers: {}\n",
		"min_pass high":             "agents:\n  a:\n    experiment: x\n    scorers:\n      s:\n        min_pass: 1.5\n",
		"negative agent min_cases":  "agents:\n  a:\n    experiment: x\n    min_cases: -1\n    scorers:\n      s:\n        min_pass: 1.0\n",
		"negative scorer min_cases": "agents:\n  a:\n    experiment: x\n    scorers:\n      s:\n        min_pass: 1.0\n        min_cases: -3\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseContract([]byte(in)); err == nil {
				t.Errorf("ParseContract: got = nil error, want validation error")
			}
		})
	}
}

func TestParseContractRejectsOmittedMinPass(t *testing.T) {
	for name, in := range map[string]string{
		"key absent":   "agents:\n  a:\n    experiment: x\n    scorers:\n      s:\n        min_cases: 2\n",
		"empty scorer": "agents:\n  a:\n    experiment: x\n    scorers:\n      s: {}\n",
		"null value":   "agents:\n  a:\n    experiment: x\n    scorers:\n      s:\n        min_pass:\n",
		"tilde null":   "agents:\n  a:\n    experiment: x\n    scorers:\n      s:\n        min_pass: ~\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseContract([]byte(in))
			if err == nil {
				t.Fatalf("ParseContract: got = nil error, want error on omitted min_pass")
			}
			want := `agent "a" scorer "s": min_pass is required`
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to contain %q", err, want)
			}
		})
	}
}

func TestParseContractAllowsExplicitZeroMinPass(t *testing.T) {
	c, err := ParseContract([]byte("agents:\n  a:\n    experiment: x\n    scorers:\n      s:\n        min_pass: 0\n"))
	if err != nil {
		t.Fatalf("ParseContract: %v", err)
	}
	th, _ := c.Agent("a")
	if got := th.Scorers["s"].MinPass; got != 0 {
		t.Errorf("min_pass = %v, want 0", got)
	}
}

func thresholds() AgentThresholds {
	return AgentThresholds{
		Experiment: "reviewer-eval",
		Scorers: map[string]ScorerThreshold{
			"no-errors":                    {MinPass: 1.0},
			"judge-diagnostic-correctness": {MinPass: 0.80},
		},
	}
}

func TestEvaluatePass(t *testing.T) {
	s := Summary{
		Experiment: "reviewer-eval",
		Means: map[string]float64{
			"no-errors":                    1.0,
			"judge-diagnostic-correctness": 0.85,
			"valid-tool-calls":             0.5, // uncontracted, low: must not gate
		},
	}
	a := Evaluate("reviewer", thresholds(), s)
	if a.Blocked {
		t.Fatalf("Blocked = true, want false: %v", BlockError(a))
	}
	if err := BlockError(a); err != nil {
		t.Errorf("BlockError = %v, want nil", err)
	}
	out := RenderComment(a)
	if !strings.Contains(out, CommentMarker) {
		t.Errorf("comment missing marker")
	}
	if !strings.Contains(out, "All contracted scorers met") {
		t.Errorf("comment missing pass headline:\n%s", out)
	}
	// Uncontracted low scorer is reported but informational.
	if !strings.Contains(out, "informational") {
		t.Errorf("uncontracted scorer not reported as informational:\n%s", out)
	}
}

func TestEvaluateFailBelowFloor(t *testing.T) {
	s := Summary{
		Experiment: "reviewer-eval",
		Means: map[string]float64{
			"no-errors":                    1.0,
			"judge-diagnostic-correctness": 0.50, // below 0.80
		},
	}
	a := Evaluate("reviewer", thresholds(), s)
	if !a.Blocked {
		t.Fatalf("Blocked = false, want true")
	}
	err := BlockError(a)
	if err == nil {
		t.Fatalf("BlockError = nil, want error")
	}
	if !strings.Contains(err.Error(), "judge-diagnostic-correctness") {
		t.Errorf("BlockError missing failing scorer: %v", err)
	}
	if !strings.Contains(RenderComment(a), "Merge blocked") {
		t.Errorf("comment missing blocked headline")
	}
}

func TestRenderCommentGlyphsAndModel(t *testing.T) {
	pass := Evaluate("reviewer", thresholds(), Summary{
		Experiment: "reviewer-eval",
		Model:      "claude-sonnet-4-6@default",
		Means:      map[string]float64{"no-errors": 1.0, "judge-diagnostic-correctness": 0.85},
	})
	out := RenderComment(pass)
	if !strings.Contains(out, "## ✅ Eval gate") {
		t.Errorf("pass comment missing ✅ header:\n%s", out)
	}
	if !strings.Contains(out, "✅ All contracted scorers met") {
		t.Errorf("pass comment missing ✅ status line:\n%s", out)
	}
	if !strings.Contains(out, "model `claude-sonnet-4-6@default`") {
		t.Errorf("comment missing model fragment:\n%s", out)
	}

	blocked := Evaluate("reviewer", thresholds(), Summary{
		Experiment: "reviewer-eval",
		Means:      map[string]float64{"no-errors": 1.0, "judge-diagnostic-correctness": 0.50},
	})
	out = RenderComment(blocked)
	if !strings.Contains(out, "## ❌ Eval gate") {
		t.Errorf("blocked comment missing ❌ header:\n%s", out)
	}
	if !strings.Contains(out, "❌ **Merge blocked") {
		t.Errorf("blocked comment missing ❌ status line:\n%s", out)
	}
	// A summary without a model omits the fragment rather than printing an empty one.
	if strings.Contains(out, "model ``") {
		t.Errorf("comment rendered empty model fragment:\n%s", out)
	}
}

func TestEvaluateFailMissingContractedScorer(t *testing.T) {
	s := Summary{
		Experiment: "reviewer-eval",
		Means: map[string]float64{
			"no-errors": 1.0,
			// judge-diagnostic-correctness absent
		},
	}
	a := Evaluate("reviewer", thresholds(), s)
	if !a.Blocked {
		t.Fatalf("Blocked = false, want true for missing contracted scorer")
	}
	if len(a.Missing) != 1 || a.Missing[0].Scorer != "judge-diagnostic-correctness" {
		t.Fatalf("Missing = %+v, want judge-diagnostic-correctness", a.Missing)
	}
	if !strings.Contains(RenderComment(a), "no score in run") {
		t.Errorf("comment missing 'no score in run'")
	}
}

func TestEvaluateBoundaryEqualsFloor(t *testing.T) {
	s := Summary{
		Means: map[string]float64{
			"no-errors":                    1.0,
			"judge-diagnostic-correctness": 0.80, // exactly the floor: passes
		},
	}
	if a := Evaluate("reviewer", thresholds(), s); a.Blocked {
		t.Errorf("mean exactly at floor should pass, got blocked")
	}
}

// summaryWithCases builds a passing-means summary where every scorer scored n cases.
func summaryWithCases(n int) Summary {
	s := Summary{
		Experiment: "reviewer-eval",
		Means: map[string]float64{
			"no-errors":                    1.0,
			"judge-diagnostic-correctness": 0.85,
		},
	}
	for i := range n {
		s.Cases = append(s.Cases, SummaryCase{
			Name: fmt.Sprintf("case-%d", i),
			Scores: map[string]float64{
				"no-errors":                    1.0,
				"judge-diagnostic-correctness": 0.85,
			},
		})
	}
	return s
}

func TestEvaluateMinCases(t *testing.T) {
	for name, tc := range map[string]struct {
		agentMin  int
		scorerMin map[string]int
		summary   Summary
		blocked   bool
	}{
		"omitted disables guardrail": {
			summary: summaryWithCases(0),
		},
		"agent-level met": {
			agentMin: 2,
			summary:  summaryWithCases(2),
		},
		"agent-level violated": {
			agentMin: 3,
			summary:  summaryWithCases(2),
			blocked:  true,
		},
		"scorer override raises agent level": {
			agentMin:  2,
			scorerMin: map[string]int{"no-errors": 5},
			summary:   summaryWithCases(2),
			blocked:   true,
		},
		"scorer-level violated without agent level": {
			scorerMin: map[string]int{"no-errors": 3},
			summary:   summaryWithCases(2),
			blocked:   true,
		},
		"summary without cases fails closed": {
			agentMin: 1,
			summary: Summary{
				Experiment: "reviewer-eval",
				Means: map[string]float64{
					"no-errors":                    1.0,
					"judge-diagnostic-correctness": 0.85,
				},
			},
			blocked: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			th := thresholds()
			th.MinCases = tc.agentMin
			for scorer, n := range tc.scorerMin {
				ct := th.Scorers[scorer]
				ct.MinCases = n
				th.Scorers[scorer] = ct
			}
			a := Evaluate("reviewer", th, tc.summary)
			if a.Blocked != tc.blocked {
				t.Fatalf("Blocked = %v, want %v: %v", a.Blocked, tc.blocked, BlockError(a))
			}
			if !tc.blocked {
				if err := BlockError(a); err != nil {
					t.Errorf("BlockError = %v, want nil", err)
				}
				return
			}
			err := BlockError(a)
			if err == nil {
				t.Fatalf("BlockError = nil, want error")
			}
			if !strings.Contains(err.Error(), "below min_cases") {
				t.Errorf("BlockError missing min_cases reason: %v", err)
			}
			if out := RenderComment(a); !strings.Contains(out, "min_cases") {
				t.Errorf("comment missing min_cases FAIL cell:\n%s", out)
			}
		})
	}
}

func TestEvaluateMinCasesScorerOverrideWins(t *testing.T) {
	th := thresholds()
	th.MinCases = 5
	ct := th.Scorers["no-errors"]
	ct.MinCases = 2
	th.Scorers["no-errors"] = ct

	a := Evaluate("reviewer", th, summaryWithCases(2))
	if !a.Blocked {
		t.Fatalf("Blocked = false, want true (judge scorer still under agent-level 5)")
	}
	for _, r := range a.Rows {
		switch r.Scorer {
		case "no-errors":
			if r.MinCases != 2 || !r.Pass {
				t.Errorf("no-errors: MinCases = %d, Pass = %v; want override 2 and pass", r.MinCases, r.Pass)
			}
		case "judge-diagnostic-correctness":
			if r.MinCases != 5 || r.Pass {
				t.Errorf("judge-diagnostic-correctness: MinCases = %d, Pass = %v; want agent-level 5 and fail", r.MinCases, r.Pass)
			}
		}
	}
	if out := RenderComment(a); !strings.Contains(out, "FAIL: 2 case(s) scored, min_cases 5") {
		t.Errorf("comment missing min_cases FAIL cell:\n%s", out)
	}
}

func TestParseSummary(t *testing.T) {
	in := `{"experiment":"reviewer-eval","timestamp":"2026-06-01T00:00:00Z","cases":[],"means":{"no-errors":1.0}}`
	s, err := ParseSummary([]byte(in))
	if err != nil {
		t.Fatalf("ParseSummary: %v", err)
	}
	if s.Experiment != "reviewer-eval" || s.Means["no-errors"] != 1.0 {
		t.Errorf("unexpected summary: %+v", s)
	}
	if _, err := ParseSummary([]byte(`{"means":{}}`)); err == nil {
		t.Errorf("ParseSummary: got = nil error, want error on empty means")
	}
}

func TestParseSummaryVersion(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    int
		wantErr string
	}{{
		name: "a summary written before the version existed reads as version 1",
		want: 1,
	}, {
		name:    "an explicit zero reads as version 1",
		version: `"schema_version":0,`,
		want:    1,
	}, {
		name:    "version 1",
		version: `"schema_version":1,`,
		want:    1,
	}, {
		name:    "a newer version is rejected",
		version: `"schema_version":2,`,
		wantErr: "schema version 2 is not supported",
	}, {
		name:    "a negative version is rejected",
		version: `"schema_version":-1,`,
		wantErr: "schema version -1 is not supported",
	}, {
		name:    "a version that is not a number is rejected",
		version: `"schema_version":"1",`,
		wantErr: "decode eval summary",
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := `{` + tc.version + `"experiment":"reviewer-eval","cases":[],"means":{"no-errors":1.0}}`
			s, err := ParseSummary([]byte(in))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseSummary: got err = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSummary: %v", err)
			}
			if s.SchemaVersion != tc.want {
				t.Errorf("SchemaVersion: got = %d, want = %d", s.SchemaVersion, tc.want)
			}
		})
	}
}

// ParseSummary must read the file backend's nested comments map, keyed case name
// then scorer name.
func TestParseSummaryComments(t *testing.T) {
	in := `{"experiment":"reviewer-eval","timestamp":"2026-06-01T00:00:00Z","cases":[],` +
		`"means":{"no-errors":1.0},` +
		`"comments":{"case-a":{"no-errors":"tool call search_packages errored once, then recovered"},` +
		`"case-b":{"judge-diagnostic-correctness":"missed one diagnostic"}}}`
	s, err := ParseSummary([]byte(in))
	if err != nil {
		t.Fatalf("ParseSummary: %v", err)
	}
	if got, want := s.Comments["case-a"]["no-errors"], "tool call search_packages errored once, then recovered"; got != want {
		t.Errorf("comments[case-a][no-errors] = %q, want %q", got, want)
	}
	if got, want := s.Comments["case-b"]["judge-diagnostic-correctness"], "missed one diagnostic"; got != want {
		t.Errorf("comments[case-b][judge-diagnostic-correctness] = %q, want %q", got, want)
	}

	// A summary written before comments existed leaves the map nil.
	s, err = ParseSummary([]byte(`{"experiment":"reviewer-eval","cases":[],"means":{"no-errors":1.0}}`))
	if err != nil {
		t.Fatalf("ParseSummary (no comments): %v", err)
	}
	if s.Comments != nil {
		t.Errorf("Comments = %v, want nil for a summary without the key", s.Comments)
	}
}

// A contracted scorer that passed still carries its comment into the PR comment.
// A no-errors scorer that scores 1.000 on recovered tool-call errors must name
// those tool calls for the reader.
func TestRenderCommentPassingScorerComment(t *testing.T) {
	const comment = "recovered errors: search_packages (1), read_file (2)"
	a := Evaluate("reviewer", thresholds(), Summary{
		Experiment: "reviewer-eval",
		Means:      map[string]float64{"no-errors": 1.0, "judge-diagnostic-correctness": 0.85},
		Comments:   map[string]map[string]string{"recovers-tool-error": {"no-errors": comment}},
	})
	if a.Blocked {
		t.Fatalf("Blocked = true, want false: %v", BlockError(a))
	}
	out := RenderComment(a)
	for _, want := range []string{
		"<details><summary>Scorer comments</summary>",
		"**`no-errors`**",
		"`recovers-tool-error`",
		comment,
		"</details>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("comment missing %q:\n%s", want, out)
		}
	}
}

// wantNoCommentsRender is the exact comment that a summary without a comments key
// renders. It pins that an older summary gains no comments block.
const wantNoCommentsRender = "<!-- agent-evals-gate -->\n" +
	"## ✅ Eval gate — `reviewer`\n\n" +
	"✅ All contracted scorers met their `min_pass` floor.\n\n" +
	"Experiment `reviewer-eval` (file backend, single run).\n\n" +
	"| Scorer | mean | min_pass | gate |\n" +
	"|---|---|---|---|\n" +
	"| `judge-diagnostic-correctness` | 0.850 | 0.800 | pass |\n" +
	"| `no-errors` | 1.000 | 1.000 | pass |\n" +
	"\n_Absolute single-run threshold._\n"

// An older summary carries no comments key. It must render without a comments
// block, and it must gate the same way.
func TestRenderCommentWithoutComments(t *testing.T) {
	a := Evaluate("reviewer", thresholds(), Summary{
		Experiment: "reviewer-eval",
		Means:      map[string]float64{"no-errors": 1.0, "judge-diagnostic-correctness": 0.85},
	})
	if a.Blocked {
		t.Fatalf("Blocked = true, want false: %v", BlockError(a))
	}
	for _, r := range a.Rows {
		if !r.Pass {
			t.Errorf("row %s: Pass = false, want true", r.Scorer)
		}
		if len(r.Comments) != 0 {
			t.Errorf("row %s: Comments = %v, want empty", r.Scorer, r.Comments)
		}
	}
	got := RenderComment(a)
	if got != wantNoCommentsRender {
		t.Errorf("RenderComment = %q, want %q", got, wantNoCommentsRender)
	}
	if strings.Contains(got, "<details>") {
		t.Errorf("comment rendered a details block for a summary without comments:\n%s", got)
	}
}

// summaryWithSpread builds a passing summary whose judge scores vary case to case
// around its 0.80 floor, and whose no-errors scores are all 1.0.
func summaryWithSpread() Summary {
	judge := []float64{1, 0.6, 1, 0.6, 1, 0.8}
	s := Summary{Experiment: "reviewer-eval", Means: map[string]float64{"no-errors": 1.0}}
	var sum float64
	for i, v := range judge {
		sum += v
		s.Cases = append(s.Cases, SummaryCase{
			Name:   fmt.Sprintf("case-%d", i),
			Scores: map[string]float64{"no-errors": 1.0, "judge-diagnostic-correctness": v},
		})
	}
	s.Means["judge-diagnostic-correctness"] = sum / float64(len(judge))
	return s
}

// wantSpreadRender is the exact comment for summaryWithSpread. It pins the
// uncertainty rendering: the judge floor lies inside its interval and is marked
// within noise, while the zero-spread no-errors row is not.
const wantSpreadRender = "<!-- agent-evals-gate -->\n" +
	"## ✅ Eval gate — `reviewer`\n\n" +
	"✅ All contracted scorers met their `min_pass` floor.\n\n" +
	"Experiment `reviewer-eval` (file backend, single run).\n\n" +
	"| Scorer | mean | min_pass | gate |\n" +
	"|---|---|---|---|\n" +
	"| `judge-diagnostic-correctness` | 0.833 ± 0.080 (95% CI 0.700–0.967, n=6) | 0.800 | pass (within noise) |\n" +
	"| `no-errors` | 1.000 ± 0.000 (95% CI 1.000–1.000, n=6) | 1.000 | pass |\n" +
	"\n_Absolute single-run threshold._\n"

// A summary with per-case scores renders n, standard error and the bootstrap
// interval beside each mean, and gates exactly as the means alone would.
func TestRenderCommentUncertainty(t *testing.T) {
	a := Evaluate("reviewer", thresholds(), summaryWithSpread())
	if a.Blocked {
		t.Fatalf("Blocked = true, want false: %v", BlockError(a))
	}
	for _, r := range a.Rows {
		if r.Stats.N != 6 {
			t.Errorf("row %s: Stats.N = %d, want 6", r.Scorer, r.Stats.N)
		}
	}
	if got := RenderComment(a); got != wantSpreadRender {
		t.Errorf("RenderComment = %q, want %q", got, wantSpreadRender)
	}
}

// The within-noise marker is only for rows whose result hinges on the mean. A
// case-count failure is deterministic, and a zero floor can never be crossed,
// so neither is marked even when the interval contains the floor.
func TestRowWithinNoise(t *testing.T) {
	spread := stats.Compute([]float64{0, 1, 1})
	for _, tc := range []struct {
		name string
		row  Row
		want bool
	}{{
		name: "floor inside interval",
		row:  Row{Contracted: true, MinPass: 0.75, Cases: 3, Stats: spread},
		want: true,
	}, {
		name: "uncontracted",
		row:  Row{MinPass: 0.75, Cases: 3, Stats: spread},
		want: false,
	}, {
		name: "zero floor",
		row:  Row{Contracted: true, MinPass: 0, Cases: 3, Stats: spread},
		want: false,
	}, {
		name: "failing min_cases",
		row:  Row{Contracted: true, MinPass: 0.75, Cases: 3, MinCases: 5, Stats: spread},
		want: false,
	}, {
		name: "min_cases met",
		row:  Row{Contracted: true, MinPass: 0.75, Cases: 3, MinCases: 3, Stats: spread},
		want: true,
	}, {
		name: "floor outside interval",
		row:  Row{Contracted: true, MinPass: 0.75, Cases: 3, Stats: stats.Compute([]float64{1, 1, 1})},
		want: false,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.row.withinNoise(); got != tc.want {
				t.Errorf("withinNoise() = %v, want %v (stats %v)", got, tc.want, tc.row.Stats)
			}
		})
	}
}

// Evaluate collects comments for contracted scorers only. A comment on an
// uncontracted scorer must not render.
func TestRenderCommentSkipsUncontractedScorer(t *testing.T) {
	const comment = "3 of 7 tool calls used a stale schema"
	a := Evaluate("reviewer", thresholds(), Summary{
		Experiment: "reviewer-eval",
		Means: map[string]float64{
			"no-errors":                    1.0,
			"judge-diagnostic-correctness": 0.85,
			"valid-tool-calls":             0.5,
		},
		Comments: map[string]map[string]string{"case-a": {"valid-tool-calls": comment}},
	})
	out := RenderComment(a)
	if strings.Contains(out, comment) {
		t.Errorf("comment rendered an uncontracted scorer's comment:\n%s", out)
	}
	if strings.Contains(out, "<details>") {
		t.Errorf("comment rendered a details block with no contracted comment:\n%s", out)
	}
}

// A judge can write a long comment. RenderComment caps it at commentCap runes,
// not bytes, and marks the cut with an ellipsis.
func TestRenderCommentTruncatesLongComment(t *testing.T) {
	// The comment uses multi-byte runes, because a byte cap cuts at the wrong place.
	long := strings.Repeat("é", commentCap+100)
	a := Evaluate("reviewer", thresholds(), Summary{
		Experiment: "reviewer-eval",
		Means:      map[string]float64{"no-errors": 1.0, "judge-diagnostic-correctness": 0.85},
		Comments:   map[string]map[string]string{"case-a": {"judge-diagnostic-correctness": long}},
	})
	out := RenderComment(a)
	if want := strings.Repeat("é", commentCap) + "…"; !strings.Contains(out, want) {
		t.Errorf("comment not truncated to %d runes with an ellipsis:\n%s", commentCap, out)
	}
	if strings.Contains(out, strings.Repeat("é", commentCap+1)) {
		t.Errorf("comment kept more than %d runes:\n%s", commentCap, out)
	}
}

// A corpus of hundreds of scored cases renders one fenced block per contracted
// scorer and case. The comments block stops at commentsCap so one section stays
// bounded, and it names how many comments it left out.
func TestRenderCommentBoundsCommentsBlock(t *testing.T) {
	// githubCommentLimit is the maximum size of a GitHub issue comment body. One
	// assessment is one section of the posted comment, so this test bounds the
	// section, and the caller that joins sections bounds the joined body.
	const githubCommentLimit = 65536

	comments := make(map[string]map[string]string, 400)
	for i := range 400 {
		comments[fmt.Sprintf("case-%03d", i)] = map[string]string{
			"no-errors":                    strings.Repeat("é", commentCap+50),
			"judge-diagnostic-correctness": strings.Repeat("x", commentCap+50),
		}
	}
	a := Evaluate("reviewer", thresholds(), Summary{
		Experiment: "reviewer-eval",
		Means:      map[string]float64{"no-errors": 1.0, "judge-diagnostic-correctness": 0.85},
		Comments:   comments,
	})
	out := RenderComment(a)

	if got := len(out); got >= githubCommentLimit {
		t.Errorf("rendered section is %d bytes, want inside GitHub's %d body limit", got, githubCommentLimit)
	}
	if got := utf8.RuneCountInString(out); got >= githubCommentLimit {
		t.Errorf("rendered section is %d runes, want inside GitHub's %d body limit", got, githubCommentLimit)
	}
	// The corpus holds 800 comments, two fences per rendered comment, and no
	// comment or case name here carries a backtick that widens a fence.
	rendered := strings.Count(out, "```") / 2
	if rendered == 0 || rendered == 800 {
		t.Fatalf("rendered %d of 800 comments, want a partial block", rendered)
	}
	if want := fmt.Sprintf("_%d more comment(s) omitted", 800-rendered); !strings.Contains(out, want) {
		t.Errorf("comment missing omitted count %q:\n%s", want, out[:min(len(out), 2000)])
	}
	if !strings.Contains(out, "The run's summary carries every comment") {
		t.Errorf("omitted line does not point the reader at the run's summary")
	}
	if !strings.Contains(out, "</details>") {
		t.Errorf("comment did not close the details block")
	}
}

// A case name comes from the eval corpus, so it is not trusted input. It must stay
// inside a code span whatever backticks it carries, and it must not put a live
// link into the bot-authored comment.
func TestRenderCommentQuotesHostileCaseName(t *testing.T) {
	for name, tc := range map[string]struct {
		caseName string
		wantSpan string
	}{
		"single backtick": {caseName: "case`a", wantSpan: "``case`a``"},
		"double backtick": {caseName: "case``a", wantSpan: "```case``a```"},
		"link injection":  {caseName: "0` [x](https:e.co)", wantSpan: "``0` [x](https:e.co)``"},
	} {
		t.Run(name, func(t *testing.T) {
			a := Evaluate("reviewer", thresholds(), Summary{
				Experiment: "reviewer-eval",
				Means:      map[string]float64{"no-errors": 1.0, "judge-diagnostic-correctness": 0.85},
				Comments:   map[string]map[string]string{tc.caseName: {"no-errors": "one recovered error"}},
			})
			out := RenderComment(a)
			if !strings.Contains(out, tc.wantSpan) {
				t.Errorf("case name not in a code span, want %q:\n%s", tc.wantSpan, out)
			}
			// The span holds every "[x](" the comment carries, so no link renders
			// outside it.
			if got, want := strings.Count(out, "[x]("), strings.Count(tc.wantSpan, "[x]("); got != want {
				t.Errorf("link markup outside the code span: count = %d, want %d:\n%s", got, want, out)
			}
		})
	}
}

// Comment text can contain a triple backtick. The fence widens past the longest
// backtick run, so the text cannot close the code block early.
func TestRenderCommentWidensFencePastBackticks(t *testing.T) {
	const comment = "the skill said:\n```\nrun the installer\n```\nwhich is wrong"
	a := Evaluate("reviewer", thresholds(), Summary{
		Experiment: "reviewer-eval",
		Means:      map[string]float64{"no-errors": 1.0, "judge-diagnostic-correctness": 0.85},
		Comments:   map[string]map[string]string{"case-a": {"judge-diagnostic-correctness": comment}},
	})
	out := RenderComment(a)
	if want := "````\n" + comment + "\n````\n"; !strings.Contains(out, want) {
		t.Errorf("comment fence did not widen past the text's backticks:\n%s", out)
	}
}

// A contract without a version key, written before contracts were versioned,
// must still parse, and reads as the current version.
func TestParseContractVersion(t *testing.T) {
	const body = "agents:\n  a:\n    experiment: x\n    scorers:\n      s:\n        min_pass: 1.0\n"
	for name, tc := range map[string]struct {
		in      string
		want    int
		wantErr string
	}{
		"omitted":       {in: body, want: ContractVersion},
		"explicit zero": {in: "version: 0\n" + body, want: ContractVersion},
		"current":       {in: "version: 1\n" + body, want: 1},
		"later":         {in: "version: 2\n" + body, wantErr: "threshold contract version 2 is not supported, want 1"},
		"negative":      {in: "version: -1\n" + body, wantErr: "threshold contract version -1 is not supported, want 1"},
		"not a number":  {in: "version: v1\n" + body, wantErr: "decode threshold contract"},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := ParseContract([]byte(tc.in))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseContract: got = %v, want an error containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseContract: got = %v, want = nil", err)
			}
			if c.Version != tc.want {
				t.Errorf("Version: got = %d, want = %d", c.Version, tc.want)
			}
		})
	}
}

func TestRenderCommentMarker(t *testing.T) {
	a := Evaluate("reviewer", thresholds(), Summary{
		Experiment: "reviewer-eval",
		Means:      map[string]float64{"no-errors": 1.0, "judge-diagnostic-correctness": 0.85},
	})
	marker := fmt.Sprintf("<!-- gate-%d -->", rand.Int64())
	for _, tc := range []struct {
		name      string
		opts      []CommentOption
		wantFirst string
	}{{
		name:      "default",
		wantFirst: CommentMarker,
	}, {
		name:      "custom",
		opts:      []CommentOption{WithMarker(marker)},
		wantFirst: marker,
	}, {
		name:      "empty writes no marker line",
		opts:      []CommentOption{WithMarker("")},
		wantFirst: "## ✅ Eval gate — `reviewer`",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			out := RenderComment(a, tc.opts...)
			if first, _, _ := strings.Cut(out, "\n"); first != tc.wantFirst {
				t.Errorf("first line: got = %q, want = %q", first, tc.wantFirst)
			}
			// The marker changes only the first line.
			_, rest, _ := strings.Cut(wantNoCommentsRender, "\n")
			if !strings.HasSuffix(out, rest) {
				t.Errorf("body after the marker: got = %q, want = %q", out, rest)
			}
		})
	}
}

// Scorer names come from the summary and the contract, which the candidate
// revision writes. A hostile name renders as one code span in its own cell: it
// adds no row, heading or link to the comment, and the block error quotes it.
func TestRenderCommentQuotesHostileScorerNames(t *testing.T) {
	const (
		scored  = "evil`\n| forged | 1.000 | 0.000 | pass |\n[x](http://phish.example)"
		missing = "gone\n## Forged heading\n[y](http://phish.example)"
	)
	a := Evaluate("reviewer", AgentThresholds{Scorers: map[string]ScorerThreshold{
		scored:  {MinPass: 0.8},
		missing: {MinPass: 0.5},
	}}, Summary{
		Experiment: "reviewer-eval",
		Means:      map[string]float64{scored: 0.5},
		Comments:   map[string]map[string]string{"case-1": {scored: "judge text"}},
	})
	if !a.Blocked {
		t.Fatalf("Blocked = false, want true")
	}
	got := RenderComment(a)

	for _, want := range []string{
		"| ``evil` \\| forged \\| 1.000 \\| 0.000 \\| pass \\| [x](http://phish.example)`` | 0.500 | 0.800 | FAIL |\n",
		"| `gone ## Forged heading [y](http://phish.example)` | — | 0.500 | FAIL — no score in run |\n",
		"**``evil` | forged | 1.000 | 0.000 | pass | [x](http://phish.example)``**\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("comment missing %q:\n%s", want, got)
		}
	}

	var rows int
	for line := range strings.Lines(got) {
		switch {
		case strings.HasPrefix(line, "|"):
			rows++
		case strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "## ❌ Eval gate"):
			t.Errorf("comment has a heading the scorer names added: %q", line)
		case strings.HasPrefix(line, "[") || strings.HasPrefix(line, "| forged"):
			t.Errorf("comment has a line the scorer names added: %q", line)
		}
	}
	// The header, the separator, the scored row and the missing row.
	if rows != 4 {
		t.Errorf("table lines: got = %d, want = 4:\n%s", rows, got)
	}

	err := BlockError(a)
	if err == nil {
		t.Fatal("BlockError = nil, want an error")
	}
	for _, name := range []string{scored, missing} {
		if !strings.Contains(err.Error(), fmt.Sprintf("%q", name)) {
			t.Errorf("BlockError does not quote %q: %v", name, err)
		}
	}
}
