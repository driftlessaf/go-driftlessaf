/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package compare_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/evals/experiment/compare"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
)

func writeSummaries(t *testing.T, summaries ...filesink.Summary) string {
	t.Helper()

	dir := t.TempDir()
	for _, s := range summaries {
		// Each eval leg uploads its own artifact, so summaries arrive in one
		// directory per suite.
		s.Timestamp = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
		if _, err := filesink.WriteSummary(filepath.Join(dir, "eval-summary-"+s.AgentName), s); err != nil {
			t.Fatalf("WriteSummary: %v", err)
		}
	}
	return dir
}

func suiteSummary(agent, commit string) filesink.Summary {
	return filesink.Summary{
		Experiment: agent + "-eval",
		AgentName:  agent,
		CommitSHA:  commit,
		Cases:      []filesink.CaseRecord{{Name: "a", Identity: "id-a", Scores: map[string]float64{"quality": 1}}},
	}
}

func TestLoadDirAndPair(t *testing.T) {
	t.Parallel()

	baseline, err := compare.LoadDir(writeSummaries(t, suiteSummary("judge", "base"), suiteSummary("summarizer", "base")))
	if err != nil {
		t.Fatalf("LoadDir(baseline): %v", err)
	}
	candidate, err := compare.LoadDir(writeSummaries(t, suiteSummary("classifier", "head"), suiteSummary("summarizer", "head")))
	if err != nil {
		t.Fatalf("LoadDir(candidate): %v", err)
	}

	report, err := compare.Pair(baseline, candidate)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}

	type paired struct {
		Agent, BaselineCommit, CandidateCommit string
	}
	got := struct {
		Results                           []paired
		MissingBaseline, MissingCandidate []compare.Suite
	}{MissingBaseline: report.MissingBaseline, MissingCandidate: report.MissingCandidate}
	for _, r := range report.Results {
		got.Results = append(got.Results, paired{r.AgentName, r.Baseline.CommitSHA, r.Candidate.CommitSHA})
	}

	want := struct {
		Results                           []paired
		MissingBaseline, MissingCandidate []compare.Suite
	}{
		Results:          []paired{{"summarizer", "base", "head"}},
		MissingBaseline:  []compare.Suite{{AgentName: "classifier", Experiment: "classifier-eval"}},
		MissingCandidate: []compare.Suite{{AgentName: "judge", Experiment: "judge-eval"}},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Pair (-want +got):\n%s", diff)
	}
}

func TestPairKeepsLatestDuplicate(t *testing.T) {
	t.Parallel()

	at := func(s filesink.Summary, hour int) filesink.Summary {
		s.Timestamp = time.Date(2026, 10, 1, hour, 0, 0, 0, time.UTC)
		return s
	}
	baseline := []filesink.Summary{at(suiteSummary("summarizer", "base"), 12)}
	candidate := []filesink.Summary{
		at(suiteSummary("summarizer", "head-retry"), 13),
		at(suiteSummary("summarizer", "head-first"), 12),
	}

	report, err := compare.Pair(baseline, candidate)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}

	type got struct {
		CandidateCommits []string
		Duplicates       []compare.Suite
	}
	g := got{Duplicates: report.Duplicates}
	for _, r := range report.Results {
		g.CandidateCommits = append(g.CandidateCommits, r.Candidate.CommitSHA)
	}

	want := got{
		CandidateCommits: []string{"head-retry"},
		Duplicates:       []compare.Suite{{AgentName: "summarizer", Experiment: "summarizer-eval"}},
	}
	if diff := cmp.Diff(want, g); diff != "" {
		t.Errorf("Pair (-want +got):\n%s", diff)
	}
}

// LoadDir reads summaries with [filesink.ReadSummary], so a summary of a
// schema version this package does not know fails the load instead of being
// compared as if it were the known version.
func TestLoadDirRejectsUnknownSchemaVersion(t *testing.T) {
	t.Parallel()

	dir := writeSummaries(t, suiteSummary("summarizer", "base"))
	newer := `{"schema_version":2,"experiment":"summarizer-eval","agent_name":"summarizer","timestamp":"2026-10-01T13:00:00Z","cases":[],"means":{"quality":1}}`
	if err := os.WriteFile(filepath.Join(dir, "eval-results-summarizer-eval-20261001-130000.json"), []byte(newer), 0o600); err != nil {
		t.Fatalf("write summary: %v", err)
	}

	if _, err := compare.LoadDir(dir); err == nil || !strings.Contains(err.Error(), "schema version 2") {
		t.Errorf("LoadDir: got err = %v, want one naming schema version 2", err)
	}
}
