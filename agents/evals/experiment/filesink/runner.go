/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package filesink

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/effort"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/stats"
)

// SchemaVersion is the version of the [Summary] format that [WriteSummary]
// writes and [ReadSummary] reads. A reader rejects a summary with a newer
// version, so a change to the format releases readers that accept the new
// version before any writer writes it.
const SchemaVersion = 1

// Config configures a [Runner].
type Config[O any] struct {
	// OutputDir is where summaries are written. Empty means the current
	// directory.
	OutputDir string
	// Model is the agent-under-test model recorded in the summary. Empty
	// leaves it out.
	Model string
	// AgentName, JudgeModel and CommitSHA identify the agent, the model
	// backing its LLM judge, and the source revision in the summary. Empty
	// values are left out.
	AgentName  string
	JudgeModel string
	CommitSHA  string
	// Effort is the reasoning effort an effort sweep ran the agent under test
	// at. Empty leaves it out.
	Effort effort.Level
	// Store is the trace store the Task wrote into via
	// experiment.PrepareCaseContext. When it is set, the summary records each
	// case's usage. May be nil.
	Store *experiment.TraceStore[O]
	// Output, when set, is called with each case's task output and its result
	// is recorded in that case's summary row, so what the agent produced (e.g.
	// the files it wrote) can be read from the summary alone. It must accept
	// the zero O that a failed task may return.
	Output func(O) any
	// ResolveRoute reports the route that served the agent under test, for
	// the [RunRecord] written next to the summary. Nil records no route: the
	// run record then holds only the run's start and end times.
	ResolveRoute RouteResolver
}

// Runner is the no-infra [experiment.Runner] implementation. Construct it with
// [New].
type Runner[I, O any] struct {
	cfg Config[O]
}

// New returns a Runner configured by cfg.
func New[I, O any](cfg Config[O]) *Runner[I, O] {
	cfg.OutputDir = cmp.Or(cfg.OutputDir, ".")
	return &Runner[I, O]{cfg: cfg}
}

// CaseRecord is one row in the eval summary JSON. It is exported so that other
// runners can write the same gate-readable file through [WriteSummary]. It is
// versioned with the [Summary] that holds it.
type CaseRecord struct {
	Name string `json:"name"`
	// Identity is the case's [experiment.Case.Identity]. It is empty when the
	// case's loader could not identify everything the case reads.
	Identity string             `json:"identity,omitempty"`
	Error    string             `json:"error,omitempty"`
	Scores   map[string]float64 `json:"scores"`
	// ScorerErrors maps each scorer that failed on this case to its error.
	// Those scorers have no entry in Scores.
	ScorerErrors map[string]string `json:"scorer_errors,omitempty"`
	// Usage is the Task's model usage. It is nil when the runner had no
	// trace store.
	Usage *experiment.Usage `json:"usage,omitempty"`
	// Traces breaks Usage down by the traces the Task recorded, one per
	// attempt, so a run can be read turn by turn. It is empty when the
	// runner had no trace store.
	Traces []TraceRecord `json:"traces,omitempty"`
	// Metadata is the case's [experiment.Case] Metadata, as given.
	Metadata map[string]any `json:"metadata,omitempty"`
	// Output is what [Config] Output recorded from the case's task output.
	Output any `json:"output,omitempty"`
}

// TraceRecord is the structural part of one trace: its timing, its model
// turns, and its tool calls' names and timing. It holds no prompt,
// completion, reasoning, tool argument or tool result, so a summary stays
// free of payloads even when the run captured them.
type TraceRecord struct {
	ID        string                    `json:"id,omitempty"`
	StartTime time.Time                 `json:"start_time"`
	EndTime   time.Time                 `json:"end_time"`
	Turns     []agenttrace.RecordedTurn `json:"turns,omitempty"`
	ToolCalls []ToolCallRecord          `json:"tool_calls,omitempty"`
}

// ToolCallRecord is one tool call's name and timing, and whether it ended in
// an error.
type ToolCallRecord struct {
	Name      string    `json:"name"`
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	Failed    bool      `json:"failed,omitempty"`
}

func traceRecords[O any](traces []*agenttrace.Trace[O]) []TraceRecord {
	records := make([]TraceRecord, 0, len(traces))
	for _, trace := range traces {
		calls := make([]ToolCallRecord, 0, len(trace.ToolCalls))
		for _, call := range trace.ToolCalls {
			calls = append(calls, ToolCallRecord{
				Name:      call.Name,
				StartTime: call.StartTime,
				EndTime:   call.EndTime,
				Failed:    call.Error != nil,
			})
		}
		records = append(records, TraceRecord{
			ID:        trace.ID,
			StartTime: trace.StartTime,
			EndTime:   trace.EndTime,
			Turns:     trace.Turns,
			ToolCalls: calls,
		})
	}
	return records
}

// RecordScorerError records that the named scorer failed on this case.
func (c *CaseRecord) RecordScorerError(scorer string, err error) {
	if c.ScorerErrors == nil {
		c.ScorerErrors = map[string]string{}
	}
	c.ScorerErrors[scorer] = err.Error()
}

// Summary is the full JSON document written for each experiment.
type Summary struct {
	// SchemaVersion is the version of the summary's format. [WriteSummary]
	// writes [SchemaVersion]. A summary without one, written before the field
	// existed, reads as version 1.
	SchemaVersion int       `json:"schema_version,omitempty"`
	Experiment    string    `json:"experiment"`
	Timestamp     time.Time `json:"timestamp"`
	Model         string    `json:"model,omitempty"`
	AgentName     string    `json:"agent_name,omitempty"`
	// JudgeModel is the model backing the LLM judge that graded the run.
	JudgeModel string `json:"judge_model,omitempty"`
	// Effort is the reasoning effort an effort sweep ran the agent under
	// test at.
	Effort effort.Level `json:"effort,omitempty"`
	// CommitSHA is the source revision that produced the run.
	CommitSHA string                       `json:"commit_sha,omitempty"`
	Cases     []CaseRecord                 `json:"cases"`
	Means     map[string]float64           `json:"means"`
	Comments  map[string]map[string]string `json:"comments,omitempty"`
}

// WriteOption configures [WriteSummary].
type WriteOption func(*writeConfig)

type writeConfig struct {
	resolveRoute RouteResolver
}

// WithRouteResolver sets the resolver that reports the route of the agent
// under test for the run record. A nil resolver records no route.
func WithRouteResolver(resolve RouteResolver) WriteOption {
	return func(c *writeConfig) { c.resolveRoute = resolve }
}

// WriteSummary writes the eval-results-<experiment>-<timestamp>.json document
// that the eval gate reads, into outputDir (empty means the current dir; a
// missing dir is created), and returns its path. It sets the summary's
// SchemaVersion to [SchemaVersion]. It is the writer that [Runner] and any
// other runner share, such as one that also sends each score to a results
// store and leaves this file for the gate. Keeping a single writer makes every
// runner produce the same gate input.
//
// Next to the summary it writes the experiment's [RunRecord], named
// eval-run-<experiment>-<timestamp>.json. The record's end time is when
// WriteSummary runs. Its route comes from the resolver that
// [WithRouteResolver] sets, called with the summary's Model, and is empty
// without one.
func WriteSummary(outputDir string, s Summary, opts ...WriteOption) (string, error) {
	var cfg writeConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	outputDir = cmp.Or(outputDir, ".")
	s.SchemaVersion = SchemaVersion
	// filepath.Base on the experiment name keeps an operator-supplied
	// experiment name (which may contain "/" or "..") from steering the
	// summary write outside outputDir.
	name := summaryPrefix + filepath.Base(s.Experiment) + "-" + s.Timestamp.Format("20060102-150405") + ".json"
	path := filepath.Join(outputDir, name)
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal summary: %w", err)
	}
	// Create outputDir at the write site: the summary lands at the end of an
	// experiment, long after startup, and e.g. a /tmp cleaner may have
	// removed the directory mid-run. Losing the whole corpus of live model
	// calls to a missing directory is far worse than recreating it here.
	if err := os.MkdirAll(outputDir, 0o700); err != nil {
		return "", fmt.Errorf("create output dir %q: %w", outputDir, err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("write summary %q: %w", path, err)
	}
	if err := writeRunRecord(path, newRunRecord(s, cfg.resolveRoute, time.Now().UTC())); err != nil {
		return "", err
	}
	return path, nil
}

// ReadSummary reads a summary that [WriteSummary] wrote. A summary without a
// schema version reads as version 1, and the returned SchemaVersion says so. A
// summary of any version other than [SchemaVersion] is an error, because this
// reader may misread its fields.
func ReadSummary(path string) (Summary, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Summary{}, fmt.Errorf("read summary %q: %w", path, err)
	}

	var s Summary
	if err := json.Unmarshal(data, &s); err != nil {
		return Summary{}, fmt.Errorf("parse summary %q: %w", path, err)
	}
	s.SchemaVersion = cmp.Or(s.SchemaVersion, SchemaVersion)
	if s.SchemaVersion != SchemaVersion {
		return Summary{}, fmt.Errorf("summary %q has schema version %d, want %d", path, s.SchemaVersion, SchemaVersion)
	}

	return s, nil
}

// RunExperiment implements [experiment.Runner]. It runs the cases (bounded by
// opts.Concurrency; <= 1 is sequential), invokes every scorer, prints a
// one-liner per score, and writes a JSON summary to
// <outputDir>/eval-results-<experiment>-<timestamp>.json.
func (r *Runner[I, O]) RunExperiment(ctx context.Context, opts experiment.Opts[I, O]) (experiment.Result, error) {
	out := Summary{
		Experiment: opts.ExperimentName,
		Timestamp:  time.Now().UTC(),
		Model:      r.cfg.Model,
		AgentName:  r.cfg.AgentName,
		JudgeModel: r.cfg.JudgeModel,
		Effort:     r.cfg.Effort,
		CommitSHA:  r.cfg.CommitSHA,
		Cases:      make([]CaseRecord, 0, len(opts.Cases)),
		Means:      map[string]float64{},
		Comments:   map[string]map[string]string{},
	}

	sums := map[string]float64{}
	counts := map[string]int{}
	scores := map[string][]float64{}

	for _, sc := range experiment.ExecuteCases(ctx, opts) {
		rec := CaseRecord{Name: sc.Case.Name, Identity: sc.Case.Identity, Scores: map[string]float64{}, Metadata: sc.Case.Metadata}
		if r.cfg.Output != nil {
			rec.Output = r.cfg.Output(sc.Output)
		}
		if sc.TaskErr != nil {
			rec.Error = sc.TaskErr.Error()
			fmt.Printf("[file] case=%q FAILED: %v\n", sc.Case.Name, sc.TaskErr)
		}
		if r.cfg.Store != nil {
			traces := r.cfg.Store.LoadAll(sc.Case.Input)
			usage := experiment.UsageFromTraces(traces)
			rec.Usage = &usage
			rec.Traces = traceRecords(traces)
		}

		for _, v := range sc.Scores {
			if v.Err != nil {
				fmt.Printf("[file] case=%q scorer=%q ERROR: %v\n", sc.Case.Name, v.Name, v.Err)
				rec.RecordScorerError(v.Name, v.Err)
				continue
			}
			rec.Scores[v.Name] = v.Value
			sums[v.Name] += v.Value
			counts[v.Name]++
			scores[v.Name] = append(scores[v.Name], v.Value)
			if v.Comment != "" {
				if out.Comments[sc.Case.Name] == nil {
					out.Comments[sc.Case.Name] = map[string]string{}
				}
				out.Comments[sc.Case.Name][v.Name] = v.Comment
			}
			fmt.Printf("[file] case=%q scorer=%q score=%.3f\n", sc.Case.Name, v.Name, v.Value)
		}
		out.Cases = append(out.Cases, rec)
	}

	for name, sum := range sums {
		if counts[name] > 0 {
			out.Means[name] = sum / float64(counts[name])
		}
	}

	path, err := WriteSummary(r.cfg.OutputDir, out, WithRouteResolver(r.cfg.ResolveRoute))
	if err != nil {
		return nil, err
	}

	byScorer := make(map[string]stats.ScorerStats, len(scores))
	for name, vs := range scores {
		byScorer[name] = stats.Compute(vs)
	}

	fmt.Printf("[file] experiment=%q wrote summary to %s\n", opts.ExperimentName, path)
	for name, st := range byScorer {
		fmt.Printf("[file]   mean %s = %s\n", name, st)
	}

	return &result{path: path, means: out.Means, stats: byScorer}, nil
}

type result struct {
	path  string
	means map[string]float64
	stats map[string]stats.ScorerStats
}

func (r *result) Permalink() (string, error) {
	return "file://" + r.path, nil
}

func (r *result) SummaryByScorer() map[string]float64 {
	// Defensive copy so the caller can't mutate our state.
	return maps.Clone(r.means)
}

func (r *result) StatsByScorer() map[string]stats.ScorerStats {
	return maps.Clone(r.stats)
}
