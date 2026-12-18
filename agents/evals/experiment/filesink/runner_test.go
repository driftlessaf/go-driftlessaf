/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package filesink_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
	"chainguard.dev/driftlessaf/agents/evals/experiment/gate"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

// WriteSummary records the agent-under-test model so the gate comment can show
// it; an empty model is omitted from the JSON.
func TestWriteSummaryModel(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	cases := []filesink.CaseRecord{{Name: "c1", Scores: map[string]float64{"ok": 1}}}
	means := map[string]float64{"ok": 1}

	read := func(path string) struct {
		Model string `json:"model"`
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read summary: %v", err)
		}
		var got struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("unmarshal summary: %v", err)
		}
		return got
	}

	path, err := filesink.WriteSummary(dir, filesink.Summary{Experiment: "exp", Model: "claude-sonnet-4-6@default", Timestamp: ts, Cases: cases, Means: means})
	if err != nil {
		t.Fatalf("WriteSummary: %v", err)
	}
	if got := read(path).Model; got != "claude-sonnet-4-6@default" {
		t.Errorf("model = %q, want claude-sonnet-4-6@default", got)
	}

	path, err = filesink.WriteSummary(dir, filesink.Summary{Experiment: "exp", Timestamp: ts, Cases: cases, Means: means})
	if err != nil {
		t.Fatalf("WriteSummary (no model): %v", err)
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "\"model\"") {
		t.Errorf("empty model should be omitted from summary JSON:\n%s", data)
	}
}

// The comments map that WriteSummary writes must reach the gate unchanged, so a
// scorer comment recorded by the runner appears in the gate PR comment.
func TestWriteSummaryCommentsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	comments := map[string]map[string]string{
		"recovers-tool-error": {"no-errors": "recovered errors: search_packages (1)"},
	}

	path, err := filesink.WriteSummary(dir, filesink.Summary{
		Experiment: "exp",
		Timestamp:  ts,
		Cases:      []filesink.CaseRecord{{Name: "recovers-tool-error", Scores: map[string]float64{"no-errors": 1}}},
		Means:      map[string]float64{"no-errors": 1},
		Comments:   comments,
	})
	if err != nil {
		t.Fatalf("WriteSummary: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read summary: %v", err)
	}
	s, err := gate.ParseSummary(data)
	if err != nil {
		t.Fatalf("gate.ParseSummary: %v", err)
	}
	if diff := cmp.Diff(comments, s.Comments); diff != "" {
		t.Errorf("comments round trip (-want +got):\n%s", diff)
	}

	// An empty comments map leaves the key out of the JSON.
	path, err = filesink.WriteSummary(dir, filesink.Summary{
		Experiment: "exp-nocomments",
		Timestamp:  ts,
		Cases:      []filesink.CaseRecord{{Name: "c1", Scores: map[string]float64{"no-errors": 1}}},
		Means:      map[string]float64{"no-errors": 1},
	})
	if err != nil {
		t.Fatalf("WriteSummary (no comments): %v", err)
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "\"comments\"") {
		t.Errorf("empty comments should be omitted from summary JSON:\n%s", data)
	}
}

// WriteSummary creates a missing output dir instead of failing: the summary
// lands at experiment end, and a dir removed mid-run (e.g. OUTPUT_DIR under a
// /tmp cleaner) must not cost the whole corpus of live model calls.
func TestWriteSummaryCreatesMissingOutputDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "removed", "mid-run")
	ts := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)

	path, err := filesink.WriteSummary(dir, filesink.Summary{
		Experiment: "exp",
		Timestamp:  ts,
		Cases:      []filesink.CaseRecord{{Name: "c1", Scores: map[string]float64{"ok": 1}}},
		Means:      map[string]float64{"ok": 1},
	})
	if err != nil {
		t.Fatalf("WriteSummary: %v", err)
	}
	if got, want := filepath.Dir(path), dir; got != want {
		t.Errorf("summary dir = %q, want %q", got, want)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("summary not written: %v", err)
	}
}

// perInputScorer scores each case by a fixed per-input value and errors on
// inputs listed in errOn.
type perInputScorer struct {
	name   string
	values map[string]float64
	errOn  map[string]struct{}
}

func (s perInputScorer) Name() string { return s.name }

func (s perInputScorer) Score(_ context.Context, r experiment.TaskResult[string, string]) (experiment.Score, error) {
	if _, ok := s.errOn[r.Input]; ok {
		return experiment.Score{}, errors.New("scorer unavailable")
	}
	return experiment.Score{Name: s.name, Value: s.values[r.Input]}, nil
}

// TestRunExperimentMeansSkipErroredScorers pins the aggregation semantics: a
// scorer error drops that (case, scorer) pair from both the case record and
// the mean's denominator — it must not fold in as 0.0 — and means are means,
// not sums.
func TestRunExperimentMeansSkipErroredScorers(t *testing.T) {
	dir := t.TempDir()
	r := filesink.New[string, string](filesink.Config[string]{OutputDir: dir})
	result, err := r.RunExperiment(t.Context(), experiment.Opts[string, string]{
		ExperimentName: "agg-test",
		Cases: []experiment.Case[string, string]{
			{Name: "a", Input: "a"}, {Name: "b", Input: "b"}, {Name: "c", Input: "c"},
		},
		Task: func(_ context.Context, in string) (string, error) { return in, nil },
		Scorers: []experiment.Scorer[string, string]{
			perInputScorer{name: "quality", values: map[string]float64{"a": 0.2, "b": 0.5, "c": 0.8}},
			perInputScorer{name: "flaky", values: map[string]float64{"a": 1.0, "c": 1.0}, errOn: map[string]struct{}{"b": {}}},
		},
	})
	if err != nil {
		t.Fatalf("RunExperiment: %v", err)
	}

	means := result.SummaryByScorer()
	// (0.2+0.5+0.8)/3: a sum would report 1.5.
	if got, want := means["quality"], 0.5; math.Abs(got-want) > 1e-9 {
		t.Errorf("quality mean = %v, want %v", got, want)
	}
	// The errored (b, flaky) pair must leave both numerator and denominator:
	// (1.0+1.0)/2. Folding the error in as 0.0 would report 2/3.
	if got, want := means["flaky"], 1.0; math.Abs(got-want) > 1e-9 {
		t.Errorf("flaky mean = %v, want %v", got, want)
	}

	// The stats cover the same scorers over the same (non-errored) scores, and
	// their mean is the SummaryByScorer mean exactly.
	stats := result.StatsByScorer()
	if len(stats) != len(means) {
		t.Errorf("StatsByScorer has %d scorers, want %d (same as SummaryByScorer)", len(stats), len(means))
	}
	for name, mean := range means {
		if got := stats[name].Mean; got != mean {
			t.Errorf("%s stats mean = %v, want SummaryByScorer mean %v", name, got, mean)
		}
	}
	if q := stats["quality"]; q.N != 3 || q.StdErr <= 0 || !(q.CILow < q.Mean && q.Mean < q.CIHigh) {
		t.Errorf("quality stats = %+v, want n=3 with a non-zero spread bracketing the mean", q)
	}
	if f := stats["flaky"]; f.N != 2 || f.StdErr != 0 || f.CILow != 1 || f.CIHigh != 1 {
		t.Errorf("flaky stats = %+v, want n=2, zero spread at 1.0 (errored case excluded)", f)
	}

	// The per-case record omits the errored scorer's score and records its
	// error instead.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var data []byte
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "eval-results-") {
			if data, err = os.ReadFile(dir + "/" + e.Name()); err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
		}
	}
	var summary filesink.Summary
	if err := json.Unmarshal(data, &summary); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	want := []filesink.CaseRecord{
		{Name: "a", Scores: map[string]float64{"quality": 0.2, "flaky": 1}},
		{Name: "b", Scores: map[string]float64{"quality": 0.5}, ScorerErrors: map[string]string{"flaky": "scorer unavailable"}},
		{Name: "c", Scores: map[string]float64{"quality": 0.8, "flaky": 1}},
	}
	if diff := cmp.Diff(want, summary.Cases); diff != "" {
		t.Errorf("summary cases (-want +got):\n%s", diff)
	}
}

func TestRunExperimentInvalidScoresAreUnmeasured(t *testing.T) {
	t.Parallel()
	r := filesink.New[string, string](filesink.Config[string]{OutputDir: t.TempDir()})
	values := map[string]float64{
		"zero": 0, "half": 0.5, "one": 1,
		"negative": -0.1, "eleven": 11, "nan": math.NaN(), "positive infinity": math.Inf(1), "negative infinity": math.Inf(-1),
	}
	var cases []experiment.Case[string, string]
	for name := range values {
		cases = append(cases, experiment.Case[string, string]{Name: name, Input: name})
	}
	result, err := r.RunExperiment(t.Context(), experiment.Opts[string, string]{
		ExperimentName: "invalid-scores", Cases: cases,
		Task:    func(_ context.Context, in string) (string, error) { return in, nil },
		Scorers: []experiment.Scorer[string, string]{perInputScorer{name: "quality", values: values}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := result.SummaryByScorer()["quality"]; got != 0.5 {
		t.Errorf("mean = %v, want 0.5 from the three valid measurements", got)
	}
	link, err := result.Permalink()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(strings.TrimPrefix(link, "file://"))
	if err != nil {
		t.Fatal(err)
	}
	summary, err := gate.ParseSummary(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range summary.Cases {
		_, measured := c.Scores["quality"]
		want := c.Name == "zero" || c.Name == "half" || c.Name == "one"
		if measured != want {
			t.Errorf("case %q measured = %v, want %v", c.Name, measured, want)
		}
	}
	// Even a zero quality floor must fail when invalid measurements leave
	// fewer observations than the declared complete cohort.
	assessment := gate.Evaluate("test", gate.AgentThresholds{MinCases: len(cases), Scorers: map[string]gate.ScorerThreshold{"quality": {MinPass: 0}}}, summary)
	if err := gate.BlockError(assessment); err == nil {
		t.Error("gate accepted incomplete measurements, want min_cases failure")
	}
}

// Each case's usage covers every trace its Task stored, because a retried
// attempt is billed like the one that succeeded. Without a trace store the
// summary records no usage at all, which is distinct from zero usage.
func TestRunExperimentRecordsUsage(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	attempt := func(turns ...agenttrace.RecordedTurn) *agenttrace.Trace[string] {
		return &agenttrace.Trace[string]{
			Turns:     turns,
			ToolCalls: []*agenttrace.ToolCall[string]{{Name: "read"}},
			StartTime: start,
			EndTime:   start.Add(2 * time.Second),
		}
	}
	gemini := agenttrace.RecordedTurn{Protocol: "google-gen-ai", InputTokens: 1000, OutputTokens: 10, CacheReadTokens: 800}
	claude := agenttrace.RecordedTurn{Protocol: "anthropic-messages", InputTokens: 100, OutputTokens: 20, CacheReadTokens: 800, CacheCreationTokens: 50}

	tests := []struct {
		name      string
		withStore bool
		want      []filesink.CaseRecord
	}{{
		name:      "with a trace store",
		withStore: true,
		want: []filesink.CaseRecord{{
			Name:   "retried",
			Scores: map[string]float64{},
			Usage: &experiment.Usage{
				Attempts: 2, InputTokens: 1100, OutputTokens: 30, CacheReadTokens: 1600,
				CacheCreationTokens: 50, PromptTokens: 1000 + 950, ToolCalls: 2, LatencyMS: 4000,
			},
			Traces: []filesink.TraceRecord{{
				StartTime: start, EndTime: start.Add(2 * time.Second),
				Turns: []agenttrace.RecordedTurn{gemini}, ToolCalls: []filesink.ToolCallRecord{{Name: "read"}},
			}, {
				StartTime: start, EndTime: start.Add(2 * time.Second),
				Turns: []agenttrace.RecordedTurn{claude}, ToolCalls: []filesink.ToolCallRecord{{Name: "read"}},
			}},
		}, {
			Name:   "untraced",
			Scores: map[string]float64{},
			Usage:  &experiment.Usage{},
		}},
	}, {
		name: "without a trace store",
		want: []filesink.CaseRecord{
			{Name: "retried", Scores: map[string]float64{}},
			{Name: "untraced", Scores: map[string]float64{}},
		},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			store := &experiment.TraceStore[string]{}
			cfg := filesink.Config[string]{OutputDir: t.TempDir()}
			if tt.withStore {
				cfg.Store = store
			}

			result, err := filesink.New[string, string](cfg).RunExperiment(t.Context(), experiment.Opts[string, string]{
				ExperimentName: "usage",
				Cases: []experiment.Case[string, string]{
					{Name: "retried", Input: "retried"},
					{Name: "untraced", Input: "untraced"},
				},
				Task: func(_ context.Context, in string) (string, error) {
					if in == "retried" {
						store.Store(in, attempt(gemini))
						store.Store(in, attempt(claude))
					}
					return in, nil
				},
			})
			if err != nil {
				t.Fatalf("RunExperiment: %v", err)
			}

			link, err := result.Permalink()
			if err != nil {
				t.Fatalf("Permalink: %v", err)
			}
			data, err := os.ReadFile(strings.TrimPrefix(link, "file://"))
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			var got filesink.Summary
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("unmarshal summary: %v", err)
			}
			if diff := cmp.Diff(tt.want, got.Cases); diff != "" {
				t.Errorf("cases (-want +got):\n%s", diff)
			}
		})
	}
}

// The summary records each trace's turns and tool-call timing, but none of
// the payloads the trace captured: not the prompt, the result, the reasoning,
// or a tool call's arguments and result.
func TestRunExperimentRecordsTracesWithoutPayloads(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	secret := "payload-" + rand.Text()
	turn := agenttrace.RecordedTurn{
		Index: 0, Model: "gemini-4-neon", Protocol: "google-gen-ai",
		InputTokens: 900, OutputTokens: 300, ReasoningTokens: 250, CacheReadTokens: 400,
		StartTime: start, EndTime: start.Add(3 * time.Second),
	}
	trace := &agenttrace.Trace[string]{
		ID:          "trace-1",
		InputPrompt: secret,
		Reasoning:   []agenttrace.ReasoningContent{{Thinking: secret}},
		Result:      secret,
		Turns:       []agenttrace.RecordedTurn{turn},
		ToolCalls: []*agenttrace.ToolCall[string]{{
			ID: "call-1", Name: "read_file",
			Params: map[string]any{"path": secret}, Result: secret, Error: errors.New(secret),
			StartTime: start.Add(3 * time.Second), EndTime: start.Add(4 * time.Second),
		}},
		StartTime: start,
		EndTime:   start.Add(5 * time.Second),
	}

	store := &experiment.TraceStore[string]{}
	result, err := filesink.New[string, string](filesink.Config[string]{OutputDir: t.TempDir(), Store: store}).RunExperiment(t.Context(), experiment.Opts[string, string]{
		ExperimentName: "traces",
		Cases:          []experiment.Case[string, string]{{Name: "case", Input: "case"}},
		Task: func(_ context.Context, in string) (string, error) {
			store.Store(in, trace)
			return in, nil
		},
	})
	if err != nil {
		t.Fatalf("RunExperiment: %v", err)
	}
	link, err := result.Permalink()
	if err != nil {
		t.Fatalf("Permalink: %v", err)
	}
	data, err := os.ReadFile(strings.TrimPrefix(link, "file://"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	if strings.Contains(string(data), secret) {
		t.Errorf("summary contains a trace payload:\n%s", data)
	}
	var got filesink.Summary
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	want := []filesink.TraceRecord{{
		ID: "trace-1", StartTime: start, EndTime: start.Add(5 * time.Second),
		Turns: []agenttrace.RecordedTurn{turn},
		ToolCalls: []filesink.ToolCallRecord{{
			Name: "read_file", StartTime: start.Add(3 * time.Second), EndTime: start.Add(4 * time.Second), Failed: true,
		}},
	}}
	if len(got.Cases) != 1 {
		t.Fatalf("cases: got = %d, want = 1", len(got.Cases))
	}
	if diff := cmp.Diff(want, got.Cases[0].Traces); diff != "" {
		t.Errorf("traces (-want +got):\n%s", diff)
	}
}

// The summary records which agent, models and revision produced it, and each
// case's fixture identity, so two summaries can be checked for comparability.
func TestRunExperimentRecordsRunIdentity(t *testing.T) {
	t.Parallel()

	result, err := filesink.New[string, string](filesink.Config[string]{
		OutputDir:  t.TempDir(),
		Model:      "gemini-3.5-flash-lite",
		AgentName:  "summarizer",
		JudgeModel: "claude-haiku-5-5",
		CommitSHA:  "4fdeaece",
	}).RunExperiment(t.Context(), experiment.Opts[string, string]{
		ExperimentName: "identity",
		Cases: []experiment.Case[string, string]{
			{Name: "identified", Input: "a", Identity: "sha256:aa"},
			{Name: "unidentified", Input: "b"},
		},
		Task: func(_ context.Context, in string) (string, error) { return in, nil },
	})
	if err != nil {
		t.Fatalf("RunExperiment: %v", err)
	}

	link, err := result.Permalink()
	if err != nil {
		t.Fatalf("Permalink: %v", err)
	}
	data, err := os.ReadFile(strings.TrimPrefix(link, "file://"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var got filesink.Summary
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}

	want := filesink.Summary{
		SchemaVersion: filesink.SchemaVersion,
		Experiment:    "identity",
		Model:         "gemini-3.5-flash-lite",
		AgentName:     "summarizer",
		JudgeModel:    "claude-haiku-5-5",
		CommitSHA:     "4fdeaece",
		Cases: []filesink.CaseRecord{
			{Name: "identified", Identity: "sha256:aa", Scores: map[string]float64{}},
			{Name: "unidentified", Scores: map[string]float64{}},
		},
		Means: map[string]float64{},
	}
	if diff := cmp.Diff(want, got, cmpopts.IgnoreFields(filesink.Summary{}, "Timestamp")); diff != "" {
		t.Errorf("summary (-want +got):\n%s", diff)
	}
}

// TestRunExperimentRecordsMetadataAndOutput checks each summary row carries
// its case's Metadata and, with Config.Output, what the output function recorded
// from the task output, and that neither key is written when there is nothing
// to record.
func TestRunExperimentRecordsMetadataAndOutput(t *testing.T) {
	cases := []experiment.Case[string, string]{
		{Name: "a", Input: "a", Metadata: map[string]any{"variant": "on"}},
		{Name: "b", Input: "b"},
	}
	task := func(_ context.Context, in string) (string, error) { return "wrote " + in, nil }

	read := func(t *testing.T, result experiment.Result) map[string]filesink.CaseRecord {
		t.Helper()
		link, err := result.Permalink()
		if err != nil {
			t.Fatalf("Permalink: %v", err)
		}
		data, err := os.ReadFile(strings.TrimPrefix(link, "file://"))
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		var summary struct {
			Cases []filesink.CaseRecord `json:"cases"`
		}
		if err := json.Unmarshal(data, &summary); err != nil {
			t.Fatalf("unmarshal summary: %v", err)
		}
		rows := make(map[string]filesink.CaseRecord, len(summary.Cases))
		for _, c := range summary.Cases {
			rows[c.Name] = c
		}
		return rows
	}

	t.Run("with output", func(t *testing.T) {
		r := filesink.New[string, string](filesink.Config[string]{OutputDir: t.TempDir(), Output: func(o string) any {
			return map[string]string{"file.sh": o}
		}})
		result, err := r.RunExperiment(t.Context(), experiment.Opts[string, string]{
			ExperimentName: "output", Cases: cases, Task: task,
		})
		if err != nil {
			t.Fatalf("RunExperiment: %v", err)
		}
		rows := read(t, result)
		if diff := cmp.Diff(map[string]any{"variant": "on"}, rows["a"].Metadata); diff != "" {
			t.Errorf("case a metadata (-want +got):\n%s", diff)
		}
		if rows["b"].Metadata != nil {
			t.Errorf("case b metadata: got = %v, want none", rows["b"].Metadata)
		}
		if diff := cmp.Diff(map[string]any{"file.sh": "wrote b"}, rows["b"].Output); diff != "" {
			t.Errorf("case b output (-want +got):\n%s", diff)
		}
	})

	t.Run("without output", func(t *testing.T) {
		r := filesink.New[string, string](filesink.Config[string]{OutputDir: t.TempDir()})
		result, err := r.RunExperiment(t.Context(), experiment.Opts[string, string]{
			ExperimentName: "no-output", Cases: cases[1:], Task: task,
		})
		if err != nil {
			t.Fatalf("RunExperiment: %v", err)
		}
		link, _ := result.Permalink()
		data, err := os.ReadFile(strings.TrimPrefix(link, "file://"))
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		for _, key := range []string{`"output"`, `"metadata"`} {
			if strings.Contains(string(data), key) {
				t.Errorf("summary has %s with nothing to record:\n%s", key, data)
			}
		}
	})
}
