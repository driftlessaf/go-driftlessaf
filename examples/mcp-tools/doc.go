/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package mcptools shows an agent that calls the tools of a remote Model
// Context Protocol (MCP) server, and the server it calls.
//
// The server, [NewHandler], serves a small glossary as two MCP tools over the
// Streamable HTTP transport with [mcpserver.NewHTTPHandler]. It admits only
// requests that carry a Bearer token its verifier accepts.
// [StaticTokenVerifier] is a stand-in verifier that accepts one shared token.
//
// The server also offers one event type, term.missing, through the MCP events
// extension. A client polls for it with [mcpevents] to learn which terms
// callers looked up in vain. [NewFollower] does so from a workqueue with
// [mcpeventsreconciler], which keeps its position and recovers from errors.
//
// The agent, [NewAgentWithTarget], answers a [Question] with those tools, on
// the provider and model of the target that [NewTarget] builds from a
// [BackendConfig]: Vertex AI, the Anthropic API, Amazon Bedrock or the OpenAI
// API. [NewAgent] builds the same agent on Vertex AI only.
// [NewCallbacks] points [mcpclient] at the server: it registers only the two
// tools the agent expects, caps the size of their results, and sends the
// token only to that server. [CheckTools] fails unless the server offers both
// tools.
//
// The cmd/server, cmd/agent and cmd/follower programs run the parts. The
// package tests run them together in one process, with no model and no
// network.
package mcptools
