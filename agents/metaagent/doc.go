/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package metaagent provides a generic framework for building AI agents.
//
// The framework is fully generic over three type parameters:
//   - Req: The request type (must implement promptbuilder.Bindable)
//   - Resp: The structured response type returned by the agent
//   - CB: The callbacks type providing tool implementations
//
// This design allows agents to be composed with any combination of tools
// from the toolcall package (worktree tools, finding tools, custom tools).
//
// # Model Support
//
// New is the compatibility constructor. Its model parameter determines which
// executor path is used:
//   - Models starting with "gemini-" use Google's Generative AI SDK (native)
//   - Models starting with "claude-" use the configured legacy Claude backend
//   - Models in "publisher/model" format use Vertex AI's OpenAI-compatible
//     Chat Completions endpoint, except ids whose model.Info sets
//     ExplicitRouteOnly (such as "xai/*"), which New rejects
//
// NewRouted is the recommended constructor for new agents and migrations.
// NewVertexRouter configures declared Vertex routes for one project and region.
// NewRouterWithAdapters registers typed adapters for other providers or custom
// settings in one call. An application constructs a modelrouter.Registry,
// registers typed adapters by provider in the matching protocol registry, and
// selects a provider and logical model. The resolved Plan remains authoritative
// for the exact provider model ID, effective capabilities, and attribution;
// credentials and SDK clients stay captured by adapters outside the Plan.
// NewBedrockOpenAIChatCompletionsAdapter binds Chat Completions to the regional
// Bedrock Runtime endpoint through the shared SigV4 transport. Bare "gpt-*"
// and "ergo-*" logical IDs require an explicit route; New does not infer a
// provider for them.
// NewBedrockRuntimeAnthropicMessagesAdapter binds Anthropic Messages through
// the same Runtime transport. NewBedrockAnthropicMessagesAdapter continues to
// use Mantle; choosing Runtime requires explicitly registering the new adapter.
// Routers and route resolutions are safe for concurrent use when their
// registered adapters are safe for concurrent use.
// System One routes use the same provider/model selection and backend
// registration. Their callers use [RouteResolution.BindSystemOne] to obtain a
// typed question service rather than [NewRouted], which constructs a
// conversational agent. One provider backend can register chat and System One
// adapters, and a route is available only when its provider supplies both the
// selected model and protocol.
//
// # Usage
//
// Define your callback type by composing tool callbacks:
//
//	type MyCallbacks = toolcall.FindingTools[toolcall.WorktreeTools[toolcall.EmptyTools]]
//
// Create the corresponding tool provider:
//
//	tools := toolcall.NewFindingToolsProvider[*Result, toolcall.WorktreeTools[toolcall.EmptyTools]](
//	    toolcall.NewWorktreeToolsProvider[*Result, toolcall.EmptyTools](
//	        toolcall.NewEmptyToolsProvider[*Result](),
//	    ),
//	)
//
// For configuration-driven provider/model switching, construct a [Runtime] once
// at startup from an application catalog and named [Backend] configurations.
// Pass a [Target] to agent factories and use [NewWithTarget]. The runtime shares
// routers by backend and region and reads no provider-selection environment
// variables. Existing applications can continue using explicit Router values.
//
// Construct the router once at application startup. For Vertex AI, pass exact
// application-owned route declarations to NewVertexRouter:
//
//	router, err := metaagent.NewVertexRouter(projectID, region, declarations...)
//	if err != nil {
//	    return err
//	}
//
// Configure the agent and select one declared provider/model pair:
//
//	config := metaagent.Config[*Result, MyCallbacks]{
//	    SystemInstructions: systemPrompt,
//	    UserPrompt:         userPrompt,
//	    Tools:              tools,
//	}
//
//	agent, err := metaagent.NewRouted[*Request, *Result, MyCallbacks](ctx, router, selection, config)
//	result, err := agent.Execute(ctx, request, callbacks)
//
// SystemInstructions takes any promptbuilder.Resolver. A *promptbuilder.ByModel
// carries per-model overlays, and the executor resolves it once against the
// agent's logical model: the selected route's, or the model name passed to New.
//
// The agent uses the submit_result tool to return structured results. The Resp
// type's JSON tags define the schema for the tool's payload.
//
// # Suspend/Resume (ask-a-friend)
//
// Setting Config.SuspendToolName advertises a held-out ask-a-friend tool; when
// the model calls it, Execute returns a *checkpoint.Suspension instead of a
// Resp, and the paused conversation is later continued through the opt-in
// Resumer capability (obtained via AsResumer). The Claude, Gemini and routed
// Responses backends support this; the OpenAI-compatible Chat Completions
// backend rejects a set SuspendToolName at construction until its executor
// grows suspend support. See the suspend
// package for the park/wake orchestration around it.
//
// Setting Config.SuspendOnSubmit (Claude, Gemini and Responses) makes an accepted submission
// suspend the run instead of ending it, so a reviewer can send the work back
// into the same conversation. Execute returns the accepted Resp alongside the
// suspension, whose pending call is the submit call; the ResultResumer
// capability (obtained via AsResultResumer) continues the conversation with
// the review as that call's result, verbatim.
//
// # Continuing past the turn budget
//
// A Claude-backed run that spends its whole MaxTurns returns an
// *executor.MaxTurnsError whose Continuation is the conversation so far. The
// opt-in Continuer capability (obtained via AsContinuer) picks that
// conversation up on an agent built from the same Config with a larger
// MaxTurns, rather than re-running it from the first turn. The larger
// budget counts the whole conversation, so a continued run spends no more
// turns than one run at that budget would.
package metaagent
