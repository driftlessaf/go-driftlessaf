/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package quality is the model-quality eval suite for the LLM judge in
// chainguard.dev/driftlessaf/agents/judge. Its cases cover the three judgment
// modes (golden, benchmark and standalone), each with the score band a sound
// judge returns and a golden Judgement for an optional meta-judge.
//
// [New] returns the cases, task and scorers for an [evalcli.RunConfig]. The
// eval-judge command (agents/judge/cmd/eval-judge) runs the suite on the file
// sink. A program that records results elsewhere builds the same suite and
// adds its own backend to the run.
package quality
