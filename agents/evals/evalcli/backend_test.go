/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
)

// recordingRunner is the runner a test backend returns. It runs nothing and
// records that it was asked to.
type recordingRunner struct {
	called *bool
}

func (r recordingRunner) RunExperiment(context.Context, experiment.Opts[string, string]) (experiment.Result, error) {
	*r.called = true
	return emptyResult{}, nil
}

type emptyResult struct{}

func (emptyResult) Permalink() (string, error)                       { return "", nil }
func (emptyResult) SummaryByScorer() map[string]float64              { return nil }
func (emptyResult) StatsByScorer() map[string]experiment.ScorerStats { return nil }

func TestRunSelectsAddedBackend(t *testing.T) {
	var got BackendConfig[string]
	var ran bool
	store := &experiment.TraceStore[string]{}
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "added-backend",
		Backend:        "store",
		OutputDir:      "out-dir",
		Cases:          []experiment.Case[string, string]{{Name: "a", Input: "a"}},
		Task:           func(_ context.Context, in string) (string, error) { return in, nil },
		Output:         func(string) any { return "out" },
		Info:           &RunInfo[string]{Store: store, Model: "agent-model"},
		AppliedEffort:  "low",
		Backends: map[string]Backend[string, string]{
			"store": func(_ context.Context, c BackendConfig[string]) (experiment.Runner[string, string], error) {
				got = c
				return recordingRunner{called: &ran}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !ran {
		t.Fatal("Run did not run the experiment on the added backend's runner")
	}
	if got.OutputDir != "out-dir" {
		t.Errorf("BackendConfig.OutputDir: got = %q, want = %q", got.OutputDir, "out-dir")
	}
	if got.Output == nil || got.Output("x") != "out" {
		t.Error("BackendConfig.Output: want the RunConfig's Output")
	}
	// The backend records the same run as the file sink would, so it gets the
	// run info with the applied effort Run records.
	want := &RunInfo[string]{Store: store, Model: "agent-model", Effort: "low"}
	if diff := cmp.Diff(want, got.Info, cmp.Comparer(func(a, b *experiment.TraceStore[string]) bool { return a == b })); diff != "" {
		t.Errorf("BackendConfig.Info mismatch (-want, +got):\n%s", diff)
	}
}

func TestRunBackendErrorStopsRun(t *testing.T) {
	errBackend := errors.New("no client")
	var ran bool
	err := Run(t.Context(), RunConfig[string, string]{
		Backend: "store",
		Cases:   []experiment.Case[string, string]{{Name: "a", Input: "a"}},
		Task: func(_ context.Context, in string) (string, error) {
			ran = true
			return in, nil
		},
		Backends: map[string]Backend[string, string]{
			"store": func(context.Context, BackendConfig[string]) (experiment.Runner[string, string], error) {
				return nil, errBackend
			},
		},
	})
	if !errors.Is(err, errBackend) {
		t.Errorf("Run: err = %v, want the backend's error", err)
	}
	if ran {
		t.Error("Run ran a case after the backend failed")
	}
}

func TestRunUnknownBackendNamesTheKnownOnes(t *testing.T) {
	noop := func(context.Context, BackendConfig[string]) (experiment.Runner[string, string], error) {
		return nil, errors.New("never called")
	}
	err := Run(t.Context(), RunConfig[string, string]{
		Backend:  "nope",
		Backends: map[string]Backend[string, string]{"zeta": noop, "alpha": noop},
	})
	if err == nil || !strings.Contains(err.Error(), `unknown backend "nope" (want file or alpha or zeta)`) {
		t.Errorf("Run: err = %v, want the unknown-backend error naming file, alpha and zeta", err)
	}
}

// An added backend never replaces the built-in file sink.
func TestRunFileBackendIgnoresFileKey(t *testing.T) {
	dir := t.TempDir()
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "file-key",
		Backend:        "file",
		OutputDir:      dir,
		Cases:          []experiment.Case[string, string]{{Name: "a", Input: "a"}},
		Task:           func(_ context.Context, in string) (string, error) { return in, nil },
		Backends: map[string]Backend[string, string]{
			"file": func(context.Context, BackendConfig[string]) (experiment.Runner[string, string], error) {
				return nil, errors.New("the file key was used")
			},
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if paths, _ := filepath.Glob(filepath.Join(dir, "eval-results-*.json")); len(paths) != 1 {
		t.Errorf("want one file summary, got %v", paths)
	}
}

func TestRunModelValidatorRefusesJudgeBeforeAnyCase(t *testing.T) {
	errNotAllowed := errors.New("not in the catalog")
	var ran bool
	var checked string
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "refused",
		OutputDir:      t.TempDir(),
		Cases:          []experiment.Case[string, string]{{Name: "a", Input: "a"}},
		Task: func(_ context.Context, in string) (string, error) {
			ran = true
			return in, nil
		},
		Info: &RunInfo[string]{JudgeModel: "unknown-judge", Model: "agent-model"},
		ModelValidator: func(m string) error {
			checked = m
			return errNotAllowed
		},
	})
	if !errors.Is(err, errNotAllowed) {
		t.Fatalf("Run: err = %v, want the validator's error", err)
	}
	if !strings.Contains(err.Error(), `judge model "unknown-judge"`) {
		t.Errorf("Run: err = %v, want it to name the judge model", err)
	}
	if checked != "unknown-judge" {
		t.Errorf("ModelValidator checked %q, want the judge model %q", checked, "unknown-judge")
	}
	if ran {
		t.Error("Run ran a case with a refused judge model")
	}
}

func TestRunModelValidatorAdmitsJudge(t *testing.T) {
	var ran bool
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "admitted",
		OutputDir:      t.TempDir(),
		Cases:          []experiment.Case[string, string]{{Name: "a", Input: "a"}},
		Task: func(_ context.Context, in string) (string, error) {
			ran = true
			return in, nil
		},
		Info:           &RunInfo[string]{JudgeModel: "known-judge"},
		ModelValidator: func(string) error { return nil },
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !ran {
		t.Error("Run did not run the case with an admitted judge model")
	}
}

func TestRunModelValidatorSkipsEmptyJudge(t *testing.T) {
	var ran, checked bool
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "no-judge",
		OutputDir:      t.TempDir(),
		Cases:          []experiment.Case[string, string]{{Name: "a", Input: "a"}},
		Task: func(_ context.Context, in string) (string, error) {
			ran = true
			return in, nil
		},
		Info: &RunInfo[string]{Model: "agent-model"},
		ModelValidator: func(string) error {
			checked = true
			return errors.New("not in the catalog")
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if checked {
		t.Error("ModelValidator was called for a run with no judge model")
	}
	if !ran {
		t.Error("Run did not run the case of a run with no judge model")
	}
}

func TestRunPassesResolveRouteToFileSink(t *testing.T) {
	dir := t.TempDir()
	var asked string
	err := Run(t.Context(), RunConfig[string, string]{
		ExperimentName: "route",
		OutputDir:      dir,
		Cases:          []experiment.Case[string, string]{{Name: "a", Input: "a"}},
		Task:           func(_ context.Context, in string) (string, error) { return in, nil },
		Info:           &RunInfo[string]{Model: "agent-model"},
		ResolveRoute: func(model string) (filesink.Route, bool) {
			asked = model
			return filesink.Route{Provider: "vertex", Region: "us-east5", ProviderModelID: "provider-id"}, true
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if asked != "agent-model" {
		t.Errorf("ResolveRoute asked for %q, want the agent model %q", asked, "agent-model")
	}
	paths, err := filepath.Glob(filepath.Join(dir, "eval-results-*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("want one summary, got %v (err %v)", paths, err)
	}
	rec, ok, err := filesink.ReadRunRecord(paths[0])
	if err != nil || !ok {
		t.Fatalf("ReadRunRecord: ok = %v, err = %v", ok, err)
	}
	if rec.Provider != "vertex" || rec.Region != "us-east5" || rec.ProviderModelID != "provider-id" {
		t.Errorf("run record route: got = %+v, want the resolver's route", rec)
	}
}
