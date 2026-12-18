/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package filesink_test

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"chainguard.dev/driftlessaf/agents/evals/experiment"
	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
	"chainguard.dev/driftlessaf/agents/modelrouter"
)

// A summary written before run records existed reads as having none.
func TestReadRunRecordAbsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eval-results-exp-20261120-120000.json")
	if err := os.WriteFile(path, []byte(`{"experiment":"exp","timestamp":"2026-11-20T12:00:00Z","cases":[],"means":{}}`), 0o600); err != nil {
		t.Fatalf("write summary: %v", err)
	}

	got, ok, err := filesink.ReadRunRecord(path)
	if err != nil {
		t.Fatalf("ReadRunRecord: %v", err)
	}
	if ok {
		t.Errorf("ReadRunRecord: got = %+v, want no record", got)
	}
}

func TestReadRunRecordErrors(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, dir string) string
	}{{
		name: "not a summary path",
		setup: func(_ *testing.T, dir string) string {
			return filepath.Join(dir, "report.json")
		},
	}, {
		name: "malformed record",
		setup: func(t *testing.T, dir string) string {
			if err := os.WriteFile(filepath.Join(dir, "eval-run-exp-20261120-120000.json"), []byte("{"), 0o600); err != nil {
				t.Fatalf("write record: %v", err)
			}
			return filepath.Join(dir, "eval-results-exp-20261120-120000.json")
		},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.setup(t, t.TempDir())
			if _, ok, err := filesink.ReadRunRecord(path); err == nil || ok {
				t.Errorf("ReadRunRecord(%q): ok = %t, err = %v; want an error", path, ok, err)
			}
		})
	}
}

// The runner and WriteSummary record the route only through the resolver they
// are given. Without one they record no route, even when the environment
// names one in a convention some other program reads.
func TestRunRecordRouteComesFromResolver(t *testing.T) {
	model := strings.ToLower(rand.Text())
	route := filesink.Route{
		Provider:        modelrouter.ProviderAWSBedrock,
		Region:          strings.ToLower(rand.Text()),
		ProviderModelID: strings.ToLower(rand.Text()),
	}
	resolve := func(m string) (filesink.Route, bool) { return route, m == model }
	withRoute := filesink.RunRecord{Provider: route.Provider, Region: route.Region, ProviderModelID: route.ProviderModelID}

	// Settings a role-based router reads. The sink must not.
	t.Setenv("AGENT_PROVIDER", "bedrock")
	t.Setenv("AGENT_MODEL_REGION", "us-west-2")
	t.Setenv("AGENT_MODEL", model)

	runWith := func(resolve filesink.RouteResolver) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			r := filesink.New[string, string](filesink.Config[string]{OutputDir: dir, Model: model, ResolveRoute: resolve})
			if _, err := r.RunExperiment(t.Context(), experiment.Opts[string, string]{
				ExperimentName: "route",
				Cases:          []experiment.Case[string, string]{{Name: "c1", Input: "x"}},
				Task:           func(_ context.Context, in string) (string, error) { return in, nil },
				Scorers:        []experiment.Scorer[string, string]{stubScorer{name: "ok"}},
			}); err != nil {
				t.Fatalf("RunExperiment: %v", err)
			}
		}
	}
	writeWith := func(opts ...filesink.WriteOption) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			s := filesink.Summary{Experiment: "route", Model: model, Timestamp: time.Now().UTC(), Means: map[string]float64{"ok": 1}}
			if _, err := filesink.WriteSummary(dir, s, opts...); err != nil {
				t.Fatalf("WriteSummary: %v", err)
			}
		}
	}

	tests := []struct {
		name  string
		write func(t *testing.T, dir string)
		want  filesink.RunRecord
	}{{
		name:  "runner with a resolver",
		write: runWith(resolve),
		want:  withRoute,
	}, {
		name:  "runner without a resolver",
		write: runWith(nil),
	}, {
		name:  "WriteSummary with a resolver",
		write: writeWith(filesink.WithRouteResolver(resolve)),
		want:  withRoute,
	}, {
		name:  "WriteSummary without a resolver",
		write: writeWith(),
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.write(t, dir)
			summaries, err := filepath.Glob(filepath.Join(dir, "eval-results-*.json"))
			if err != nil || len(summaries) != 1 {
				t.Fatalf("summaries in %s: got = %v (err %v), want exactly one", dir, summaries, err)
			}
			got, ok, err := filesink.ReadRunRecord(summaries[0])
			if err != nil || !ok {
				t.Fatalf("ReadRunRecord: ok = %t, err = %v; want a record", ok, err)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.IgnoreFields(filesink.RunRecord{}, "StartTime", "EndTime")); diff != "" {
				t.Errorf("run record route mismatch (-want, +got):\n%s", diff)
			}
		})
	}
}
