/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package compare

import (
	"cmp"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
)

// Suite identifies one eval suite in a presubmit run.
type Suite struct {
	AgentName  string
	Experiment string
}

// Report is every comparison from one presubmit run.
type Report struct {
	Results []Result
	// MissingBaseline lists suites that have a candidate summary but no
	// baseline summary, and MissingCandidate the reverse.
	MissingBaseline  []Suite
	MissingCandidate []Suite
	// Duplicates lists suites that have more than one summary on either side.
	// A rerun leg uploads a second summary, so Pair compares the latest by
	// Timestamp.
	Duplicates []Suite
}

// LoadDir reads every eval-results-*.json summary below dir, in path order.
func LoadDir(dir string) ([]filesink.Summary, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(name, "eval-results-") && strings.HasSuffix(name, ".json") {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing summaries in %q: %w", dir, err)
	}
	slices.Sort(paths)

	summaries := make([]filesink.Summary, 0, len(paths))
	for _, path := range paths {
		s, err := filesink.ReadSummary(path)
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, s)
	}

	return summaries, nil
}

// Pair compares each suite that has a summary in both lists, and reports the
// suites that have a summary in only one. Results, missing suites and
// duplicates are sorted by agent and experiment.
func Pair(baseline, candidate []filesink.Summary) (Report, error) {
	duplicates := make(map[Suite]struct{})
	base := indexSuites(baseline, duplicates)
	cand := indexSuites(candidate, duplicates)

	r := Report{Duplicates: sortedSuites(duplicates)}
	for _, suite := range sortedSuites(base) {
		c, ok := cand[suite]
		if !ok {
			r.MissingCandidate = append(r.MissingCandidate, suite)
			continue
		}

		result, err := Compare(base[suite], c)
		if err != nil {
			return Report{}, fmt.Errorf("comparing %s/%s: %w", suite.AgentName, suite.Experiment, err)
		}
		r.Results = append(r.Results, result)
	}
	for _, suite := range sortedSuites(cand) {
		if _, ok := base[suite]; !ok {
			r.MissingBaseline = append(r.MissingBaseline, suite)
		}
	}

	return r, nil
}

// indexSuites returns the latest summary of each suite, and adds each suite
// with more than one summary to duplicates. Of two summaries with the same
// Timestamp, the later one in the list wins.
func indexSuites(summaries []filesink.Summary, duplicates map[Suite]struct{}) map[Suite]filesink.Summary {
	bySuite := make(map[Suite]filesink.Summary, len(summaries))
	for _, s := range summaries {
		suite := Suite{AgentName: s.AgentName, Experiment: s.Experiment}

		previous, ok := bySuite[suite]
		if ok {
			duplicates[suite] = struct{}{}
		}
		if ok && s.Timestamp.Before(previous.Timestamp) {
			continue
		}

		bySuite[suite] = s
	}
	return bySuite
}

func sortedSuites[V any](m map[Suite]V) []Suite {
	suites := make([]Suite, 0, len(m))
	for suite := range m {
		suites = append(suites, suite)
	}
	slices.SortFunc(suites, func(a, b Suite) int {
		return cmp.Or(cmp.Compare(a.AgentName, b.AgentName), cmp.Compare(a.Experiment, b.Experiment))
	})
	return suites
}
