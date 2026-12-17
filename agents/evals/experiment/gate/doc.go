/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package gate evaluates an eval summary against per-agent scorer floors.
//
// A [Contract] maps each agent to its contracted scorers and their min_pass
// floors. [Evaluate] applies one agent's thresholds to a run [Summary] and
// returns an [Assessment]; [RenderComment] renders the means-table comment,
// which also carries each contracted scorer's per-case comment text, and
// [BlockError] turns a blocked assessment into a non-nil error. [CheckFiles]
// runs all three over a summary file and a contract file, as the eval-gate
// command does.
//
// A contract file looks like this. The version key is optional and reads as
// [ContractVersion] when omitted:
//
//	version: 1
//	agents:
//	  reviewer:
//	    experiment: reviewer-eval
//	    min_cases: 3
//	    scorers:
//	      no-errors:
//	        min_pass: 1.0
//	      judge-correctness:
//	        min_pass: 0.8
//
// The rendered comment starts with a hidden marker line, [CommentMarker] by
// default, that a workflow can search for to update its own sticky comment.
// Pass [WithMarker] to use another.
package gate
