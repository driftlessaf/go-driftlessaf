/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package experiment runs an agent over a dataset of cases and scores each
// output.
//
// An experiment is a set of [Case] values, a [TaskFunc] that runs the agent on
// one case input, and the [Scorer] values that grade each output. A [Runner]
// runs the experiment and records the scores in one sink, such as a JSON
// summary on disk or an event per score sent to a broker. Runners call
// [ExecuteCases] to run the cases with bounded concurrency, and return a
// [Result] with each scorer's mean and its [ScorerStats].
//
// The rest of the package is what runners and eval suites share:
//
//   - [LoadYAMLDataset], [LoadGoldenOnlyDataset] and [LoadWorktreeDataset]
//     load cases from a testdata directory. [FixtureIdentity] and
//     [IdentifyCases] give each case a digest of the fixture it ran on.
//   - [PrepareCaseContext] wires one case's context to capture its
//     agenttrace.Trace into a [TraceStore], and [FromCallback] and
//     [FromGradedCallback] turn a trace callback from the evals package into a
//     [Scorer] that reads that store.
//   - [Median] and [MedianWithAgreement] sample a non-deterministic scorer,
//     such as a model judge, several times per case.
//   - [UsageFromTraces] sums the token usage, tool calls and latency of the
//     traces one case recorded.
//   - [WithTraceEmission] also sends each case's trace to a broker as
//     CloudEvents.
//
// The refusal subpackage holds a scorer that links the Claude executor, so this
// package does not.
package experiment
