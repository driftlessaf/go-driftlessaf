/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment_test

import (
	"os/exec"
	"strings"
	"testing"
)

// reportPackages are the experiment packages that a program which must not
// call models, such as a tool that only gates or reports on eval results,
// imports to score evals and render their report.
var reportPackages = []string{".", "./compare", "./filesink", "./gate", "./stats"}

// claudeCallers are the packages that the NoRefusal scorer links. It lives in
// package refusal so that the report packages link neither.
var claudeCallers = []string{
	"chainguard.dev/driftlessaf/agents/executor/claudeexecutor",
	"github.com/anthropics/anthropic-sdk-go",
}

func TestReportPackagesLinkNoClaudeExecutor(t *testing.T) {
	t.Parallel()

	// Only a missing toolchain skips. go test has just built this package, so
	// its module graph resolves, and any other go list failure would leave
	// the guard silently off.
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("go toolchain not on PATH: %v", err)
	}
	args := append([]string{"list", "-f", "{{.ImportPath}}{{range .Deps}} {{.}}{{end}}"}, reportPackages...)
	out, err := exec.Command(gobin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v: %s", err, out)
	}
	listed := 0
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		listed++
		for _, dep := range fields[1:] {
			for _, caller := range claudeCallers {
				if dep == caller || strings.HasPrefix(dep, caller+"/") {
					t.Errorf("%s links %s, under %s: the report packages must not link the Claude executor or the Anthropic SDK", fields[0], dep, caller)
				}
			}
		}
	}
	if listed != len(reportPackages) {
		t.Errorf("go list: got = %d packages, want = %d: %s", listed, len(reportPackages), out)
	}
}
