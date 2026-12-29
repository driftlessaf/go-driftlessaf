/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package claudeexecutor provides a generic executor for Claude-based agents that
// reduces boilerplate while maintaining flexibility for agent-specific logic.
//
// The executor handles the common conversation loop pattern including:
//   - Prompt rendering from templates
//   - Message streaming and accumulation
//   - Tool call execution and response handling
//   - JSON response parsing
//   - Trace management for evaluation
//
// # Basic Usage
//
// Create an executor with a Messages service and prompt template:
//
//	client := anthropic.NewClient(
//	    vertex.WithGoogleAuth(ctx, region, projectID, "https://www.googleapis.com/auth/cloud-platform"),
//	)
//
//	tmpl, _ := template.New("prompt").Parse("Analyze: {{.Input}}")
//
//	exec, err := claudeexecutor.NewWithMessages[*Request, *Response](
//	    client.Messages,
//	    tmpl,
//	    claudeexecutor.WithModel[*Request, *Response]("claude-sonnet-5-5"),
//	    claudeexecutor.WithMaxTokens[*Request, *Response](16000),
//	)
//	if err != nil {
//	    return nil, err
//	}
//
//	// Define tools if needed
//	tools := map[string]claudetool.Metadata[*Response]{
//	    "read_file": {
//	        Definition: anthropic.ToolParam{
//	            Name:        "read_file",
//	            Description: anthropic.String("Read a file"),
//	            InputSchema: anthropic.ToolInputSchemaParam{
//	                Properties: map[string]any{
//	                    "path": map[string]any{
//	                        "type": "string",
//	                        "description": "File path",
//	                    },
//	                },
//	                Required: []string{"path"},
//	            },
//	        },
//	        Handler: func(ctx context.Context, toolUse anthropic.ToolUseBlock, trace *agenttrace.Trace[*Response]) map[string]any {
//	            // Tool implementation
//	            return map[string]any{"content": "file contents"}
//	        },
//	    },
//	}
//
//	// Execute the agent
//	response, err := exec.Execute(ctx, request, tools)
//
// # Options
//
// The executor supports several configuration options:
//   - WithAttribution: Set canonical and compatibility route attribution
//   - WithModel: Override the default model (defaults to claude-sonnet-4-6)
//   - WithRoutedModel: Set separate provider-wire and logical capability model IDs
//   - WithMaxTokens: Set maximum response tokens (defaults to 8192, max 128000)
//   - WithTemperature: Set response temperature (defaults to 0.1)
//   - WithoutTemperature: Omit temperature when an explicit route disallows sampling parameters
//   - WithToolReasoning: Send or leave out the injected tool reasoning parameter
//     (left out by default for models whose provider facts set OmitToolReasoning)
//   - WithSystemInstructions: Provide system-level instructions
//   - WithThinkingSummaries: Ask for summarized adaptive thinking, recorded in
//     trace.Reasoning (on by default for models whose provider facts set
//     OmitToolReasoning)
//   - WithThinking: Enable extended thinking mode with a token budget
//   - WithCacheFirstUserBlock: Also cache the first user message (off by default)
//   - WithCacheTTL: Set the cache breakpoint lifetime to 5 minutes (default) or 1 hour
//   - WithUserPromptSuffix: Render a suffix, per execution for a
//     promptbuilder.SuffixBindable request, as a second block of the initial
//     user message, outside the shared cacheable prefix (off by default)
//   - WithMaxToolCallsBeforeFinalize: Soft-cap the agentic loop (off by default)
//   - WithFinalizeBeforeDeadline: Ask for the result once when the context
//     deadline is near (off by default)
//   - WithMinRequestBudget: End the run between turns when too little time
//     remains before the context deadline for a request (off by default)
//   - WithForceSubmitToolChoice: Force the terminal submit tool via tool_choice (off by default)
//   - WithTruncatedToolCallRetries: Bound the retries when the output-token cap
//     cuts off a tool call (defaults to 1)
//   - WithRefusalNudge: Retry a turn the safety classifier refused with a
//     nudge to continue through a tool call (off by default)
//   - WithRefusalFallback: Retry a refused turn on another model, which then
//     serves the rest of the call (off by default)
//   - WithInputBudget: Keep every request inside the model's context window
//     (off by default; see Input Budget)
//   - WithInputBudgetNoReduction: Reject an over-budget turn at once instead
//     of reducing older tool results first (off by default; see Input Budget)
//   - WithContextBudget: Shorten tool results once a request's estimated
//     prompt passes a token budget (off by default; see Context Budget)
//
// # Prompt Caching
//
// Anthropic prompt caching is enabled by default (disable with
// WithoutCacheControl, or WithoutTailCacheControl to drop only the moving tail
// breakpoint). The executor places cache breakpoints on the static
// request prefix — the last tool definition and the system prompt — and
// advances a moving breakpoint along the conversation tail each turn. The
// tail breakpoint means the accumulated message history (the rendered prompt
// and every prior tool result) is written to the cache once and read at the
// cached-token price on subsequent turns, instead of being re-billed at the
// full input price on every turn of the loop. Two tail markers are retained
// (current and previous) so a turn that appends many blocks — for example
// several parallel tool calls — still resumes from the prior turn's cache
// entry. A request that advertises no tools and has no refusal nudge cannot
// continue past the model's first reply, so it gets no moving tail
// breakpoint, which no later turn would read. The first-user-block marker
// that WithCacheFirstUserBlock or WithUserPromptSuffix places for reuse
// across executions is unaffected. Cache reads and writes are reported per
// turn via the gen_ai.usage.cache_* metrics and on the trace, along with the
// cache TTL.
//
// Breakpoints live for 5 minutes by default, measured from the start of each
// request, so a turn that generates for longer than that finds the cache
// expired and writes the whole prefix again. WithCacheTTL(time.Hour) keeps
// entries alive across such turns at a higher write price (2x the base input
// price instead of 1.25x); every marker the executor places carries it.
//
// The executor logs "Prompt cache did not carry over from the previous turn"
// when a later turn of one run reads much less from the cache than the previous
// turn's cached prefix (more than 1024 tokens and more than 10 percent) and
// writes the cache again. The log does not say why. Expiry, a changed prefix,
// a different serving model, or a provider location that does not keep one
// cache across turns can each cause it. lost_tokens estimates the prefix that
// was not read; it is not a billed amount. Turns where the input budget
// reduced earlier tool results are skipped, as are turns sent with a different
// tool_choice than the previous turn (for example the forced submit tool after
// a text redirect), because a changed tool_choice invalidates the cached
// messages.
//
// WithUserPromptSuffix extends the shared prefix across executions: it splits
// the initial user message into a leading payload block (the rendered prompt,
// carrying a cache breakpoint) and a trailing suffix block, which a
// promptbuilder.SuffixBindable request binds per execution. Because
// cache entries are matched at breakpoint block boundaries, executions that
// share the payload but differ only in the suffix — for example multi-pass
// reviewers examining one changeset through different lenses — read the
// tools + system + payload prefix from a single cache entry instead of each
// re-paying the payload at full input price.
//
// # Input Budget
//
// A provider rejects a request whose input and max_tokens together exceed the
// model's context window, and resending the same conversation fails the same
// way. WithInputBudget(contextWindow) checks each request before the provider
// sees it. Without the option the executor makes no count_tokens call.
//
// A contextWindow of 0 takes the window from the provider-facts registry
// (model.Info.ContextWindow) for the logical model. A positive value
// overrides the registry. NewWithMessages fails when the window is unknown or
// the budget is 0 or less, whatever the order of the options.
//
// The budget is the window, less the request's max_tokens, less 1% of the
// window for drift between count_tokens and the serving count. For a
// 1,000,000-token window and 32,000 max_tokens it is 958,000 tokens.
//
// Before every provider call, after the cache tail advances, the executor
// checks the request in this order:
//
//  1. A local upper bound, the JSON bytes of the count request plus 4,096,
//     is at most the budget: send the request. A text token is never shorter
//     than a byte, so no count call is made. A request with an image or
//     document block, in a message or a tool result, has no local bound: the
//     provider tokenises the decoded media, so the request is always counted.
//  2. Otherwise Messages.CountTokens counts the request with the fields the
//     request sends: model, messages, system, tools, tool_choice and
//     thinking. A transient failure retries like a streamed turn and then
//     requeues. Any other failure returns an error and sends nothing.
//  3. A count over the budget reduces the oldest eligible older tool results
//     until the estimated saving covers the excess, then recounts. A count
//     still over the budget reduces every eligible result and recounts again.
//  4. A count still over the budget returns *InputTooLargeError and makes no
//     provider call.
//
// A turn over the budget makes three count calls at most. With
// WithInputBudgetNoReduction step 3 is skipped: the first count over the
// budget returns *InputTooLargeError with nothing reduced, so the cached
// prefix is never rewritten. See the option's documentation for when failing
// fast costs less than reducing.
//
// An older tool result is one before the last assistant message. A result
// that the model has not read yet is never reduced. A result is eligible
// when its content is text only, it is not an error (IsError, or a top-level
// "error" key in its JSON), it is at least 4,096 bytes, and it is not
// reduced already. Results of the submit tool and the suspend tool are never
// reduced, because they carry the validator findings and the human answer.
//
// Reduction replaces the result in place with a JSON stub. The stub keeps
// tool_use_id, so the tool_use block stays paired. Its fields are
// executor_reduced, tool, tool_use_id, original_bytes, the top-level scalar
// values of the original result (such as paging offsets), findings, the first
// and last 1,024 bytes as head and tail, and a note that tells the model to call the
// tool again. findings keeps every string at any depth beneath an error,
// errors, error_message, findings or summary key, because some results (such
// as a nested log analysis) cost a model call to produce again. Each string
// is cut to 512 bytes and each path to 256 bytes, and the findings JSON is
// at most 2,048 bytes. Reduction invalidates the prompt cache from the first
// reduced block, so the next request writes the cache again.
//
// InputTooLargeError unwraps to executor.ErrInputTooLarge, so a caller can
// match it without importing this package. Its text avoids the phrases that
// classify an error as a stream failure or a turn-limit stop. A turn that
// reduces or rejects logs one clog line and increments the pseudo-tool
// counter input_budget_reduction or input_budget_rejection.
//
// # Context Budget
//
// WithContextBudget is a cost control for providers that price a request by
// its prompt size. It brings each request toward ContextBudget.Tokens by
// shortening tool results, and it never fails a request or calls
// count_tokens.
//
// Before every provider call the executor estimates the request's prompt:
// the provider's count for the previous request, plus that turn's output
// tokens, plus one token per two bytes of the messages appended since. A
// conversation with no answered request yet, such as a resumed one, is not
// compacted until the provider has counted one.
//
// An estimate over the budget starts a compaction, which shortens results
// with the Input Budget stub until the estimate, crediting one token per four
// bytes removed, is at most ContextBudget.LowWaterTokens. Eligibility is the
// Input Budget's, less the results ContextBudget.Protect reports. A
// compaction shortens every eligible result older than the
// ContextBudget.KeepRecentTurns most recent assistant turns before the newest
// one. If the estimate is still over the mark it shortens those turns'
// results too, largest saving first, and stops at the mark. A request the
// eligible results cannot bring under the budget is sent as close to it as
// they allow.
//
// The newest turn's results are never shortened, so a request that delivers
// a result larger than the budget is sent over it once. That request keeps
// its recent turns' results when the new result is all that holds it over
// the mark: the next request shortens the new result instead.
//
// A low-water mark under the budget makes compactions rarer: the prompt has
// to grow by the difference before the next one.
//
// A shortened result is not eligible again, so each compaction rewrites only
// blocks after those the previous one left whole. A compaction also moves the
// two tail cache markers for one request: one onto the block where the
// previous compaction's cache entry ends, which is read, and one onto the
// last block before the first result a later compaction could shorten, which
// is written. The blocks after the second marker are sent uncached on that
// request and written on the next. A compaction logs one clog line,
// increments the pseudo-tool counter context_budget_compaction and calls
// ContextBudget.OnCompact.
//
// ContextBudget.StubOverTokens covers runs whose shortened results alone fill
// the budget. When shortening would leave the estimate over that mark, a
// compaction replaces the results older than the keep window with stubs that
// name the call to repeat and keep the result's top-level scalar fields,
// including results already shortened and results too small to shorten.
// Results ContextBudget.StubExempt reports are shortened instead. So is a
// later result large enough that shortening it gets the request under the
// mark: the older results then keep their shortened copies. A large result
// the model has not read yet is shortened on the next request, so stubs are
// still written when they could bring this one under the budget.
//
// Writing stubs rewrites blocks the previous compaction left in the cache, so
// the request reads only what comes before them. Its two tail markers go onto
// the last block before the first result a later compaction could shorten and
// onto the newest message, and both are written.
//
// # Extended Thinking
//
// Extended thinking allows Claude to show its internal reasoning process before
// responding. When enabled, reasoning blocks are captured in the trace:
//
//	exec, err := claudeexecutor.NewWithMessages[*Request, *Response](
//	    client.Messages,
//	    prompt,
//	    claudeexecutor.WithThinking[*Request, *Response](2048), // 2048 token budget for thinking
//	)
//
// Reasoning blocks are stored in trace.Reasoning as []agenttrace.ReasoningContent,
// where each block contains:
//   - Thinking: the reasoning text
//
// Note: When thinking is enabled, temperature is automatically set to 1.0 as required
// by the Claude API. See: https://docs.claude.com/en/docs/build-with-claude/extended-thinking
//
// # Claude Opus 4.7 Compatibility
//
// Opus 4.7 introduced two breaking changes that the executor handles transparently
// so callers don't need model-aware logic:
//
//   - Sampling parameters (temperature, top_p, top_k) are rejected with a 400.
//     WithTemperature is silently dropped for Opus 4.7 models; a warning is logged
//     once per Execute if the caller explicitly set it.
//   - Extended-thinking budgets are replaced by adaptive thinking. WithThinking(N)
//     is mapped to adaptive thinking for Opus 4.7 (the budget is advisory to the
//     model via adaptive mode). A warning is logged once per Execute noting the
//     mapping. Display is set to "summarized" so reasoning traces remain populated.
//
// See: https://platform.claude.com/docs/en/about-claude/models/whats-new-claude-4-7
//
// # Type Safety
//
// The executor is generic over Request and Response types, ensuring type safety
// throughout the conversation. The trace parameter in tool handlers is properly
// typed with the Response type.
package claudeexecutor
