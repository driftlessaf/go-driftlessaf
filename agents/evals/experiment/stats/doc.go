/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package stats computes per-scorer summary statistics for eval runs: the
// mean score plus a bootstrap confidence interval and standard error, so
// results stay reproducible across reruns of an unchanged set of scores.
package stats
