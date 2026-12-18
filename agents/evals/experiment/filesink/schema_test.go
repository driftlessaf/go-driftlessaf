/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package filesink_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/evals/experiment/filesink"
)

// WriteSummary stamps the version it writes, whatever the caller set.
func TestWriteSummarySchemaVersion(t *testing.T) {
	for _, set := range []int{0, filesink.SchemaVersion, filesink.SchemaVersion + 1} {
		path, err := filesink.WriteSummary(t.TempDir(), filesink.Summary{
			SchemaVersion: set,
			Experiment:    "exp",
			Timestamp:     time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
			Means:         map[string]float64{"ok": 1},
		})
		if err != nil {
			t.Fatalf("WriteSummary: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read summary: %v", err)
		}
		var raw struct {
			SchemaVersion *int `json:"schema_version"`
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatalf("unmarshal summary: %v", err)
		}
		if raw.SchemaVersion == nil || *raw.SchemaVersion != filesink.SchemaVersion {
			t.Errorf("caller set %d: schema_version: got = %v, want = %d", set, raw.SchemaVersion, filesink.SchemaVersion)
		}
	}
}

func TestReadSummarySchemaVersion(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    int
		wantErr string
	}{{
		name: "a summary written before the version existed reads as version 1",
		want: 1,
	}, {
		name:    "an explicit zero reads as version 1",
		version: `"schema_version": 0,`,
		want:    1,
	}, {
		name:    "version 1",
		version: `"schema_version": 1,`,
		want:    1,
	}, {
		name:    "a newer version is rejected",
		version: `"schema_version": 2,`,
		wantErr: "has schema version 2, want 1",
	}, {
		name:    "a negative version is rejected",
		version: `"schema_version": -1,`,
		wantErr: "has schema version -1, want 1",
	}, {
		name:    "a version that is not a number is rejected",
		version: `"schema_version": "1",`,
		wantErr: "parse summary",
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "eval-results-exp-20261208-120000.json")
			doc := `{` + tc.version + `"experiment":"exp","timestamp":"2026-12-08T12:00:00Z","cases":[{"name":"c1","scores":{"ok":1}}],"means":{"ok":1}}`
			if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
				t.Fatalf("write summary: %v", err)
			}

			got, err := filesink.ReadSummary(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ReadSummary: got err = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadSummary: %v", err)
			}
			if got.SchemaVersion != tc.want {
				t.Errorf("SchemaVersion: got = %d, want = %d", got.SchemaVersion, tc.want)
			}
			if got.Means["ok"] != 1 || len(got.Cases) != 1 {
				t.Errorf("ReadSummary: got = %+v, want the summary's means and cases", got)
			}
		})
	}
}

// A summary that WriteSummary wrote reads back with the version it wrote.
func TestSummaryRoundTripsSchemaVersion(t *testing.T) {
	path, err := filesink.WriteSummary(t.TempDir(), filesink.Summary{
		Experiment: "exp",
		Timestamp:  time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
		Means:      map[string]float64{"ok": 1},
	})
	if err != nil {
		t.Fatalf("WriteSummary: %v", err)
	}
	got, err := filesink.ReadSummary(path)
	if err != nil {
		t.Fatalf("ReadSummary: %v", err)
	}
	if got.SchemaVersion != filesink.SchemaVersion {
		t.Errorf("SchemaVersion: got = %d, want = %d", got.SchemaVersion, filesink.SchemaVersion)
	}
}
