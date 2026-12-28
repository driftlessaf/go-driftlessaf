/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package githubreconciler

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestMain disables trace export for the tests that run Main. Main still sets
// up a tracer provider, which can probe a metadata server, but where one
// answers, as on a GCE runner, the Cloud Trace exporter it would otherwise
// install exits the test binary when no credentials name a project. An exporter
// named for the run is kept; an empty value, which selectExporters reads as
// unset, is replaced too.
func TestMain(m *testing.M) {
	if os.Getenv("OTEL_TRACES_EXPORTER") == "" {
		if err := os.Setenv("OTEL_TRACES_EXPORTER", "none"); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

// childEnv marks a run of this test binary that TestMainDisablesExportForAnEmptyValue
// started.
const childEnv = "GITHUBRECONCILER_TESTMAIN_CHILD"

// TestMainDisablesExportForAnEmptyValue pins that TestMain selects no exporter
// when the runner sets OTEL_TRACES_EXPORTER to an empty value, not only when it
// is absent: it runs this test binary again with the empty value.
func TestMainDisablesExportForAnEmptyValue(t *testing.T) {
	if os.Getenv(childEnv) == "1" {
		if got := os.Getenv("OTEL_TRACES_EXPORTER"); got != "none" {
			t.Fatalf("OTEL_TRACES_EXPORTER = %q, want %q", got, "none")
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainDisablesExportForAnEmptyValue$", "-test.v")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "OTEL_TRACES_EXPORTER=") && !strings.HasPrefix(kv, childEnv+"=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "OTEL_TRACES_EXPORTER=", childEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: TestMainDisablesExportForAnEmptyValue") {
		t.Fatalf("test binary with an empty OTEL_TRACES_EXPORTER: %v\n%s", err, out)
	}
}
