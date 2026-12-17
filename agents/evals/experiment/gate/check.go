/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gate

import (
	"fmt"
	"io"
	"os"
)

// CheckFiles gates one agent's run from files, as the eval-gate command does.
// It reads the threshold contract at contractPath and the eval summary at
// summaryPath, writes the RenderComment markdown to out, and returns
// BlockError's error when the run is blocked. It writes the comment before it
// returns that error, so a blocked run still reports its table.
func CheckFiles(summaryPath, contractPath, agent string, out io.Writer, opts ...CommentOption) error {
	contractData, err := os.ReadFile(contractPath)
	if err != nil {
		return fmt.Errorf("read contract: %w", err)
	}
	contract, err := ParseContract(contractData)
	if err != nil {
		return err
	}
	th, ok := contract.Agent(agent)
	if !ok {
		return fmt.Errorf("agent %q is not under contract in %s", agent, contractPath)
	}

	summaryData, err := os.ReadFile(summaryPath)
	if err != nil {
		return fmt.Errorf("read summary: %w", err)
	}
	summary, err := ParseSummary(summaryData)
	if err != nil {
		return err
	}

	a := Evaluate(agent, th, summary)
	if _, err := fmt.Fprint(out, RenderComment(a, opts...)); err != nil {
		return fmt.Errorf("write comment: %w", err)
	}
	return BlockError(a)
}
