/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package stats_test

import (
	"math"
	"slices"
	"testing"

	"chainguard.dev/driftlessaf/agents/evals/experiment/stats"
)

func TestCompute(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		scores     []float64
		wantN      int
		wantMean   float64
		wantStdErr float64
		// wantCI pins the interval when the bootstrap has a closed-form answer;
		// nil checks only that it brackets the mean inside the score range.
		wantCI []float64
	}{
		{name: "empty", scores: nil, wantCI: []float64{0, 0}},
		{name: "single sample has no spread", scores: []float64{0.7}, wantN: 1, wantMean: 0.7, wantCI: []float64{0.7, 0.7}},
		{name: "identical scores give a zero-width interval", scores: []float64{0.5, 0.5, 0.5, 0.5}, wantN: 4, wantMean: 0.5, wantCI: []float64{0.5, 0.5}},
		// sd = sqrt(0.5), se = sd/sqrt(2) = 0.5; the resample means are 0, 0.5
		// and 1, so the 2.5th and 97.5th percentiles are the extremes.
		{name: "two opposite scores", scores: []float64{0, 1}, wantN: 2, wantMean: 0.5, wantStdErr: 0.5, wantCI: []float64{0, 1}},
		// sd = sqrt(5/3) over 1..4, se = sd/2.
		{name: "spread", scores: []float64{1, 2, 3, 4}, wantN: 4, wantMean: 2.5, wantStdErr: math.Sqrt(5.0/3) / 2},
		{name: "pass fail mix", scores: []float64{1, 1, 1, 0, 1, 1, 0, 1, 1, 1, 1, 0}, wantN: 12, wantMean: 0.75, wantStdErr: math.Sqrt(0.75*0.25*12/11) / math.Sqrt(12)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := stats.Compute(tt.scores)
			if got.N != tt.wantN {
				t.Errorf("N = %d, want %d", got.N, tt.wantN)
			}
			if math.Abs(got.Mean-tt.wantMean) > 1e-9 {
				t.Errorf("Mean = %v, want %v", got.Mean, tt.wantMean)
			}
			if math.Abs(got.StdErr-tt.wantStdErr) > 1e-9 {
				t.Errorf("StdErr = %v, want %v", got.StdErr, tt.wantStdErr)
			}
			if tt.wantCI != nil {
				if got.CILow != tt.wantCI[0] || got.CIHigh != tt.wantCI[1] {
					t.Errorf("CI = [%v, %v], want %v", got.CILow, got.CIHigh, tt.wantCI)
				}
				return
			}
			if !(slices.Min(tt.scores) <= got.CILow && got.CILow < got.Mean && got.Mean < got.CIHigh && got.CIHigh <= slices.Max(tt.scores)) {
				t.Errorf("CI = [%v, %v], want it to bracket mean %v inside the score range", got.CILow, got.CIHigh, got.Mean)
			}
		})
	}
}

// The bootstrap draws from a fixed seed, so the same scores always produce the
// same interval: a rerun of the gate over an unchanged summary must not move it.
func TestComputeDeterministic(t *testing.T) {
	t.Parallel()
	scores := []float64{0.9, 0.2, 0.75, 1, 0.4, 0.6, 0.85, 0.1}
	want := stats.Compute(scores)
	for range 5 {
		if got := stats.Compute(scores); got != want {
			t.Fatalf("Compute = %+v, want %+v on rerun", got, want)
		}
	}
}

// The mean must match a running sum over the same scores exactly, so the stats
// agree with SummaryByScorer.
func TestComputeMeanMatchesRunningSum(t *testing.T) {
	t.Parallel()
	scores := []float64{0.1, 0.2, 0.3, 0.7, 0.9, 0.35}
	var sum float64
	for _, v := range scores {
		sum += v
	}
	if got, want := stats.Compute(scores).Mean, sum/float64(len(scores)); got != want {
		t.Errorf("Mean = %v, want exactly %v", got, want)
	}
}

func TestScorerStatsWithinNoise(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		stats stats.ScorerStats
		floor float64
		want  bool
	}{
		{name: "floor inside interval", stats: stats.ScorerStats{N: 5, Mean: 0.8, CILow: 0.6, CIHigh: 0.95}, floor: 0.7, want: true},
		{name: "floor on the lower bound", stats: stats.ScorerStats{N: 5, Mean: 0.8, CILow: 0.7, CIHigh: 0.95}, floor: 0.7, want: true},
		{name: "floor below interval", stats: stats.ScorerStats{N: 5, Mean: 0.8, CILow: 0.75, CIHigh: 0.95}, floor: 0.7},
		{name: "floor above interval", stats: stats.ScorerStats{N: 5, Mean: 0.5, CILow: 0.4, CIHigh: 0.6}, floor: 0.7},
		{name: "single sample is never noise", stats: stats.ScorerStats{N: 1, Mean: 0.7, CILow: 0.7, CIHigh: 0.7}, floor: 0.7},
		{name: "no samples", floor: 0},
		{name: "zero-width interval at the floor is not noise", stats: stats.ScorerStats{N: 6, Mean: 1, CILow: 1, CIHigh: 1}, floor: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.stats.WithinNoise(tt.floor); got != tt.want {
				t.Errorf("WithinNoise(%v) = %v, want %v", tt.floor, got, tt.want)
			}
		})
	}
}

func TestScorerStatsString(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		stats stats.ScorerStats
		want  string
	}{
		{name: "interval", stats: stats.ScorerStats{N: 12, Mean: 0.82, StdErr: 0.05, CILow: 0.74, CIHigh: 0.89}, want: "0.820 ± 0.050 (95% CI 0.740–0.890, n=12)"},
		{name: "insufficient samples", stats: stats.ScorerStats{N: 1, Mean: 0.82, CILow: 0.82, CIHigh: 0.82}, want: "0.820 (n=1)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.stats.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}
