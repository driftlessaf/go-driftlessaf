/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package compare compares the eval summaries of one suite from two source
// revisions: a baseline, normally the base of a pull request, and a candidate.
//
// Only cases that ran on the same fixture in both revisions, and completed
// in both, are compared. Quality is reported per scorer with the per-case
// difference between the revisions. Usage is summed over the same cases.
package compare
