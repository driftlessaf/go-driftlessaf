/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package evalcli holds the boilerplate every eval CLI shares: flag parsing,
// the signal-cancelled main wrapper, backend/runner selection, the per-case
// judge-scorer pattern, and result logging. A CLI supplies only the
// agent-specific parts — agent construction, the dataset, the task, and the
// scorers — and hands the rest to this package.
//
// # Sinks and model checks
//
// The file sink is built in and needs no cloud project: [Run] writes its
// summary under [RunConfig.OutputDir]. A program adds other sinks, such as
// one that sends scores to a results store, through [RunConfig.Backends], and
// --backend or EVAL_BACKEND selects one by name. [RunConfig.ResolveRoute]
// gives the file sink the provider route of the agent under test.
//
// [RunConfig.ModelValidator] lets a program refuse a judge model it does not
// allow before any case runs, such as a model missing from its model catalog.
//
// # Judge construction
//
// [NewVertexJudge] delegates to the Vertex AI judge path and hardcodes the
// "global" region.
//
// [NewRoutedJudge] is the opt-in entry point for applications that own
// explicit router construction. The application declares or looks up the judge
// route, constructs a [metaagent.Router] with explicit provider/project/region
// configuration at startup, and passes the router and a [modelrouter.Selection]
// to this helper. The router is shared across judge calls; this package does
// not construct a fresh router per judgement or introduce hidden global router
// state. Errors from route resolution and adapter binding are propagated
// as-is so callers can use [errors.Is] for routing errors.
//
// [NewRoutedJudge] and [NewJudge] accept a route on the Google Gen AI,
// Anthropic Messages, OpenAI Chat Completions, or OpenAI Responses protocol,
// as [judge.NewRouted] does, and fail construction on any other.
package evalcli
