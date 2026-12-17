/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Command eval-gate gates one agent's eval run against its threshold
// contract. It:
//
//  1. reads the eval summary JSON a file-backed eval run writes (shape:
//     {experiment, timestamp, cases[], means{scorer:mean}, comments{}}),
//  2. loads the per-agent threshold contract (see the gate package),
//  3. prints a markdown means table (scorer | mean | min_pass | gate) to
//     stdout, for a workflow to post as a sticky pull request comment, and
//  4. exits non-zero when a contracted scorer's mean is below its min_pass
//     floor, it scored fewer cases than its min_cases, or it has no score.
//     Uncontracted scorers are reported but do not gate.
//
// This is an absolute single-run threshold gate. One eval run over a
// nondeterministic agent is noisy, so set thresholds with margin.
//
// Usage:
//
//	eval-gate --from-file eval-results.json --thresholds eval-thresholds.yaml --agent reviewer
package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/chainguard-dev/clog"

	"chainguard.dev/driftlessaf/agents/evals/experiment/gate"
)

func main() {
	var (
		fromFile   = flag.String("from-file", "", "path to the eval summary JSON (required)")
		thresholds = flag.String("thresholds", ".github/eval-thresholds.yaml", "path to the threshold contract YAML")
		agent      = flag.String("agent", "", "contracted agent key to gate (required)")
		marker     = flag.String("comment-marker", gate.CommentMarker, "first line of the comment, which a workflow searches for to update its sticky comment; empty writes none")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *fromFile, *thresholds, *agent, *marker, os.Stdout); err != nil {
		clog.FatalContextf(ctx, "%v", err)
	}
}

func run(ctx context.Context, fromFile, thresholdsPath, agent, marker string, out io.Writer) error {
	if fromFile == "" || agent == "" {
		return errors.New("--from-file and --agent are required")
	}
	if err := gate.CheckFiles(fromFile, thresholdsPath, agent, out, gate.WithMarker(marker)); err != nil {
		return err
	}
	clog.InfoContextf(ctx, "agent %q: all contracted scorers met their min_pass floor", agent)
	return nil
}
