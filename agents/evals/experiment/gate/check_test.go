/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile: got = %v, want = nil", err)
		}
		return p
	}
	contract := write("eval-thresholds.yaml", sampleContract)
	passing := write("pass.json", `{"experiment":"reviewer-eval","means":{"no-errors":1.0,"judge-diagnostic-correctness":0.85}}`)
	failing := write("fail.json", `{"experiment":"reviewer-eval","means":{"no-errors":1.0,"judge-diagnostic-correctness":0.5}}`)
	noMeans := write("empty.json", `{"experiment":"reviewer-eval","means":{}}`)
	missing := filepath.Join(dir, "missing.json")

	for _, tc := range []struct {
		name        string
		summary     string
		contract    string
		agent       string
		wantErr     string
		wantComment string
	}{{
		name:        "pass",
		summary:     passing,
		contract:    contract,
		agent:       "reviewer",
		wantComment: "All contracted scorers met",
	}, {
		// The comment is written even when the gate blocks.
		name:        "blocked",
		summary:     failing,
		contract:    contract,
		agent:       "reviewer",
		wantErr:     `"judge-diagnostic-correctness": mean 0.500 below min_pass 0.800`,
		wantComment: "Merge blocked",
	}, {
		name:     "agent not under contract",
		summary:  passing,
		contract: contract,
		agent:    "other",
		wantErr:  `agent "other" is not under contract`,
	}, {
		name:     "missing contract",
		summary:  passing,
		contract: missing,
		agent:    "reviewer",
		wantErr:  "read contract",
	}, {
		name:     "missing summary",
		summary:  missing,
		contract: contract,
		agent:    "reviewer",
		wantErr:  "read summary",
	}, {
		name:     "summary without means",
		summary:  noMeans,
		contract: contract,
		agent:    "reviewer",
		wantErr:  "eval summary has no scorer means",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := CheckFiles(tc.summary, tc.contract, tc.agent, &out)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("CheckFiles: got = %v, want = nil", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("CheckFiles: got = %v, want an error containing %q", err, tc.wantErr)
			}
			if tc.wantComment == "" {
				if out.Len() != 0 {
					t.Errorf("comment: got = %q, want none before the gate runs", out.String())
				}
				return
			}
			if !strings.HasPrefix(out.String(), CommentMarker+"\n") || !strings.Contains(out.String(), tc.wantComment) {
				t.Errorf("comment: got = %q, want it to start with the marker and contain %q", out.String(), tc.wantComment)
			}
		})
	}
}

func TestCheckFilesPassesCommentOptions(t *testing.T) {
	dir := t.TempDir()
	contract := filepath.Join(dir, "eval-thresholds.yaml")
	summary := filepath.Join(dir, "summary.json")
	if err := os.WriteFile(contract, []byte(sampleContract), 0o600); err != nil {
		t.Fatalf("WriteFile: got = %v, want = nil", err)
	}
	if err := os.WriteFile(summary, []byte(`{"means":{"no-errors":1.0,"judge-diagnostic-correctness":0.9}}`), 0o600); err != nil {
		t.Fatalf("WriteFile: got = %v, want = nil", err)
	}
	var out bytes.Buffer
	if err := CheckFiles(summary, contract, "reviewer", &out, WithMarker("<!-- other -->")); err != nil {
		t.Fatalf("CheckFiles: got = %v, want = nil", err)
	}
	if first, _, _ := strings.Cut(out.String(), "\n"); first != "<!-- other -->" {
		t.Errorf("first line: got = %q, want = %q", first, "<!-- other -->")
	}
}
