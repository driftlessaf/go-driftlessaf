/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package quality

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/evals/evalcli"
	"chainguard.dev/driftlessaf/agents/judge"
)

// TestJudgeCasesShortCoverage guards the --short invariant documented on
// judgeCases: the first [evalcli.ShortCaseLimit] cases must be exactly the
// shortNames cases, one per judgment mode. shortNames is matched against
// case names by string, so if one of those cases is renamed or removed
// without updating shortNames, this test fails instead of a --short smoke
// run silently losing a judgment mode.
func TestJudgeCasesShortCoverage(t *testing.T) {
	if got, want := len(shortNames), evalcli.ShortCaseLimit; got != want {
		t.Fatalf("len(shortNames): got = %d, want = %d", got, want)
	}

	cases := judgeCases()
	if len(cases) < evalcli.ShortCaseLimit {
		t.Fatalf("len(judgeCases()): got = %d, want >= %d", len(cases), evalcli.ShortCaseLimit)
	}

	modes := make(map[judge.JudgmentMode]string, evalcli.ShortCaseLimit)
	for i, want := range shortNames {
		got := cases[i]
		if got.name != want {
			t.Errorf("cases[%d].name: got = %q, want = %q (update shortNames alongside case renames/removals)", i, got.name, want)
		}
		if prev, ok := modes[got.req.Mode]; ok {
			t.Errorf("short cases %q and %q share mode %q; --short needs one case per judgment mode", prev, got.name, got.req.Mode)
		}
		modes[got.req.Mode] = got.name
	}
}

// TestJudgeCaseNamesUnique ensures case names are unique across all suites:
// the runner keys its per-case lookup by name, so a duplicate name would
// silently shadow another case.
func TestJudgeCaseNamesUnique(t *testing.T) {
	cases := judgeCases()
	seen := make(map[string]struct{}, len(cases))
	for _, c := range cases {
		if _, ok := seen[c.name]; ok {
			t.Errorf("duplicate case name %q", c.name)
		}
		seen[c.name] = struct{}{}
	}
}

// nopJudge is a no-op judge.Interface standing in for the meta-judge when a
// test only needs evalMap's key set, not live judgments.
type nopJudge struct{}

func (nopJudge) Judge(context.Context, *judge.Request) (*judge.Judgement, error) {
	return &judge.Judgement{}, nil
}

// TestMetricNamesMatchEvalMap keeps the registered metric names in lockstep
// with the keys of judgeCase.evalMap for every case, in both shapes: the
// lean default (nil meta-judge → metricNames) and with a meta-judge (non-nil →
// metricNames + metaMetricNames). PerCaseJudgeScorers scores a metric
// missing from the map as 0 with a "no per-case scorer" comment
// (indistinguishable from a real quality failure), and a map key absent from
// the registered list would never be scored at all.
func TestMetricNamesMatchEvalMap(t *testing.T) {
	shapes := []struct {
		name      string
		metaJudge judge.Interface
		want      []string
	}{
		// NewGoldenEval only closes over the meta-judge, so building the map
		// in the test is safe: no callback is invoked here.
		{"lean", nil, metricNames},
		{"meta-judge", nopJudge{}, slices.Concat(metricNames, metaMetricNames)},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			want := slices.Sorted(slices.Values(shape.want))
			for _, c := range judgeCases() {
				got := slices.Sorted(maps.Keys(c.evalMap(shape.metaJudge)))
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("case %q: evalMap keys vs registered names (-want, +got):\n%s", c.name, diff)
				}
			}
		})
	}
}

// TestCaseFixtureConsistency asserts every case's score band is well-formed:
// bounds ordered and within the mode's score envelope — [0,1] for golden and
// standalone modes; benchmark mode is comparative and spans [-1,1].
func TestCaseFixtureConsistency(t *testing.T) {
	for _, c := range judgeCases() {
		if c.minScore > c.maxScore {
			t.Errorf("case %q: minScore %v > maxScore %v", c.name, c.minScore, c.maxScore)
		}
		lo := 0.0
		if c.req.Mode == judge.BenchmarkMode {
			lo = -1.0
		}
		if c.minScore < lo || c.maxScore > 1 {
			t.Errorf("case %q: band [%v,%v] outside mode %q envelope [%v,1]", c.name, c.minScore, c.maxScore, c.req.Mode, lo)
		}
	}
}
