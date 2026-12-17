/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package stats

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
)

// bootstrapResamples is the number of bootstrap resamples [Compute] draws
// for the confidence interval.
const bootstrapResamples = 2000

// bootstrapSeed seeds the bootstrap PRNG. It is fixed so the same scores always
// produce the same interval: a CI comment must not change between reruns of an
// unchanged summary.
const bootstrapSeed = 0x6576616c // "eval"

// ScorerStats is the per-scorer summary of one run: how many cases scored, the
// mean, and how uncertain that mean is.
//
// CILow and CIHigh bound a 95% percentile bootstrap confidence interval of the
// mean, drawn with 2000 resamples from a fixed seed so the interval is
// reproducible. StdErr is the sample standard deviation (N-1
// denominator) divided by sqrt(N).
//
// With N == 1 there are insufficient samples to estimate spread: StdErr is 0
// and CILow == CIHigh == Mean. N == 0 is the zero value.
type ScorerStats struct {
	N      int
	Mean   float64
	StdErr float64
	CILow  float64
	CIHigh float64
}

// Compute summarises one scorer's per-case scores. The mean is summed in
// slice order, so it matches a running sum over the same scores exactly.
func Compute(scores []float64) ScorerStats {
	n := len(scores)
	if n == 0 {
		return ScorerStats{}
	}
	mean := sum(scores) / float64(n)
	s := ScorerStats{N: n, Mean: mean, CILow: mean, CIHigh: mean}
	if n == 1 {
		return s
	}

	var ss float64
	for _, v := range scores {
		ss += (v - mean) * (v - mean)
	}
	s.StdErr = math.Sqrt(ss/float64(n-1)) / math.Sqrt(float64(n))

	rng := rand.New(rand.NewPCG(bootstrapSeed, bootstrapSeed)) //nolint:gosec // G404: seeded so the bootstrap interval is reproducible, not security-sensitive
	means := make([]float64, bootstrapResamples)
	resample := make([]float64, n)
	for i := range means {
		for j := range resample {
			resample[j] = scores[rng.IntN(n)]
		}
		means[i] = sum(resample) / float64(n)
	}
	slices.Sort(means)
	s.CILow = means[int(math.Floor(0.025*float64(bootstrapResamples-1)))]
	s.CIHigh = means[int(math.Ceil(0.975*float64(bootstrapResamples-1)))]
	return s
}

// WithinNoise reports whether floor lies inside the confidence interval, i.e.
// the run cannot tell the mean apart from the floor. It is false for a
// zero-width interval (fewer than two samples, or every case scored the same),
// where the run shows no noise to speak of.
func (s ScorerStats) WithinNoise(floor float64) bool {
	return s.CILow < s.CIHigh && s.CILow <= floor && floor <= s.CIHigh
}

// String renders the stats as "0.820 ± 0.050 (95% CI 0.740–0.890, n=12)", or
// "0.820 (n=1)" when there are too few samples for an interval.
func (s ScorerStats) String() string {
	if s.N < 2 {
		return fmt.Sprintf("%.3f (n=%d)", s.Mean, s.N)
	}
	return fmt.Sprintf("%.3f ± %.3f (95%% CI %.3f–%.3f, n=%d)", s.Mean, s.StdErr, s.CILow, s.CIHigh, s.N)
}

func sum(xs []float64) float64 {
	var t float64
	for _, x := range xs {
		t += x
	}
	return t
}
