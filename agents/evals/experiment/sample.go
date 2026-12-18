/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
)

// agreementTolerance is how far a sample may sit from the median and still
// count as agreeing with it. It is under half the width of one band of the
// shared judge rubric (0.25), so two agreeing samples describe the same
// verdict.
const agreementTolerance = 0.1

// Median wraps inner so that each Score call samples inner samples times and
// reports the median sample. It removes single-call variance from a
// non-deterministic scorer. A judge scorer from [FromCallback] re-runs its
// callback on every Score call, so each sample is an independent judge call.
//
// A samples value of 1 or less returns inner unchanged. Sampling is
// sequential. One judge call per sample multiplies the judge latency and the
// judge cost of the run by samples.
//
// Name returns the name of inner, so the summary key and the gate contract key
// stay the same as the keys of the undecorated scorer.
func Median[I, O any](samples int, inner Scorer[I, O]) Scorer[I, O] {
	if samples <= 1 {
		return inner
	}
	return &medianScorer[I, O]{samples: samples, inner: inner}
}

// MedianWithAgreement wraps inner like [Median] and also returns a scorer that
// reports how closely the samples agreed. The agreement score of a case is the
// share of its usable samples within 0.1 of the median, so 1.0 means every
// sample reached the same verdict and a low value means the median hides a
// split judge. Its name is the inner name with an "-agreement" suffix.
//
// The agreement scorer makes no judge call: it reads the samples that the
// median scorer recorded for the same case. List it after median in
// [Opts.Scorers], because the runner applies a case's scorers in order. Called
// first, it returns an error. Input is the record key, which is why I must be
// comparable; eval datasets use pointer inputs.
//
// agreement is nil when samples is 1 or less, because one sample has nothing to
// agree with.
func MedianWithAgreement[I comparable, O any](samples int, inner Scorer[I, O]) (median, agreement Scorer[I, O]) {
	if samples <= 1 {
		return inner, nil
	}
	a := &agreementScorer[I, O]{name: inner.Name() + "-agreement", recorded: map[I][]float64{}}
	return &medianScorer[I, O]{samples: samples, inner: inner, record: a.record}, a
}

// medianScorer samples an inner scorer and reports the median sample.
type medianScorer[I, O any] struct {
	samples int
	inner   Scorer[I, O]
	// record receives each case's usable sample values in ascending order, so a
	// paired agreement scorer can read them. It is nil for [Median].
	record func(r TaskResult[I, O], values []float64)
}

func (s *medianScorer[I, O]) Name() string { return s.inner.Name() }

// Score returns the median of the samples that succeed and keeps the Comment
// of that sample. The Comment also records the median, the sample count, and
// every usable sample value. Score drops a sample that returns an error or a
// value outside finite [0, 1], and returns an error when no usable sample remains.
func (s *medianScorer[I, O]) Score(ctx context.Context, r TaskResult[I, O]) (Score, error) {
	got := make([]Score, 0, s.samples)
	var firstErr error
	for range s.samples {
		score, err := s.inner.Score(ctx, r)
		if err == nil {
			err = score.validate()
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		got = append(got, score)
	}
	slices.SortFunc(got, func(a, b Score) int { return cmp.Compare(a.Value, b.Value) })
	values := make([]float64, len(got))
	for i, score := range got {
		values[i] = score.Value
	}
	if s.record != nil {
		s.record(r, values)
	}
	if len(got) == 0 {
		return Score{Name: s.Name()}, firstErr
	}

	median := got[len(got)/2]
	comment := fmt.Sprintf("median %v of %d samples %v", median.Value, len(got), values)
	if median.Comment != "" {
		comment += ": " + median.Comment
	}
	return Score{Name: s.Name(), Value: median.Value, Comment: comment}, nil
}

// agreementScorer reports how closely the samples a paired medianScorer drew
// for a case agreed with their median. It is safe for concurrent use across
// cases.
type agreementScorer[I comparable, O any] struct {
	name string

	mu sync.Mutex
	// recorded holds each case's ascending sample values from the median scorer
	// until this scorer reads them.
	recorded map[I][]float64
}

func (a *agreementScorer[I, O]) record(r TaskResult[I, O], values []float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recorded[r.Input] = values
}

func (a *agreementScorer[I, O]) Name() string { return a.name }

// Score returns the share of the case's usable samples within
// agreementTolerance of their median. It reads and drops the samples the median
// scorer recorded for r.Input, and returns an error when none were recorded or
// none were usable.
func (a *agreementScorer[I, O]) Score(_ context.Context, r TaskResult[I, O]) (Score, error) {
	a.mu.Lock()
	values, ok := a.recorded[r.Input]
	delete(a.recorded, r.Input)
	a.mu.Unlock()

	switch {
	case !ok:
		return Score{Name: a.name}, errors.New("no samples recorded for this case: list the agreement scorer after its median scorer")
	case len(values) == 0:
		return Score{Name: a.name}, errors.New("no usable sample to compare with a median")
	}

	median := values[len(values)/2]
	var agree int
	for _, v := range values {
		// The epsilon keeps a sample exactly one tolerance away (0.7 against a
		// median of 0.8) inside: the float difference is 0.10000000000000009.
		if math.Abs(v-median) <= agreementTolerance+1e-9 {
			agree++
		}
	}
	return Score{
		Name:    a.name,
		Value:   float64(agree) / float64(len(values)),
		Comment: fmt.Sprintf("%d of %d samples within %v of median %v %v", agree, len(values), agreementTolerance, median, values),
	}, nil
}
