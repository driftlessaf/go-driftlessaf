/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gate_test

import (
	"fmt"
	"strings"

	"chainguard.dev/driftlessaf/agents/evals/experiment/gate"
)

// ExampleEvaluate gates one run: a contracted scorer whose mean falls below its
// min_pass floor blocks, and BlockError reports it.
func ExampleEvaluate() {
	contract, err := gate.ParseContract([]byte(`
agents:
  triage:
    experiment: triage-eval
    agent_name: triage
    scorers:
      quality:
        min_pass: 0.9
`))
	if err != nil {
		fmt.Println("parse:", err)
		return
	}

	th, _ := contract.Agent("triage")
	a := gate.Evaluate("triage", th, gate.Summary{
		Experiment: "triage-eval",
		Means:      map[string]float64{"quality": 0.5},
	})

	fmt.Println("blocked:", a.Blocked, "error:", gate.BlockError(a) != nil)
	// Output: blocked: true error: true
}

// ExampleWithMarker renders a comment under a workflow's own marker, so the
// workflow can find and update the comment it posted before.
func ExampleWithMarker() {
	a := gate.Evaluate("triage", gate.AgentThresholds{
		Scorers: map[string]gate.ScorerThreshold{"quality": {MinPass: 0.9}},
	}, gate.Summary{Means: map[string]float64{"quality": 0.95}})

	comment := gate.RenderComment(a, gate.WithMarker("<!-- nightly-triage-gate -->"))
	first, _, _ := strings.Cut(comment, "\n")
	fmt.Println(first)
	// Output: <!-- nightly-triage-gate -->
}
