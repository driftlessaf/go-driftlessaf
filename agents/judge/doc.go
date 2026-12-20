/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package judge provides LLM-based evaluation of model outputs using structured rubrics.
//
// This package implements model-based grading as described in the Anthropic eval cookbook,
// allowing AI models to judge other AI model outputs using structured rubrics.
//
// # Overview
//
// The judge package provides:
//   - A common Interface for different LLM judge implementations
//   - Explicit route-aware construction for Google Gen AI, Anthropic Messages,
//     OpenAI Chat Completions, and OpenAI Responses providers
//   - Legacy Vertex AI construction for Claude and Google Gemini models
//   - Single-criterion evaluation for clarity and simplicity
//   - Integration with the evals package for test harness usage
//
// # Usage
//
// Basic usage with the evals package:
//
//	// Create a judge instance (automatically selects implementation based on model name)
//	judgeInstance, err := judge.NewVertex(ctx, projectID, region, model)
//	if err != nil {
//		return err
//	}
//
//	// Create eval callbacks for different criteria
//	evals := map[string]evals.ObservableTraceCallback[*judge.Judgement]{
//	    "accuracy": judge.NewGoldenEval[*judge.Judgement](
//	        judgeInstance,
//	        "factual accuracy - response should be correct",
//	        goldenAnswer,
//	    ),
//	    "completeness": judge.NewGoldenEval[*judge.Judgement](
//	        judgeInstance,
//	        "completeness - response should address all aspects",
//	        goldenAnswer,
//	    ),
//	}
//
// # Scoring
//
// Judges score responses on a scale of 0.0 to 1.0, with 1.0 being perfect.
// Each criterion is evaluated independently, allowing for fine-grained
// analysis of different aspects of the response.
//
// # Integration
//
// The NewGoldenEval function creates an evals.ObservableTraceCallback that:
//  1. Extracts the response from trace.Result as formatted JSON
//  2. Sends it to the judge along with reference answer and criterion
//  3. Grades the trace with the judgment score and reasoning via the Observer
//  4. Logs any suggestions returned by the judge
//
// # OpenAI Routes
//
// A judge on an OpenAI Chat Completions or OpenAI Responses route runs each
// judgment mode on a [metaagent.NewRouted] agent, so it sends the service
// tier and other request settings the route's adapter sets. The agent
// returns each judgement as the arguments of a submit_result tool call, so
// the route must serve tool calling and terminal submission. The agent holds
// each submission to the Judgement schema and to the ValidScore and CheckMode
// rules, and asks the model to resubmit when one fails. A judgement that
// still fails after three turns returns an error.
//
// # Thread Safety
//
// All judge implementations (Claude, Google, and OpenAI) are stateless and safe for concurrent use.
// The eval callback functions are also thread-safe and can be used concurrently.
//
// # Quality Evals
//
// The judge's live model-quality suite (golden, benchmark, and standalone
// cases that grade the judge's own Judgements against expected score bands
// and a meta-judge) is package chainguard.dev/driftlessaf/agents/judge/quality,
// run by the eval-judge command (agents/judge/cmd/eval-judge) — not as tests
// in this package. The withauth tests in this package cover constructor and
// auth plumbing only.
package judge
