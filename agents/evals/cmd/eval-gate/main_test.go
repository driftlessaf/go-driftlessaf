/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/evals/experiment/gate"
)

// writeFile writes content to a fresh file under t.TempDir and returns its path.
func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

const runContract = `
agents:
  reviewer:
    experiment: reviewer-eval
    scorers:
      no-errors:
        min_pass: 1.0
      judge-diagnostic-correctness:
        min_pass: 0.80
`

func TestRunWritesTableAndPasses(t *testing.T) {
	contractPath := writeFile(t, "eval-thresholds.yaml", runContract)
	summaryPath := writeFile(t, "summary.json",
		`{"experiment":"reviewer-eval","timestamp":"2026-06-01T00:00:00Z","cases":[],"means":{"no-errors":1.0,"judge-diagnostic-correctness":0.90}}`)

	var buf bytes.Buffer
	if err := run(t.Context(), summaryPath, contractPath, "reviewer", gate.CommentMarker, &buf); err != nil {
		t.Fatalf("run: unexpected error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, gate.CommentMarker) {
		t.Errorf("output missing comment marker:\n%s", out)
	}
	if !strings.Contains(out, "| Scorer | mean | min_pass | gate |") {
		t.Errorf("output missing means table header:\n%s", out)
	}
	if !strings.Contains(out, "judge-diagnostic-correctness") {
		t.Errorf("output missing scorer row:\n%s", out)
	}
}

func TestRunBlocksOnSubThresholdScorer(t *testing.T) {
	contractPath := writeFile(t, "eval-thresholds.yaml", runContract)
	summaryPath := writeFile(t, "summary.json",
		`{"experiment":"reviewer-eval","timestamp":"2026-06-01T00:00:00Z","cases":[],"means":{"no-errors":1.0,"judge-diagnostic-correctness":0.50}}`)

	var buf bytes.Buffer
	err := run(t.Context(), summaryPath, contractPath, "reviewer", gate.CommentMarker, &buf)
	if err == nil {
		t.Fatalf("run: expected gate error, got nil")
	}
	if !strings.Contains(err.Error(), "judge-diagnostic-correctness") {
		t.Errorf("error missing failing scorer: %v", err)
	}
	// The table is still written even when the gate blocks.
	if !strings.Contains(buf.String(), "Merge blocked") {
		t.Errorf("output missing blocked headline:\n%s", buf.String())
	}
}

func TestRunRequiresArgs(t *testing.T) {
	var buf bytes.Buffer
	if err := run(t.Context(), "", "x.yaml", "", gate.CommentMarker, &buf); err == nil {
		t.Errorf("run: got err = nil, want non-nil error for empty --from-file and --agent")
	}
}

func TestRunCommentMarker(t *testing.T) {
	contractPath := writeFile(t, "eval-thresholds.yaml", runContract)
	summaryPath := writeFile(t, "summary.json", `{"means":{"no-errors":1.0,"judge-diagnostic-correctness":0.90}}`)

	var buf bytes.Buffer
	if err := run(t.Context(), summaryPath, contractPath, "reviewer", "<!-- nightly-gate -->", &buf); err != nil {
		t.Fatalf("run: unexpected error: %v", err)
	}
	if first, _, _ := strings.Cut(buf.String(), "\n"); first != "<!-- nightly-gate -->" {
		t.Errorf("first line: got = %q, want = %q", first, "<!-- nightly-gate -->")
	}
	if strings.Contains(buf.String(), gate.CommentMarker) {
		t.Errorf("output kept the default marker:\n%s", buf.String())
	}
}
