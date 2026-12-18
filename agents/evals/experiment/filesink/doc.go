/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package filesink implements [experiment.Runner] by writing results to disk.
//
// Each Task invocation runs as usual, scorers grade as usual; per-case scores
// are printed to stdout for live feedback and aggregated into a JSON [Summary]
// written to the configured output directory, with a [RunRecord] of the run's
// time and route next to it. The returned [experiment.Result] permalink is a
// file:// URL pointing at that summary.
//
// The summary carries a [SchemaVersion]. [ReadSummary] reads a summary written
// before the version existed as version 1, and rejects any other version.
//
// The run record names the route the agent under test called only when the
// runner has a [RouteResolver]: this package does not read routing settings
// itself.
//
// Useful for offline iteration and as a runner that needs no infrastructure.
package filesink
