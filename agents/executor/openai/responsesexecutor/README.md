# Native Responses executor

This executor runs the `openai-responses` protocol selected by the model router.
It receives a configured `responses.ResponseService`; it doesn't discover
credentials, select a provider, or infer a protocol from the model name.

```text
Resolved route → typed Responses binding → native streaming conversation
                                              │
                      completed function calls ↓
                          client tools → result validators → final result
                              │
                              └─ function_call_output + native reasoning
                                 in the next request
```

Requests use `store: false` and replay native input/output items instead of
`previous_response_id`. Encrypted reasoning content is preserved on the wire
but removed from opt-in trace payloads. Streaming text and argument deltas are
consumed through the SDK; only a completed response can dispatch tools. An
interrupted stream can't execute a partial function call. In background mode
the executor polls for the completed response instead of streaming.

The executor uses the shared terminal-submission gate. Ordinary tools finish
before terminal validators run, including when the terminal call appears first
in a parallel batch. Only an accepted, validated submission commits a result.

## Limits and recovery

- The defaults are 200 turns, 32,768 output tokens per request, and 10 concurrent
  tools. Set concurrency to 1 when tool handlers share unsynchronized state.
- Requests inherit the execution deadline by default. Set `RequestTimeout` to
  bound each HTTP call (one stream, or one background create or poll), or
  `ExecutionTimeout` to change the 30-minute conversation deadline. Neither setting extends a shorter
  caller deadline. Negative durations are rejected. These are total, not idle, timeouts.
  For routed agents, use `metaagent.Config.ResponsesRequestTimeout` and
  `ResponsesExecutionTimeout`; other routed protocols reject these settings.
- Requests and individual tool results are limited to 8 MiB. Streams are limited
  to 16 MiB and 32,768 events; completed payloads are limited to 8 MiB.
- A completed response can contain at most 128 function calls. Repeated call IDs
  and unsupported output item types fail closed before dispatch.
- Only `response.completed` is executed. Unknown incremental stream event types
  are consumed and logged at warn level, once per type and at most 8 types per
  stream. A stream that ends without `response.completed` fails.
- Requests set `tool_choice` to `required`, because only function calls
  advance the conversation. Models that the `agents/model` registry marks
  `AutomaticToolChoiceOnly` keep the provider default, `auto`. A turn without a
  function call gets a user message that asks the model to continue with the
  tools.
- Three consecutive turns without usable tool work or an accepted submission
  end the execution. This bounds correction of invalid JSON, invalid terminal
  payloads, unknown tools, and refusals.
- HTTP 429, 500, 502, 503, and 504 responses can retry twice before a stream
  starts, or for a background create call. Partial streams don't retry:
  completion and usage may be unknown. The SDK's
  own retries are disabled. Error diagnostics omit raw provider bodies, messages,
  URLs, and headers. Before streaming starts, HTTP failures retain allowlisted
  error codes and request IDs with a canonical UUID or `req_` plus 32 hexadecimal
  digits. Unknown codes and other ID formats are omitted. A recognized access
  denial suggests checking IAM, model access, and retention eligibility; it does
  not identify which check failed. Use the request ID for provider-side support.
- Terminal `response.failed`, `response.incomplete`, and `error` events retain
  their event type, allowlisted error code or incomplete reason, and validated
  request and response IDs. Response IDs must be canonical UUIDs or `resp_`
  followed by 32, 48, or 64 hexadecimal digits. Unknown codes, reasons, and ID
  formats are omitted. These diagnostics appear in execution and turn errors,
  but never include provider messages or partial output. Even a terminal
  `rate_limit_exceeded` or `server_error` event doesn't retry. Usage may be
  unavailable when the stream fails.
- With `Config.LogProviderErrors` set (off by default), the provider's code,
  type, param and message for `response.failed` and `error` events are logged
  at WARN on the caller's logger, each bounded to 512 bytes with control
  characters replaced. Provider text can echo request content, so set it only
  where the logs may hold that. It never reaches the returned error or the
  trace.
- A request refused as `context_length_exceeded`, on an HTTP 400 or on the
  stream, matches `errors.Is(err, executor.ErrInputTooLarge)`: resending the
  same conversation fails the same way.

Choose timeout budgets before comparing models, allowing for reasoning and the
configured output-token limit. Deadline expiration remains an execution error,
not a quality score or a reason to replay a potentially billable partial stream.
The 8 MiB request cap includes the entire replayed conversation and encrypted
reasoning. Exceeding it is also a non-retryable execution-limit failure.

Every reasoning effort level is sent unchanged; the executor does not clamp
xhigh or max. Routed construction rejects a level that the route doesn't
declare, so declare only the levels the provider accepts for that model. A
recognized provider-reported level that differs from the request fails the
execution.
Explicit thinking budgets, sampling controls, explicit prompt-cache boundaries,
hosted tools, and configurable refusal nudges aren't advertised.

## Service tiers and background mode

`ServiceTier` is sent as `service_tier` on every request. Three settings build
on it:

- `ServiceTier` set to flex sends the request on Flex processing.
  `FlexStandardFallback` (flex only) resends a request once at the default tier
  when Flex answers 429 Resource Unavailable after the retries. The resend gets
  no retries, since it bills at the standard rate. Other errors never fall back.
- `BackgroundWindow` (`2h` or `8h`) sends each request with `background: true`
  and that completion window, on the default tier, then polls it instead of
  streaming. It can't combine with another tier, `SuspendTool`, or
  `SuspendOnSubmit`. Set `ExecutionTimeout` above the window times the turns.
- `BackgroundPollInterval` is the wait between polls, 15 seconds by default.
  A failed poll that may be transient (429, 5xx, a transport or decoding
  failure, or the per-call timeout) is followed by the next poll, up to 10
  failures in a row. Once the create call returns an ID, a failure never
  creates a new response, since that would bill the request twice: a poll
  failure that ends the run is returned as a final error. The executor
  cancels a response it abandons, on a best-effort basis with a 10-second
  limit, so a failed cancel only logs a warning.

Each turn's trace records the service tier the response reports, not the one
requested, and background turns record `background_2h` or `background_8h` as
the inference mode.

## Suspend and resume

`Config.SuspendTool` adds a held-out tool. Like the terminal tool, it runs
only after the turn's other calls finish. A call to it ends `Execute` with a
`*checkpoint.Suspension`. Its `ProviderState` holds every replayed input item
exactly as it was encoded on the wire, encrypted reasoning included, plus the
paused turn's other tool outputs. `Resumer.Resume` and
`ResultResumer.ResumeWithResults` replay those bytes unchanged and add the
answer as the paused call's `function_call_output`.

- A resume fails with `checkpoint.ErrConfigDrift` when the provider, model,
  instructions, tools, output limit, effort, tool choice or `SuspendOnSubmit`
  differ. Resource labels, timeouts and `MaxTurns` aren't compared.
- The envelope carries what is left of the run's own turn budget. A resume
  runs at most `min(RemainingTurns, MaxTurns)` turns.
- Each resume gets a fresh `ExecutionTimeout`.
- Only the turn's first suspend call pauses the run. Later ones get an error
  result.
- `SuspendOnSubmit` pauses on the first accepted submission and returns it with
  a `checkpoint.ReasonSubmitted` suspension. A second submission in the same
  turn gets an error result, and a suspend call in that turn is answered
  `not_asked`.
- The replayed input still counts toward the 8 MiB request cap, so a long
  conversation that parks repeatedly can still reach the cap.

## Observability and validation

Turn traces include the route's provider, logical model, protocol, provider model
ID, input/output tokens, cache-read tokens, cache-write tokens (as
`cache_creation_tokens`), and reasoning tokens. Reasoning is already included in
output tokens; cache reads and cache writes are already included in input
tokens. Don't add any of these subsets again when calculating totals. The nullable
`turns.reasoning_tokens` schema addition must be deployed before the first
Responses run. A recorder that rejects unknown fields can reject the entire
trace row if its table still uses the older schema. Verify the deployed table
schema before collecting evaluation results. The agent trace cost view
(`agents/agenttrace/cost-view`) prices the GPT models it lists.

The HTTP/SSE fixture tests exercise the actual SDK decoder, native continuation,
reasoning-state replay, parallel terminal ordering, schema rejection, malformed
JSON recovery, cancellation, attribution, and error redaction. They don't prove
that an AWS account is entitled to a model or that live retention settings are
acceptable. The protected evaluation workflow must check those prerequisites
before inference.
