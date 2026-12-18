/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/evals"
	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
	"chainguard.dev/driftlessaf/agents/evals/experiment/gate"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func TestBuildRunner(t *testing.T) {
	for _, backend := range []string{"file", ""} {
		if _, err := BuildRunner[string, string](backend, t.TempDir()); err != nil {
			t.Errorf("BuildRunner(%q): unexpected error: %v", backend, err)
		}
	}
	// A backend that needs wiring comes only through RunConfig.Backends, so
	// BuildRunner knows the file sink alone.
	_, err := BuildRunner[string, string]("nope", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), `unknown backend "nope" (want file)`) {
		t.Errorf("BuildRunner(\"nope\"): err = %v, want the unknown-backend error naming only file", err)
	}
}

// The file backend takes the trace store and run metadata from the run info,
// so its summary records the usage, agent, judge model and commit that a
// comparison between revisions needs.
func TestBuildRunnerFileRecordsRunInfo(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store := &experiment.TraceStore[string]{}
	runner, err := buildRunner[string, string](t.Context(), "file", dir, &RunInfo[string]{
		Store:      store,
		AgentName:  "test-agent",
		Model:      "gemini-3.5-flash-lite",
		JudgeModel: "claude-haiku-5-5",
		CommitSHA:  "4fdeaece",
	}, nil, nil, nil)
	if err != nil {
		t.Fatalf("buildRunner: %v", err)
	}

	if _, err := runner.RunExperiment(t.Context(), experiment.Opts[string, string]{
		ExperimentName: "wiring",
		Cases:          []experiment.Case[string, string]{{Name: "a", Input: "a"}},
		Task: func(_ context.Context, in string) (string, error) {
			store.Store(in, &agenttrace.Trace[string]{Turns: []agenttrace.RecordedTurn{{InputTokens: 10}}})
			return in, nil
		},
	}); err != nil {
		t.Fatalf("RunExperiment: %v", err)
	}

	paths, err := filepath.Glob(filepath.Join(dir, "eval-results-*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("want one summary, got %v (err %v)", paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var got filesink.Summary
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}

	want := filesink.Summary{
		SchemaVersion: 1,
		Experiment:    "wiring",
		Model:         "gemini-3.5-flash-lite",
		AgentName:     "test-agent",
		JudgeModel:    "claude-haiku-5-5",
		CommitSHA:     "4fdeaece",
		Cases: []filesink.CaseRecord{{
			Name:   "a",
			Scores: map[string]float64{},
			Usage:  &experiment.Usage{Attempts: 1, InputTokens: 10, PromptTokens: 10},
			Traces: []filesink.TraceRecord{{Turns: []agenttrace.RecordedTurn{{InputTokens: 10}}}},
		}},
		Means: map[string]float64{},
	}
	if diff := cmp.Diff(want, got, cmpopts.IgnoreFields(filesink.Summary{}, "Timestamp")); diff != "" {
		t.Errorf("summary (-want +got):\n%s", diff)
	}
}

// funcScorer is a trivial scorer that records which case inputs it saw.
type funcScorer struct {
	name  string
	seen  *[]string
	value float64
}

func (s funcScorer) Name() string { return s.name }
func (s funcScorer) Score(_ context.Context, r experiment.TaskResult[string, string]) (experiment.Score, error) {
	if s.seen != nil {
		*s.seen = append(*s.seen, r.Input)
	}
	return experiment.Score{Name: s.name, Value: s.value}, nil
}

func TestRunShortTrimsCases(t *testing.T) {
	cases := []experiment.Case[string, string]{
		{Name: "a", Input: "a"},
		{Name: "b", Input: "b"},
		{Name: "c", Input: "c"},
		{Name: "d", Input: "d"},
	}
	var ran, scored []string
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "trim-test",
		Backend:        "file",
		OutputDir:      t.TempDir(),
		Short:          true,
		Cases:          cases,
		Task: func(_ context.Context, in string) (string, error) {
			ran = append(ran, in)
			return in, nil
		},
		Scorers: []experiment.Scorer[string, string]{funcScorer{name: "x", seen: &scored}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(ran) != ShortCaseLimit {
		t.Errorf("--short ran %d cases, want %d", len(ran), ShortCaseLimit)
	}
	if len(scored) != ShortCaseLimit {
		t.Errorf("--short scored %d cases, want %d", len(scored), ShortCaseLimit)
	}
}

// TestRunFileBackendRecordsModel covers the wiring that lets the gate comment
// show the model: Run pulls it off c.Info and hands it to the file sink, which
// records it in the summary even on the file backend.
func TestRunFileBackendRecordsModel(t *testing.T) {
	dir := t.TempDir()
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "model-test",
		Backend:        "file",
		OutputDir:      dir,
		Cases:          []experiment.Case[string, string]{{Name: "a", Input: "a"}},
		Task:           func(_ context.Context, in string) (string, error) { return in, nil },
		Scorers:        []experiment.Scorer[string, string]{funcScorer{name: "x", value: 1}},
		Info:           &RunInfo[string]{Model: "claude-sonnet-4-6@default"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var summaryPath string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "eval-results-") && strings.HasSuffix(e.Name(), ".json") {
			summaryPath = filepath.Join(dir, e.Name())
		}
	}
	if summaryPath == "" {
		t.Fatalf("no eval-results summary written in %s", dir)
	}

	data, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var got struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	if got.Model != "claude-sonnet-4-6@default" {
		t.Errorf("summary model = %q, want claude-sonnet-4-6@default", got.Model)
	}
}

// RunConfig.Output reaches the file sink, which records it on each case's
// summary row.
func TestRunFileBackendRecordsOutput(t *testing.T) {
	dir := t.TempDir()
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "output-test",
		Backend:        "file",
		OutputDir:      dir,
		Cases:          []experiment.Case[string, string]{{Name: "a", Input: "a"}},
		Task:           func(_ context.Context, in string) (string, error) { return "out-" + in, nil },
		Scorers:        []experiment.Scorer[string, string]{funcScorer{name: "x", value: 1}},
		Output:         func(o string) any { return o },
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	paths, err := filepath.Glob(filepath.Join(dir, "eval-results-*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("summaries in %s: got = %v (err %v), want exactly one", dir, paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var got struct {
		Cases []struct {
			Output string `json:"output"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	if len(got.Cases) != 1 || got.Cases[0].Output != "out-a" {
		t.Errorf("summary cases = %+v, want one case with output %q", got.Cases, "out-a")
	}
}

func TestRunGateBlocksBelowThreshold(t *testing.T) {
	thresholds := filepath.Join(t.TempDir(), "thresholds.yaml")
	if err := os.WriteFile(thresholds, []byte(`
agents:
  test-agent:
    experiment: gate-test
    agent_name: test-agent-name
    scorers:
      quality:
        min_pass: 0.9
`), 0o600); err != nil {
		t.Fatal(err)
	}

	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName:     "gate-test",
		Backend:            "file",
		OutputDir:          t.TempDir(),
		Cases:              []experiment.Case[string, string]{{Name: "case", Input: "case"}},
		Task:               func(_ context.Context, in string) (string, error) { return in, nil },
		Scorers:            []experiment.Scorer[string, string]{funcScorer{name: "quality", value: 0.5}},
		AgentName:          "test-agent-name",
		Gate:               true,
		GateThresholdsPath: thresholds,
		GateContractYAML:   "not used when path is set",
	})
	if err == nil {
		t.Fatal("Run with --gate below threshold: got nil error, want blocking error")
	}
}

func TestRunGateRequiresAgentName(t *testing.T) {
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName:   "gate-test",
		Backend:          "file",
		OutputDir:        t.TempDir(),
		Cases:            []experiment.Case[string, string]{{Name: "case", Input: "case"}},
		Task:             func(_ context.Context, in string) (string, error) { return in, nil },
		Scorers:          []experiment.Scorer[string, string]{funcScorer{name: "quality", value: 1.0}},
		Gate:             true,
		GateContractYAML: "agents: {}",
		// No AgentName.
	})
	if err == nil || !strings.Contains(err.Error(), "requires AgentName") {
		t.Fatalf("--gate with no AgentName: err = %v, want it to mention AgentName", err)
	}
}

func TestRunGateRequiresThresholdSource(t *testing.T) {
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "gate-test",
		Backend:        "file",
		OutputDir:      t.TempDir(),
		Cases:          []experiment.Case[string, string]{{Name: "case", Input: "case"}},
		Task:           func(_ context.Context, in string) (string, error) { return in, nil },
		Scorers:        []experiment.Scorer[string, string]{funcScorer{name: "quality", value: 1.0}},
		AgentName:      "test-agent-name",
		Gate:           true,
		// No GateThresholdsPath and no GateContractYAML.
	})
	if err == nil || !strings.Contains(err.Error(), "requires --thresholds or EVAL_GATE_CONTRACT_YAML") {
		t.Fatalf("--gate with no thresholds source: err = %v, want it to mention the missing source", err)
	}
}

func TestRunGateInlineContractPasses(t *testing.T) {
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "gate-test",
		Backend:        "file",
		OutputDir:      t.TempDir(),
		Cases:          []experiment.Case[string, string]{{Name: "case", Input: "case"}},
		Task:           func(_ context.Context, in string) (string, error) { return in, nil },
		Scorers:        []experiment.Scorer[string, string]{funcScorer{name: "quality", value: 1.0}},
		AgentName:      "test-agent-name",
		Gate:           true,
		// Inline contract via EVAL_GATE_CONTRACT_YAML path (no file). Mean 1.0
		// clears the 0.9 floor, so the gate passes.
		GateContractYAML: `
agents:
  test-agent:
    experiment: gate-test
    agent_name: test-agent-name
    scorers:
      quality:
        min_pass: 0.9
`,
	})
	if err != nil {
		t.Fatalf("--gate with inline contract above floor: unexpected error: %v", err)
	}
}

func TestResolveGateAgentErrors(t *testing.T) {
	noMatch, err := gate.ParseContract([]byte(`
agents:
  pipeline:
    experiment: enricher-eval
    agent_name: pipeline-enricher
    scorers:
      no-errors:
        min_pass: 1.0
`))
	if err != nil {
		t.Fatalf("ParseContract: %v", err)
	}
	if _, _, err := resolveGateAgent(noMatch, "validator-eval", "pipeline-validator"); err == nil {
		t.Error("resolveGateAgent with no matching entry: want error, got nil")
	}

	dupe, err := gate.ParseContract([]byte(`
agents:
  one:
    experiment: enricher-eval
    agent_name: pipeline-enricher
    scorers:
      no-errors:
        min_pass: 1.0
  two:
    experiment: enricher-eval
    agent_name: pipeline-enricher
    scorers:
      no-errors:
        min_pass: 1.0
`))
	if err != nil {
		t.Fatalf("ParseContract: %v", err)
	}
	if _, _, err := resolveGateAgent(dupe, "enricher-eval", "pipeline-enricher"); err == nil {
		t.Error("resolveGateAgent with duplicate matching entries: want error, got nil")
	}
}

func TestResolveGateAgentMatchesExperimentAndAgentName(t *testing.T) {
	contract, err := gate.ParseContract([]byte(`
agents:
  pipeline:
    experiment: enricher-eval
    agent_name: pipeline-enricher
    scorers:
      no-errors:
        min_pass: 1.0
  pipeline-validator:
    experiment: validator-eval
    agent_name: pipeline-validator
    scorers:
      calls-required-tools:
        min_pass: 1.0
`))
	if err != nil {
		t.Fatalf("ParseContract: %v", err)
	}
	agent, th, err := resolveGateAgent(contract, "enricher-eval", "pipeline-enricher")
	if err != nil {
		t.Fatalf("resolveGateAgent: %v", err)
	}
	if agent != "pipeline" {
		t.Fatalf("agent = %q, want pipeline", agent)
	}
	if th.Experiment != "enricher-eval" || th.AgentName != "pipeline-enricher" {
		t.Fatalf("thresholds = {experiment:%q agent_name:%q}, want enricher-eval / pipeline-enricher", th.Experiment, th.AgentName)
	}
}

func TestPerCaseJudgeScorersMissingMetric(t *testing.T) {
	store := &experiment.TraceStore[string]{}
	// evalsFor returns an empty map, so every metric is absent.
	scorers := PerCaseJudgeScorers([]string{"absent"}, store,
		func(*string) map[string]evals.ObservableTraceCallback[string] { return nil })
	if len(scorers) != 1 {
		t.Fatalf("got %d scorers, want 1", len(scorers))
	}
	input := "case-1"
	score, err := scorers[0].Score(t.Context(), experiment.TaskResult[*string, string]{Input: &input})
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	if score.Value != 0 || score.Comment != "no per-case scorer" {
		t.Errorf("missing metric: got value=%v comment=%q, want 0 / %q",
			score.Value, score.Comment, "no per-case scorer")
	}
}

// TestReadFileUnderConfinesToRoot is the passing guard for the path-traversal
// finding: a model-supplied tool path must not escape the testdata sandbox.
func TestReadFileUnderConfinesToRoot(t *testing.T) {
	tmp := t.TempDir()
	filesDir := filepath.Join(tmp, "files")
	if err := os.MkdirAll(filepath.Join(filesDir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filesDir, "inside.txt"), []byte("OK"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Sentinel sits OUTSIDE the files/ sandbox and must be unreachable.
	const sentinel = "MUST-NOT-BE-REACHABLE"
	if err := os.WriteFile(filepath.Join(tmp, "OUTSIDE.txt"), []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}

	// In-root reads succeed.
	if got, err := ReadFileUnder(filesDir, "inside.txt"); err != nil || string(got) != "OK" {
		t.Errorf("ReadFileUnder(inside.txt) = %q, %v; want \"OK\", nil", got, err)
	}

	// Every traversal payload must be denied (error, never the sentinel).
	for _, payload := range []string{
		"../OUTSIDE.txt",
		"subdir/../../OUTSIDE.txt",
		"./../OUTSIDE.txt",
		"/etc/passwd",
	} {
		t.Run(payload, func(t *testing.T) {
			got, err := ReadFileUnder(filesDir, payload)
			if err == nil {
				t.Fatalf("payload %q: want error, got content %q", payload, got)
			}
			if string(got) == sentinel {
				t.Fatalf("payload %q escaped the sandbox and read the OUTSIDE sentinel", payload)
			}
		})
	}
}

// TestReadDirUnderConfinesToRoot guards the ListDirectory/SearchCodebase paths.
func TestReadDirUnderConfinesToRoot(t *testing.T) {
	tmp := t.TempDir()
	filesDir := filepath.Join(tmp, "files")
	if err := os.MkdirAll(filesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filesDir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}

	entries, err := ReadDirUnder(filesDir, "")
	if err != nil || len(entries) != 1 || entries[0].Name() != "a.txt" {
		t.Errorf("ReadDirUnder(root) = %v, %v; want [a.txt], nil", entries, err)
	}

	if _, err := ReadDirUnder(filesDir, "../"); err == nil {
		t.Error("ReadDirUnder(\"../\"): want error, got nil")
	}

	// RootFS walks stay inside the sandbox: fs.ValidPath rejects "..".
	fsys, closeFn, err := RootFS(filesDir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn() //nolint:errcheck
	if _, err := fs.ReadFile(fsys, "../OUTSIDE.txt"); err == nil {
		t.Error("RootFS read of \"../OUTSIDE.txt\": want error, got nil")
	}
}

// TestBaseVariantsFollowSymlinksWithinBase is the regression test for
// fixtures whose testdata/files/ entries are symlinks into a sibling
// directory under the same common ancestor (base). The *Base helpers must
// follow those symlinks while still rejecting paths that escape base.
func TestBaseVariantsFollowSymlinksWithinBase(t *testing.T) {
	// Layout:
	//   base/
	//     sibling/
	//       real.txt   ("SIBLING")
	//       subdir/
	//         nested.txt ("NESTED")
	//     agent/
	//       testdata/
	//         files/
	//           link -> ../../../sibling   (symlink into sibling)
	//     OUTSIDE.txt  ("OUTSIDE")
	//   ESCAPE.txt     ("ESCAPE")  -- outside base entirely
	tmp := t.TempDir()
	base := filepath.Join(tmp, "base")

	siblingDir := filepath.Join(base, "sibling")
	siblingSubDir := filepath.Join(siblingDir, "subdir")
	filesDir := filepath.Join(base, "agent", "testdata", "files")

	for _, d := range []string{siblingSubDir, filesDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(siblingDir, "real.txt"), []byte("SIBLING"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingSubDir, "nested.txt"), []byte("NESTED"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "OUTSIDE.txt"), []byte("OUTSIDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "ESCAPE.txt"), []byte("ESCAPE"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create symlink: files/link -> ../../../sibling
	if err := os.Symlink("../../../sibling", filepath.Join(filesDir, "link")); err != nil {
		t.Fatal(err)
	}

	// ReadFileUnderBase follows the symlink into sibling/.
	got, err := ReadFileUnderBase(base, filesDir, "link/real.txt")
	if err != nil {
		t.Fatalf("ReadFileUnderBase(link/real.txt): %v", err)
	}
	if string(got) != "SIBLING" {
		t.Errorf("ReadFileUnderBase(link/real.txt) = %q, want \"SIBLING\"", got)
	}

	// ReadDirUnderBase lists the symlinked directory.
	entries, err := ReadDirUnderBase(base, filesDir, "link")
	if err != nil {
		t.Fatalf("ReadDirUnderBase(link): %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) == 0 {
		t.Errorf("ReadDirUnderBase(link): got no entries, want [real.txt subdir]")
	}

	// Paths that escape base must be rejected. filesDir is 3 levels below base
	// (agent/testdata/files), so 4 "../" segments escape base entirely and
	// reach tmp/ where ESCAPE.txt lives.
	if _, err := ReadFileUnderBase(base, filesDir, "../../../../ESCAPE.txt"); err == nil {
		t.Error("ReadFileUnderBase(../../../../ESCAPE.txt): want error, got nil")
	}
	if _, err := ReadDirUnderBase(base, filesDir, "../../../../"); err == nil {
		t.Error("ReadDirUnderBase(../../../../): want error, got nil")
	}

	// RootFSBase: walk finds files through the symlink.
	fsys, dirRel, closeFn, err := RootFSBase(base, filesDir)
	if err != nil {
		t.Fatalf("RootFSBase: %v", err)
	}
	defer closeFn() //nolint:errcheck

	var walked []string
	if err := fs.WalkDir(fsys, dirRel, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		walked = append(walked, p)
		return nil
	}); err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	if len(walked) == 0 {
		t.Error("RootFSBase WalkDir: found no files through symlink")
	}
}

// TestRunConcurrencyReachesRunner pins the wiring that carries
// RunConfig.Concurrency into the runner's experiment.Opts: with it in place a
// 3-in-flight run overlaps case execution; dropping the pass-through would
// silently revert every leg to sequential, and a leg whose timeout is sized
// for parallel cases would then time out.
func TestRunConcurrencyReachesRunner(t *testing.T) {
	var inflight, highWater int64
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "concurrency-test",
		Backend:        "file",
		OutputDir:      t.TempDir(),
		Concurrency:    3,
		Cases: []experiment.Case[string, string]{
			{Name: "a", Input: "a"},
			{Name: "b", Input: "b"},
			{Name: "c", Input: "c"},
			{Name: "d", Input: "d"},
			{Name: "e", Input: "e"},
			{Name: "f", Input: "f"},
		},
		Task: func(ctx context.Context, in string) (string, error) {
			n := atomic.AddInt64(&inflight, 1)
			for {
				hw := atomic.LoadInt64(&highWater)
				if n <= hw || atomic.CompareAndSwapInt64(&highWater, hw, n) {
					break
				}
			}
			select {
			case <-ctx.Done():
			case <-time.After(20 * time.Millisecond):
			}
			atomic.AddInt64(&inflight, -1)
			return in, nil
		},
		Scorers: []experiment.Scorer[string, string]{funcScorer{name: "x", value: 1}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := atomic.LoadInt64(&highWater); got < 2 {
		t.Errorf("high-water in-flight = %d, want >= 2 (Concurrency not plumbed to the runner)", got)
	}
	if got := atomic.LoadInt64(&highWater); got > 3 {
		t.Errorf("high-water in-flight = %d, want <= 3 (bound not honored)", got)
	}
}

// TestBindFlagsWorkdirIsOptIn is the honesty guarantee behind [WithWorkdir]:
// evalcli does not own the scratch directories the CLIs create, so it cannot
// honour --workdir on a CLI's behalf. A CLI that never opted in must therefore
// REJECT the flag rather than accept and ignore it, which would send an
// operator to a path nothing was ever written to.
func TestBindFlagsWorkdirIsOptIn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		opts       []Option
		args       []string
		wantReject bool
		want       string
	}{{
		name:       "a CLI that did not opt in rejects the flag",
		args:       []string{"--workdir=/tmp/somewhere"},
		wantReject: true,
	}, {
		name: "an opted-in CLI records the path it was given",
		opts: []Option{WithWorkdir()},
		args: []string{"--workdir=/tmp/somewhere"},
		want: "/tmp/somewhere",
	}, {
		name: "an opted-in CLI defaults to a throwaway directory",
		opts: []Option{WithWorkdir()},
		args: nil,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			fset := flag.NewFlagSet("eval", flag.ContinueOnError)
			fset.SetOutput(io.Discard)
			resolve := bindFlags(fset, tc.opts...)

			err := fset.Parse(tc.args)
			if tc.wantReject {
				if err == nil {
					t.Fatal("parsing --workdir: got no error, want the flag to be undefined so the CLI cannot silently ignore it")
				}
				return
			}
			if err != nil {
				t.Fatalf("parsing %v: %v", tc.args, err)
			}
			if got := resolve("").Workdir; got != tc.want {
				t.Errorf("Workdir: got = %q, want = %q", got, tc.want)
			}
		})
	}
}

// TestBindFlagsCorpusIsOptIn is the same honesty guarantee for [WithCorpus]:
// evalcli does not know how a CLI's cases are built, so it cannot honour
// --corpus on a CLI's behalf. A CLI whose cases are committed must REJECT the
// flag rather than accept it and replay its own fixtures anyway, which would
// report a run against a corpus the operator did not name.
//
// This is the registration half of the flag's contract. The resolution half —
// that --corpus wins over TESTDATA_DIR — is [Flags.Corpus]'s consumer's to
// test, against this seam.
func TestBindFlagsCorpusIsOptIn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		opts       []Option
		args       []string
		wantReject bool
		want       string
	}{{
		name:       "a CLI that did not opt in rejects the flag",
		args:       []string{"--corpus=/tmp/pregenerated"},
		wantReject: true,
	}, {
		name: "an opted-in CLI records the path it was given",
		opts: []Option{WithCorpus()},
		args: []string{"--corpus=/tmp/pregenerated"},
		want: "/tmp/pregenerated",
	}, {
		name: "an opted-in CLI defaults to generating its own corpus",
		opts: []Option{WithCorpus()},
		args: nil,
	}, {
		// The options are independent: opting into one must not register
		// the other, or a CLI would advertise a flag it cannot honour.
		name:       "opting into --workdir alone does not register --corpus",
		opts:       []Option{WithWorkdir()},
		args:       []string{"--corpus=/tmp/pregenerated"},
		wantReject: true,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			fset := flag.NewFlagSet("eval", flag.ContinueOnError)
			fset.SetOutput(io.Discard)
			resolve := bindFlags(fset, tc.opts...)

			err := fset.Parse(tc.args)
			if tc.wantReject {
				if err == nil {
					t.Fatal("parsing --corpus: got no error, want the flag to be undefined so the CLI cannot silently ignore it")
				}
				return
			}
			if err != nil {
				t.Fatalf("parsing %v: %v", tc.args, err)
			}
			if got := resolve("").Corpus; got != tc.want {
				t.Errorf("Corpus: got = %q, want = %q", got, tc.want)
			}
		})
	}
}

// TestWorkRootRefusesAnExistingDirectory is the safety property that lets
// --workdir take an arbitrary operator-supplied path: a run creates its own
// directory or fails, so it can never write into a tree it does not own, and
// can never destroy the previous run's output.
func TestWorkRootRefusesAnExistingDirectory(t *testing.T) {
	existing := t.TempDir()

	_, cleanup, err := Flags{Workdir: existing}.WorkRoot(t.Context())
	if err == nil {
		t.Fatal("WorkRoot on an existing directory: got no error, want a refusal")
	}
	if cleanup == nil {
		t.Error("cleanup is nil on the error path; a caller that defers it unconditionally would panic")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("error %q does not say the directory already exists, so it does not tell the operator what to do", err)
	}
	if _, statErr := os.Stat(existing); statErr != nil {
		t.Errorf("the refused directory was disturbed: %v", statErr)
	}
}

// TestWorkRootCreatesTheNamedPath covers the debugging loop --workdir exists
// for: the operator picks the path up front, the run creates it, and nothing
// removes it afterwards so the output survives to be read.
func TestWorkRootCreatesTheNamedPath(t *testing.T) {
	// A missing parent is created too, so an operator can name a nested path
	// without pre-building it.
	want := filepath.Join(t.TempDir(), "runs", "attempt-1")

	root, cleanup, err := Flags{Workdir: want}.WorkRoot(t.Context())
	if err != nil {
		t.Fatalf("WorkRoot: %v", err)
	}
	if root != want {
		t.Errorf("root: got = %q, want = %q", root, want)
	}
	assertOwnerOnly(t, root)
	cleanup()
	if _, err := os.Stat(root); err != nil {
		t.Errorf("cleanup removed an operator-named workdir, losing the output it exists to preserve: %v", err)
	}
}

// TestWorkRootDefaultsToAThrowawayDirectory keeps the no-flag path honest: a
// run that was not asked to keep anything leaves nothing behind.
func TestWorkRootDefaultsToAThrowawayDirectory(t *testing.T) {
	root, cleanup, err := Flags{}.WorkRoot(t.Context())
	if err != nil {
		t.Fatalf("WorkRoot: %v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("throwaway workdir was not created: %v", err)
	}
	assertOwnerOnly(t, root)
	cleanup()
	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("throwaway workdir survived cleanup: stat err = %v", err)
	}
}

// TestWorkRootMarksTheWorkdirConsumed covers the signal Main uses to catch a
// CLI that registers --workdir and then never resolves it. Without the mark,
// such a CLI would accept an operator's path and quietly write elsewhere,
// which is the failure the opt-in registration exists to prevent.
func TestWorkRootMarksTheWorkdirConsumed(t *testing.T) {
	fset := flag.NewFlagSet("eval", flag.ContinueOnError)
	fset.SetOutput(io.Discard)
	resolve := bindFlags(fset, WithWorkdir())
	if err := fset.Parse([]string{"--workdir=" + filepath.Join(t.TempDir(), "run")}); err != nil {
		t.Fatalf("parsing --workdir: %v", err)
	}

	f := resolve("")
	if f.workdirConsumed.Load() {
		t.Fatal("workdir reported consumed before WorkRoot ran")
	}

	_, cleanup, err := f.WorkRoot(t.Context())
	if err != nil {
		t.Fatalf("WorkRoot: %v", err)
	}
	defer cleanup()

	if !f.workdirConsumed.Load() {
		t.Error("WorkRoot did not mark the workdir consumed, so Main cannot tell an honoured --workdir from an ignored one")
	}
}

// assertOwnerOnly pins the workdir's permission mode. An operator can point
// --workdir at a shared location, and everything underneath is agent-read
// source and remediation output, so a widened mode exposes it to every other
// local user. The mode has regressed to 0755 once already, and no other
// assertion here would notice.
func assertOwnerOnly(t *testing.T, dir string) {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat %q: %v", dir, err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("%q mode = %#o, want 0700 (group/world access exposes the agent's output)", dir, got)
	}
}

// TestCheckWorkdirUsed exercises the guard's decision directly. It lives on
// Flags precisely so it can be reached from here: in mainWithOptions the same
// condition sits behind flag.CommandLine parsing and a clog.Fatal, where no
// test can run it, and it was possible to delete it with every test still
// passing.
func TestCheckWorkdirUsed(t *testing.T) {
	consumed := func(v bool) *atomic.Bool {
		b := &atomic.Bool{}
		b.Store(v)
		return b
	}

	for _, tc := range []struct {
		name    string
		flags   Flags
		wantErr bool
	}{{
		name:    "a registered workdir the CLI never resolved is reported",
		flags:   Flags{Workdir: "/tmp/named", workdirConsumed: consumed(false)},
		wantErr: true,
	}, {
		name:  "a registered workdir the CLI resolved passes",
		flags: Flags{Workdir: "/tmp/named", workdirConsumed: consumed(true)},
	}, {
		name:  "a run with no --workdir has nothing to honour",
		flags: Flags{workdirConsumed: consumed(false)},
	}, {
		name:  "a Flags built outside bindFlags is not tracked and never reported",
		flags: Flags{Workdir: "/tmp/named"},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.flags.checkWorkdirUsed()
			if tc.wantErr {
				if err == nil {
					t.Fatal("got no error, want the unresolved workdir reported")
				}
				// The operator needs to know which path was ignored.
				if !strings.Contains(err.Error(), tc.flags.Workdir) {
					t.Errorf("error %q does not name the workdir %q", err, tc.flags.Workdir)
				}
				return
			}
			if err != nil {
				t.Errorf("got err = %v, want nil", err)
			}
		})
	}
}

// TestBindFlagsBackendFallsBackToEnv pins the precedence an eval CLI depends on
// to run under CI's EVAL_BACKEND without a flag: an explicit --backend wins, an
// absent one takes the environment's value.
func TestBindFlagsBackendFallsBackToEnv(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		env  string
		want string
	}{
		{name: "flag wins over the environment", args: []string{"--backend=file"}, env: "store", want: "file"},
		{name: "environment fills an absent flag", env: "store", want: "store"},
		{name: "neither set leaves the backend empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := flag.NewFlagSet("eval", flag.ContinueOnError)
			fset.SetOutput(io.Discard)
			resolve := bindFlags(fset)
			if err := fset.Parse(tc.args); err != nil {
				t.Fatalf("parsing %v: %v", tc.args, err)
			}
			if got := resolve(tc.env).Backend; got != tc.want {
				t.Errorf("Backend: got = %q, want = %q", got, tc.want)
			}
		})
	}
}

// TestBindFlagsGateFlagsAreOptIn guards the same opt-in property for the gate
// flags, which only [MainWithGate] registers.
func TestBindFlagsGateFlagsAreOptIn(t *testing.T) {
	fset := flag.NewFlagSet("eval", flag.ContinueOnError)
	fset.SetOutput(io.Discard)
	bindFlags(fset)
	if err := fset.Parse([]string{"--gate"}); err == nil {
		t.Error("parsing --gate on a CLI built with Main: got no error, want the flag to be undefined")
	}

	gated := flag.NewFlagSet("eval", flag.ContinueOnError)
	gated.SetOutput(io.Discard)
	resolve := bindFlags(gated, withGateFlags())
	if err := gated.Parse([]string{"--gate", "--thresholds=t.yaml"}); err != nil {
		t.Fatalf("parsing gate flags: %v", err)
	}
	got := resolve("")
	if !got.Gate {
		t.Error("Gate: got = false, want = true")
	}
	if want := "t.yaml"; got.Thresholds != want {
		t.Errorf("Thresholds: got = %q, want = %q", got.Thresholds, want)
	}
}

func TestRepositoryRoot(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".github"), 0o755); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "cmd", "agent", "internal", "testdata")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := RepositoryRoot(nested)
	if err != nil {
		t.Fatalf("RepositoryRoot: %v", err)
	}
	// t.TempDir may hand back a path through a symlinked prefix (/var on
	// darwin), so compare resolved paths.
	wantResolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	gotResolved, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatal(err)
	}
	if gotResolved != wantResolved {
		t.Errorf("RepositoryRoot: got = %q, want = %q", gotResolved, wantResolved)
	}

	if _, err := RepositoryRoot(t.TempDir()); err == nil {
		t.Error("RepositoryRoot with no .github ancestor: got nil error, want failure")
	}
}
