/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"chainguard.dev/driftlessaf/agents/note"
	"github.com/chainguard-dev/clog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// maxPayloadBytes is the maximum byte length for a payload attribute emitted
// on the root invoke_agent span. Most OTLP ingest endpoints reject ~1 MB+
// batches, so fixer prompts / completions that exceed this get truncated
// with a driftlessaf.payload.truncated=true marker.
const maxPayloadBytes = 64 * 1024

// defaultToolPayloadLimit is the byte cap on each tool payload attribute when
// WithToolPayloadLimit sets none. It is below maxPayloadBytes because a trace
// carries one prompt on its root span but arguments and a result on every
// execute_tool span.
const defaultToolPayloadLimit = 16 * 1024

// Attributes that record a tool payload's original byte length when
// capToolPayload cuts it.
const (
	attrToolArgumentsOriginalBytes = "driftlessaf.tool.arguments.original_bytes"
	attrToolResultOriginalBytes    = "driftlessaf.tool.result.original_bytes"
	attrToolReasoningOriginalBytes = "driftlessaf.tool.reasoning.original_bytes"
)

// Legacy gen_ai.system compatibility values. Executors retain these while
// downstream consumers migrate to canonical gen_ai.provider.name attribution.
const (
	SystemAnthropic    = "anthropic"
	SystemBedrock      = "aws.bedrock"
	SystemBaseten      = "baseten"
	SystemGoogleVertex = "google.vertex"
	SystemOpenAI       = "openai"
)

// StartTraceOption configures trace creation. Options let callers attach
// an agent name (static, for gen_ai.agent.name) and a dynamic name function
// (for driftlessaf.invocation.label — e.g. "autofix: pr:chainguard-dev/mono#38632").
type StartTraceOption func(*traceOptions)

type traceOptions struct {
	agentName string
	nameFn    func(ExecutionContext) string
}

// WithAgentName sets the static gen_ai.agent.name attribute on the root
// invoke_agent span (e.g. "loganalyzer", "judge", "fixer"). Also used as
// the fallback for driftlessaf.invocation.label when no nameFn is set.
func WithAgentName(name string) StartTraceOption {
	return func(o *traceOptions) {
		o.agentName = name
	}
}

// WithNameFn sets a callback that produces the driftlessaf.invocation.label
// attribute — a per-invocation, free-form label (e.g.
// "autofix: pr:chainguard-dev/mono#38632") computed from the
// ExecutionContext. Vendor-neutral; backends that want to use this as the
// primary trace name (Braintrust, Langfuse, etc.) bridge it in user-side
// span processors. When nil or unset, driftlessaf.invocation.label falls
// back to agentName.
func WithNameFn(fn func(ExecutionContext) string) StartTraceOption {
	return func(o *traceOptions) {
		o.nameFn = fn
	}
}

type testInvocationRecordingKey struct{}

// WithTestInvocationRecording opts in to structural test identities after the
// receiving trace recorder's schema has been deployed. It is off by default.
// The OpenAI chat-completion and Claude executors record these identities.
// An empty association from another executor does not mean no test was produced.
func WithTestInvocationRecording(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, testInvocationRecordingKey{}, enabled)
}

// ProducedTestInvocation identifies a test created by a successful run_test
// result on an opted-in OpenAI chat-completion or Claude turn. The ID is seat-scoped,
// not global. Calls to wait_test and kill_test do not create associations.
// This association does not assign the turn's token usage to the test.
type ProducedTestInvocation struct {
	ToolCallID string `json:"tool_call_id"`
	TestID     int    `json:"test_id"`
	Subject    string `json:"subject"`
}

// ReasoningContent represents internal reasoning from an LLM
type ReasoningContent struct {
	Thinking string `json:"thinking"`
}

// ToolCall represents a single tool invocation within a trace
type ToolCall[T any] struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Params map[string]any `json:"params,omitempty"`
	Result any            `json:"result,omitempty"`
	Error  error          `json:"-"` // handled by MarshalJSON
	// Recoverable marks an error-carrying call as a designed correction:
	// the handler rejected the call but returned a corrective hint the model
	// can act on, so the record is retryable rather than terminal — the
	// tool-call-level twin of RecordedTurn.Failed's recovered-error
	// semantics. The error stays on the trace for observability; consumers
	// that gate on tool-call errors (e.g. the no-errors eval scorer) skip
	// recoverable records. Producers may set it only on paths where a run
	// that never recovers cannot complete cleanly (e.g. a rejected terminal
	// submit: the run either lands an accepted submission later or fails
	// with a trace-level error). That restriction is what makes skipping
	// safe, and it is narrower than it looks: it holds for a rejected
	// terminal submit because committing a result IS the accepted submit, so
	// the model cannot submit its way past the rejection. It does not hold
	// for an ordinary work tool, where the executors steer a stuck model to
	// submit a degraded result and the run ends clean having done nothing.
	// Mark a work-tool rejection recoverable and the no-errors scorer stops
	// seeing that run.
	Recoverable bool `json:"recoverable,omitempty"`
	// Terminal marks the call that committed the run's final result: the
	// accepted terminal submit, recorded by at most one call per run. It is
	// not an outcome flag. The call succeeded, but committing a result is no
	// evidence that any work succeeded, because the executors steer a stuck
	// model to submit a degraded result. Consumers that judge whether an
	// agent worked past its tool-call errors (e.g. the no-errors eval
	// scorer) exclude it when counting successful calls.
	Terminal  bool       `json:"terminal,omitempty"`
	StartTime time.Time  `json:"start_time"`
	EndTime   time.Time  `json:"end_time"`
	trace     *Trace[T]  // Parent trace for auto-adding on completion
	mu        sync.Mutex // Protects mutable fields
	ctx       context.Context
	span      oteltrace.Span
}

// LLMTurn represents a single LLM call within a trace.
//
// LLMTurn is not safe for concurrent use: callers own a turn for the duration
// of a single model roundtrip and must not hand it across goroutines. The
// lifecycle methods (RecordTokens, End) read and mutate the accumulated record
// without locking because the contract is single-goroutine-per-turn, mirroring
// ToolCall. RecordProducedTestInvocation is the exception: concurrent tool
// handlers may call it before the turn ends.
type LLMTurn[T any] struct {
	span    oteltrace.Span
	trace   *Trace[T]
	prevCtx context.Context
	once    sync.Once

	// record accumulates per-turn data appended to trace.Turns on End.
	record RecordedTurn

	// requestPayload and responsePayload are populated by RecordRequest /
	// RecordResponse when WithPayloadsEnabled is set. Used by End to emit a
	// per-span CloudEvent through trace.spanEmitter.
	requestPayload  []byte
	responsePayload []byte

	// requestTruncated / responseTruncated record whether preparePayload
	// shortened the corresponding payload to fit inside maxPayloadBytes.
	// Either flag set surfaces as driftlessaf.payload.truncated = true on
	// the span metadata so downstream consumers can distinguish a real
	// prompt body from a truncated one.
	requestTruncated  bool
	responseTruncated bool
}

// RecordedTurn is the per-turn data captured on a Trace so each LLM turn
// surfaces as a queryable row in downstream sinks (e.g. BigQuery via the
// CloudEvent payload). Token counts reflect a single turn rather than
// cumulative totals on the parent Trace.
type RecordedTurn struct {
	Index                   int                      `json:"index"`
	ProducedTestInvocations []ProducedTestInvocation `json:"produced_test_invocations,omitempty"`
	Model                   string                   `json:"model,omitempty"`
	Provider                string                   `json:"provider,omitempty"`
	System                  string                   `json:"system,omitempty"`
	LogicalModel            string                   `json:"logical_model,omitempty"`
	// ProviderModelID is the exact model ID sent to the provider, such as an
	// inference profile ARN, when it differs from Model. Model reports the
	// logical model when one is set.
	ProviderModelID     string    `json:"provider_model_id,omitempty"`
	Protocol            string    `json:"protocol,omitempty"`
	ServingLocation     string    `json:"serving_location,omitempty"`
	InferenceMode       string    `json:"inference_mode,omitempty"`
	ServiceTier         string    `json:"service_tier,omitempty"`
	CacheTTLSeconds     *int64    `json:"cache_ttl_seconds,omitempty"`
	InputTokens         int64     `json:"input_tokens,omitempty"`
	OutputTokens        int64     `json:"output_tokens,omitempty"`
	ReasoningTokens     int64     `json:"reasoning_tokens,omitempty"` // Subset of output tokens.
	CacheReadTokens     int64     `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens int64     `json:"cache_creation_tokens,omitempty"`
	StartTime           time.Time `json:"start_time"`
	EndTime             time.Time `json:"end_time"`
	// Latency is the network timing of the HTTP attempt that returned this
	// turn's response. Nil when the executor recorded none. Populated via
	// LLMTurn.RecordLatency.
	Latency *TurnLatency `json:"latency,omitempty"`
	// Errors is the chronological list of errors the turn encountered, including
	// transients that the turn recovered from. A non-empty list does NOT mean
	// the turn failed — see Failed for the terminal outcome. Populated via
	// LLMTurn.RecordError and LLMTurn.Fail.
	Errors []string `json:"errors,omitempty"`
	// Failed is the terminal outcome flag: true iff the turn ultimately failed.
	// A turn can have non-empty Errors and Failed=false (it recovered from
	// transient errors). Set by LLMTurn.Fail; defaults to false. Serialized
	// without omitempty so successful turns get an explicit `false` in BQ
	// instead of NULL — analytics queries can use `failed = FALSE` directly
	// without the three-valued-logic gotcha of NULL.
	Failed bool `json:"failed"`
}

// ServingContext contains secret-free conditions observed for one model call.
// An empty field means the condition was not verified. CacheTTLSeconds is a
// pointer so an observed zero remains distinct from an unknown TTL.
type ServingContext struct {
	Location        string
	InferenceMode   string
	ServiceTier     string
	CacheTTLSeconds *int64
}

// Validate rejects malformed serving conditions before they enter telemetry.
func (c ServingContext) Validate() error {
	for _, field := range []struct {
		name  string
		value string
	}{
		{name: "serving location", value: c.Location},
		{name: "inference mode", value: c.InferenceMode},
		{name: "service tier", value: c.ServiceTier},
	} {
		if field.value == "" {
			continue
		}
		if err := validateAttributionValue(field.value); err != nil {
			return fmt.Errorf("%s: %w", field.name, err)
		}
	}
	if c.CacheTTLSeconds != nil && *c.CacheTTLSeconds < 0 {
		return errors.New("cache TTL seconds cannot be negative")
	}
	return nil
}

// TurnLatency is the network timing of the one HTTP attempt that returned a
// turn's response; attempts that failed and were retried are not included.
// Durations are whole milliseconds. A nil duration means the phase was not
// observed, which is not the same as a phase that took under a millisecond:
// ConnectMS and TLSMS are nil when the attempt reused an open connection, and
// FirstTokenMS is nil for a call that does not stream.
type TurnLatency struct {
	// RequestStartTime is when the answering attempt began, after any retry
	// backoff.
	RequestStartTime time.Time `json:"request_start_time,omitzero"`
	// ConnectMS is the TCP connect duration. DNS resolution is excluded.
	ConnectMS *int64 `json:"connect_ms,omitempty"`
	// TLSMS is the TLS handshake duration.
	TLSMS *int64 `json:"tls_ms,omitempty"`
	// ConnReused reports whether the attempt reused an open connection.
	ConnReused *bool `json:"conn_reused,omitempty"`
	// FirstByteMS runs from the request being fully written to the first
	// response byte.
	FirstByteMS *int64 `json:"first_byte_ms,omitempty"`
	// FirstTokenMS runs from the request being fully written to the first
	// streamed output token.
	FirstTokenMS *int64 `json:"first_token_ms,omitempty"`
}

// Validate rejects timings that a single HTTP attempt cannot produce.
func (l TurnLatency) Validate() error {
	for _, d := range []struct {
		name  string
		value *int64
	}{
		{name: "connect ms", value: l.ConnectMS},
		{name: "TLS ms", value: l.TLSMS},
		{name: "first byte ms", value: l.FirstByteMS},
		{name: "first token ms", value: l.FirstTokenMS},
	} {
		if d.value != nil && *d.value < 0 {
			return fmt.Errorf("%s cannot be negative: %d", d.name, *d.value)
		}
	}
	if l.RequestStartTime.IsZero() && l.hasTimings() {
		return errors.New("request start time is required when any timing is recorded")
	}
	if l.ConnReused != nil && *l.ConnReused && (l.ConnectMS != nil || l.TLSMS != nil) {
		return errors.New("a reused connection has no connect or TLS timing")
	}
	if l.FirstByteMS != nil && l.FirstTokenMS != nil && *l.FirstTokenMS < *l.FirstByteMS {
		return errors.New("first token ms cannot be less than first byte ms")
	}
	return nil
}

// hasTimings reports whether l carries any duration or the reuse flag.
func (l TurnLatency) hasTimings() bool {
	return l.ConnectMS != nil || l.TLSMS != nil || l.ConnReused != nil || l.FirstByteMS != nil || l.FirstTokenMS != nil
}

// copyOf returns a pointer to a copy of *p, or nil when p is nil, so a
// recorded value cannot be changed through the caller's pointer.
func copyOf[V any](p *V) *V {
	if p == nil {
		return nil
	}
	return new(*p)
}

// maxRegionLength bounds a recorded client region. Cloud Region names are far
// shorter; the cap keeps a malformed value from bloating every trace row.
const maxRegionLength = 64

// validateRegion accepts an empty region (unknown) or a cloud Region name:
// lowercase ASCII letters, digits, and hyphens, such as "us-central1".
func validateRegion(region string) error {
	if len(region) > maxRegionLength {
		return fmt.Errorf("cannot be longer than %d bytes", maxRegionLength)
	}
	for _, r := range region {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return fmt.Errorf("invalid character %q: want lowercase letters, digits, and hyphens", r)
		}
	}
	return nil
}

// Trace represents a complete agent interaction from prompt to result.
//
// Trace implements json.Marshaler so it can be serialized directly.
// The custom MarshalJSON converts the Error field to a string and
// excludes unexported runtime handles (mutex, context, span).
// Serialization is intended to happen after Complete — at that point
// the trace is immutable and no lock is needed.
type Trace[T any] struct {
	ID          string             `json:"id"`
	OTelTraceID string             `json:"otel_trace_id,omitempty"`
	InputPrompt string             `json:"input_prompt"`
	ExecContext ExecutionContext   `json:"exec_context"` // PR/commit metadata
	ToolCalls   []*ToolCall[T]     `json:"tool_calls"`
	Turns       []RecordedTurn     `json:"turns,omitempty"`
	Reasoning   []ReasoningContent `json:"reasoning,omitempty"`
	Result      T                  `json:"result"`
	Error       error              `json:"-"` // handled by MarshalJSON
	StartTime   time.Time          `json:"start_time"`
	EndTime     time.Time          `json:"end_time"`
	Metadata    map[string]any     `json:"metadata,omitempty"`

	// AgentName identifies which logical agent produced this trace (e.g.
	// "materializer", "skillup-reviewer"). Stamped by a middleware that
	// knows the agent identity at tracer construction time.
	AgentName string `json:"agent_name,omitempty"`

	// Source mirrors the CloudEvent Ce-Source header (typically the
	// reconciler's OCTO_IDENTITY). Duplicated into the payload so BigQuery
	// can query by service — the recorder records only event.Data().
	Source string `json:"source,omitempty"`

	// ClientRegion is the cloud Region the calling process runs in (e.g.
	// "us-central1"), so per-turn latency can be grouped by where requests
	// leave from. Empty when the Region is unknown, such as off GCP. Set by
	// RecordClientRegion.
	ClientRegion string `json:"client_region,omitempty"`

	// Model identifies the LLM the executor drove this trace against
	// (e.g. "claude-sonnet-4-6", "gemini-3.1-pro-preview"). Populated lazily by
	// BeginTurn from the first turn's model — assumes a single-model
	// trace, which matches every executor in the codebase. Per-turn
	// model lives on Turns[i].Model so multi-model traces can still be
	// reasoned about turn-by-turn.
	Model string `json:"model,omitempty"`

	// Suspended marks a trace that halted mid-run to await an out-of-band
	// signal (e.g. a human answer, a checkpoint wake) rather than completing
	// or failing. A suspended trace is NOT an error: the root span carries
	// status OK and a driftlessaf.suspension.reason attribute, and Error stays
	// nil. Set only by Suspend, so eval graders and dashboards can distinguish
	// an intentional halt from a failure.
	Suspended bool `json:"suspended,omitempty"`

	// SuspensionReason is the free-form reason recorded by Suspend (e.g.
	// "awaiting answer"). Empty unless Suspended is true; also emitted
	// as the driftlessaf.suspension.reason span attribute.
	SuspensionReason string `json:"suspension_reason,omitempty"`

	// Notes addresses the notes this step Put to a note.Store, never their
	// bodies. Set by RecordNote; stored and exported in plaintext, never sealed.
	Notes []NoteRef `json:"notes,omitempty"`

	// SystemInstructions identifies the system instructions the conversation
	// used. Nil when none were recorded. Set by RecordSystemInstructions;
	// stored and exported in plaintext, never sealed.
	SystemInstructions *SystemInstructions `json:"system_instructions,omitempty"`

	// mu protects mutable fields during the build-up phase (concurrent
	// tool calls). After Complete the trace is immutable.
	mu sync.Mutex
	// finalized guards the terminal transition: whichever of complete or
	// Suspend runs first wins and the other becomes a no-op. This keeps a
	// suspended trace from being re-closed as an error (or double-ending the
	// root span) if both paths fire.
	finalized bool
	ctx       context.Context
	span      oteltrace.Span

	// spanEmitter, when non-nil, receives a RecordedSpan from LLMTurn.End
	// for every turn that recorded a prompt payload. Wired by the
	// CloudEvent-emitting tracer; nil for the default tracer.
	spanEmitter           SpanEmitter
	recordTestInvocations bool
}

// otelTracer fetches this package's tracer from the global provider.
// Deliberately a function rather than a package-level var: a var would latch
// whichever provider was installed at first use and ignore later
// otel.SetTracerProvider calls (tests swap providers per test).
func otelTracer() oteltrace.Tracer {
	return otel.Tracer("chainguard.ai.agents.agenttrace",
		oteltrace.WithInstrumentationVersion("1.0.0"))
}

// newTrace creates a new trace for the given prompt. The context must
// already contain a tracer (via WithTracer or StartTrace); Complete
// will panic otherwise.
func newTrace[T any](ctx context.Context, prompt string, opts ...StartTraceOption) *Trace[T] {
	// Seed options from context defaults so a reconciler that wrapped the
	// context with WithDefaultAgentName / WithDefaultNameFn gets its naming
	// applied to every executor-driven trace without threading options
	// through every intermediate call site. Explicit opts below still win.
	o := traceOptions{
		agentName: GetDefaultAgentName(ctx),
		nameFn:    GetDefaultNameFn(ctx),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	// Extract execution context from Go context
	execCtx := GetExecutionContext(ctx)

	tr := otelTracer()

	// Compute the per-invocation label emitted as driftlessaf.invocation.label.
	// nameFn wins for resource-aware labels ("autofix: pr:chainguard-dev/mono#38632");
	// otherwise fall back to the static agent name.
	invocationLabel := o.agentName
	if o.nameFn != nil {
		if n := o.nameFn(execCtx); n != "" {
			invocationLabel = n
		}
	}

	// Add execution context as span attributes.
	// Include both custom attributes and OpenTelemetry GenAI semantic conventions (gen_ai.*).
	// See: https://opentelemetry.io/docs/specs/semconv/gen-ai/gen-ai-spans/
	spanAttrs := []oteltrace.SpanStartOption{
		oteltrace.WithSpanKind(oteltrace.SpanKindClient),
		oteltrace.WithAttributes(
			attribute.String("gen_ai.operation.name", "invoke_agent"),
		),
	}
	// Optional string attributes, appended in a fixed order; empty values
	// are skipped rather than emitted as empty attributes.
	for _, attr := range []struct{ key, value string }{
		{"gen_ai.agent.name", o.agentName},
		{"driftlessaf.invocation.label", invocationLabel},
		{"reconciler_key", execCtx.ReconcilerKey},
		{"reconciler_type", execCtx.ReconcilerType},
		{"commit_sha", execCtx.CommitSHA},
		{"request_id", execCtx.RequestID},
	} {
		if attr.value != "" {
			spanAttrs = append(spanAttrs, oteltrace.WithAttributes(attribute.String(attr.key, attr.value)))
		}
	}

	// Payload emission (agent.prompt, gen_ai.prompt + gen_ai.input.messages)
	// is gated on the WithPayloadsEnabled ctx opt-in. Staging can opt in;
	// prod stays off pending security review because prompts may contain
	// build-log tokens, internal URLs, and customer-confidential submission
	// text. Both gen_ai.prompt and gen_ai.input.messages are emitted so
	// backends that read either OTel-semconv variant of the payload
	// attribute pick it up; agent.prompt rides the same gate because it
	// carries the identical rendered prompt.
	if payloadsEnabledFrom(ctx) && prompt != "" {
		spanAttrs = append(spanAttrs, oteltrace.WithAttributes(
			attribute.String("agent.prompt", prompt),
		))
		if payload, err := json.Marshal([]map[string]string{{"role": "user", "content": prompt}}); err == nil {
			payloadStr, truncated := truncatePayload(string(payload))
			spanAttrs = append(spanAttrs, oteltrace.WithAttributes(
				attribute.String("gen_ai.prompt", payloadStr),
				attribute.String("gen_ai.input.messages", payloadStr),
			))
			if truncated {
				spanAttrs = append(spanAttrs, oteltrace.WithAttributes(
					attribute.Bool("driftlessaf.payload.truncated", true),
				))
			}
		}
	}

	ctx, span := tr.Start(ctx, "invoke_agent", spanAttrs...)

	var otelTraceID string
	if sc := span.SpanContext(); sc.HasTraceID() {
		otelTraceID = sc.TraceID().String()
	}

	recordTestInvocations, _ := ctx.Value(testInvocationRecordingKey{}).(bool)
	return &Trace[T]{
		recordTestInvocations: recordTestInvocations,
		ID:                    generateTraceID(),
		OTelTraceID:           otelTraceID,
		InputPrompt:           prompt,
		ExecContext:           execCtx,
		ToolCalls:             []*ToolCall[T]{},
		StartTime:             time.Now(),
		Metadata:              make(map[string]any),
		// Derive the payload-side agent name from the same o.agentName the
		// gen_ai.agent.name span attr uses, so BQ rows and OTel spans always
		// agree. o.agentName is seeded from WithDefaultAgentName(ctx) and
		// overridden by any explicit WithAgentName opt.
		AgentName: o.agentName,
		ctx:       ctx,
		span:      span,
	}
}

// truncatePayload truncates a payload string to maxPayloadBytes and reports
// whether truncation occurred. Byte-based (not rune-based) because the
// constraint is on the OTLP batch size, not logical content.
//
// Not a duplicate of preparePayload (span.go): that layers a JSON-validity
// guarantee on top of this raw cut for values destined for json.RawMessage
// columns; span attributes tolerate a mid-structure cut.
func truncatePayload(s string) (string, bool) {
	if len(s) <= maxPayloadBytes {
		return s, false
	}
	return s[:maxPayloadBytes], true
}

// capToolPayload returns the span attributes for one tool payload: value
// under key, cut to at most limit bytes. A cut value also gets its original
// byte length under sizeKey and the driftlessaf.payload.truncated marker.
func capToolPayload(key, sizeKey, value string, limit int) []attribute.KeyValue {
	if len(value) <= limit {
		return []attribute.KeyValue{attribute.String(key, value)}
	}
	return []attribute.KeyValue{
		attribute.String(key, truncateUTF8(value, limit)),
		attribute.Int(sizeKey, len(value)),
		attribute.Bool("driftlessaf.payload.truncated", true),
	}
}

// truncateUTF8 returns the longest prefix of s that is at most n bytes long
// and does not end inside a multi-byte UTF-8 sequence. A string attribute
// that is not valid UTF-8 can fail the OTLP export of its whole batch.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// toolCallAttributes returns the attributes that identify a tool call on its
// execute_tool span. tool.name and tool.id repeat the gen_ai.tool.* values
// for readers that still query those keys; drop them once those readers read
// gen_ai.tool.*. gen_ai.tool.type is "function"
// because the agent process runs every tool it traces here. The GenAI
// conventions set gen_ai.tool.call.id only when the model supplied an ID.
func toolCallAttributes(id, name string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "execute_tool"),
		attribute.String("gen_ai.tool.name", name),
		attribute.String("gen_ai.tool.type", "function"),
		attribute.String("tool.name", name),
		attribute.String("tool.id", id),
	}
	if id != "" {
		attrs = append(attrs, attribute.String("gen_ai.tool.call.id", id))
	}
	return attrs
}

// Context returns the context the trace was created with. Eval callbacks
// run after Complete() and historically derived from context.Background()
// to detach from any cancellation/deadline on the original request, but
// that also dropped the reconciler's WithDefaultNameFn / WithDefaultAgentName
// / WithPayloadsEnabled, causing every eval-emitted trace (e.g. judge) to
// surface as an orphan root span with no link to the parent trace tree.
// Callbacks should wrap the returned ctx with context.WithoutCancel before
// kicking off long-lived work so they inherit the reconciler-set values
// without inheriting the completed request's cancellation.
func (t *Trace[T]) Context() context.Context {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ctx
}

// RecordClientRegion records the cloud Region the calling process runs in,
// such as "us-central1". An empty region marks it unknown. Safe for
// concurrent use; call before the trace completes.
func (t *Trace[T]) RecordClientRegion(region string) error {
	if err := validateRegion(region); err != nil {
		return fmt.Errorf("record client region: %w", err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ClientRegion = region
	return nil
}

// NoteRef addresses one note a step wrote: its note.Ref digest plus the
// coordinates note.Store.Get resolves it by. It never carries the body.
// Ref is note.Ref of the coordinates, stored as a join key for BigQuery and OTel.
// The coordinates resolve only in the store the writer used, which the trace
// does not record, so a reader must already know that store, for example from
// the agent's configuration.
type NoteRef struct {
	Ref    string `json:"ref"`
	Key    string `json:"key"`
	Run    int    `json:"run"`
	Name   string `json:"name"`
	Author string `json:"author"`
}

// noteEventName is the root-span event RecordNote adds for each note.
const noteEventName = "driftlessaf.note"

// RecordNote records that the step Put n, as a NoteRef on Notes and a root-span
// event; recording the same coordinates again is a no-op. It errors on an
// invalid or non-UTF-8 note, or once the trace finishes.
//
// Coordinates are stored and exported in plaintext, so they must not carry
// prompt- or submission-derived text.
func (t *Trace[T]) RecordNote(n note.Note) error {
	if err := n.Validate(); err != nil {
		return fmt.Errorf("record note: %w", err)
	}
	// JSON encoding replaces invalid UTF-8, which would detach Ref from the coordinates.
	for _, c := range []struct{ field, value string }{{"Key", n.Key}, {"Name", n.Name}, {"Author", n.Author}} {
		if !utf8.ValidString(c.value) {
			return fmt.Errorf("record note: %s is not valid UTF-8", c.field)
		}
	}
	ref := NoteRef{
		Ref:    note.Ref(n.Key, n.Run, n.Name, n.Author),
		Key:    n.Key,
		Run:    n.Run,
		Name:   n.Name,
		Author: n.Author,
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// Checked under mu so the event lands before complete or Suspend ends the span.
	if t.finalized {
		return errors.New("record note: trace has finished")
	}
	// Store.Put overwrites, so a repeated Put is still one note.
	if slices.ContainsFunc(t.Notes, func(r NoteRef) bool { return r.Ref == ref.Ref }) {
		return nil
	}
	t.Notes = append(t.Notes, ref)
	if t.span != nil {
		t.span.AddEvent(noteEventName, oteltrace.WithAttributes(
			attribute.String("driftlessaf.note.ref", ref.Ref),
			attribute.String("driftlessaf.note.key", ref.Key),
			attribute.Int("driftlessaf.note.run", ref.Run),
			attribute.String("driftlessaf.note.name", ref.Name),
			attribute.String("driftlessaf.note.author", ref.Author),
		))
	}
	return nil
}

// BeginTurn starts a new LLM turn span as a child of the trace span.
// The trace context is updated so subsequent tool call spans are nested under
// this turn span. Call End() on the returned LLMTurn when the turn completes.
//
// system is the deprecated OTel GenAI provider identifier: "openai",
// "anthropic", "google.vertex", etc. It powers historical provider filtering.
// New route-aware callers should use BeginTurnWithAttribution.
//
// Per-call token usage (input/output and prompt cache) is recorded by
// LLMTurn.RecordTokens / LLMTurn.RecordCacheTokens — replacing the old
// trace-level RecordTokenUsage / RecordCacheTokenUsage methods removed
// in DEV-1140. Per OTel GenAI semconv, gen_ai.usage.* attributes belong
// on the per-call "chat <model>" span, not the orchestration invoke_agent
// span. Trace-level token totals are derived from turns[] in downstream
// consumers (see agent_trace_costs.sql).
//
// Callers MUST call End() on the current turn before calling BeginTurn again.
// Overlapping turns corrupt the span hierarchy: the later End() restores a
// stale context, causing subsequent spans to be parented incorrectly.
func (t *Trace[T]) BeginTurn(turn int, system, modelName string) *LLMTurn[T] {
	return t.BeginTurnWithAttribution(turn, modelName, Attribution{System: system})
}

// BeginTurnWithAttribution starts a new LLM turn span with explicit route
// attribution. Unlike BeginTurn, it emits the canonical gen_ai.provider.name
// and DriftlessAF logical-model and protocol attributes in addition to the
// deprecated gen_ai.system compatibility value.
//
// Callers MUST call End() on the current turn before calling this method
// again. Attribution should already have been validated at route or executor
// construction time.
func (t *Trace[T]) BeginTurnWithAttribution(turn int, modelName string, attribution Attribution) *LLMTurn[T] {
	tr := otelTracer()

	t.mu.Lock()
	parentCtx := t.ctx
	t.mu.Unlock()

	attrs := []attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("gen_ai.request.model", modelName),
		attribute.Int("driftlessaf.turn.index", turn),
	}
	if attribution.ProviderName != "" {
		attrs = append(attrs, attribute.String("gen_ai.provider.name", attribution.ProviderName))
	}
	if attribution.System != "" {
		attrs = append(attrs, attribute.String("gen_ai.system", attribution.System))
	}
	if attribution.LogicalModel != "" {
		attrs = append(attrs, attribute.String("driftlessaf.model.logical", attribution.LogicalModel))
	}
	if attribution.Protocol != "" {
		attrs = append(attrs, attribute.String("driftlessaf.protocol", attribution.Protocol))
	}

	// The chat span and gen_ai.request.model name the exact provider model ID
	// per OTel GenAI semconv. The trace, turn, and recorded span report the
	// logical model when a route has one, so a deployment-specific provider ID
	// such as an inference profile ARN does not split reporting by model.
	newCtx, span := tr.Start(parentCtx, "chat "+modelName,
		oteltrace.WithAttributes(attrs...))
	reportedModel := cmp.Or(attribution.LogicalModel, modelName)

	t.mu.Lock()
	t.ctx = newCtx
	// Latch the trace-level model from the first turn that names one. The
	// root span name follows OTel GenAI semconv "{operation} {model}" — the
	// model isn't known when the trace starts, so we set it here.
	if t.Model == "" && reportedModel != "" {
		t.Model = reportedModel
		if t.span != nil {
			t.span.SetName("invoke_agent " + reportedModel)
		}
	}
	t.mu.Unlock()

	llmTurn := &LLMTurn[T]{
		span:    span,
		trace:   t,
		prevCtx: parentCtx,
		record: RecordedTurn{
			Index:           turn,
			Model:           reportedModel,
			Provider:        attribution.ProviderName,
			System:          attribution.System,
			LogicalModel:    attribution.LogicalModel,
			Protocol:        attribution.Protocol,
			ServingLocation: attribution.Serving.Location,
			InferenceMode:   attribution.Serving.InferenceMode,
			ServiceTier:     attribution.Serving.ServiceTier,
			StartTime:       time.Now(),
		},
	}
	if modelName != reportedModel {
		llmTurn.record.ProviderModelID = modelName
	}
	if attribution.Serving.CacheTTLSeconds != nil {
		ttl := *attribution.Serving.CacheTTLSeconds
		llmTurn.record.CacheTTLSeconds = &ttl
	}
	return llmTurn
}

// RecordTokens sets input/output token counts as span attributes on the turn span.
func (lt *LLMTurn[T]) RecordTokens(inputTokens, outputTokens int64) {
	if lt.span != nil {
		lt.span.SetAttributes(
			attribute.Int64("gen_ai.usage.input_tokens", inputTokens),
			attribute.Int64("gen_ai.usage.output_tokens", outputTokens),
		)
	}
	lt.record.InputTokens = inputTokens
	lt.record.OutputTokens = outputTokens
}

// RecordReasoningTokens records the reasoning subset of output tokens. Consumers
// must not add this count to output tokens when computing total usage or cost.
func (lt *LLMTurn[T]) RecordReasoningTokens(tokens int64) {
	if lt.span != nil {
		lt.span.SetAttributes(attribute.Int64("driftlessaf.usage.reasoning_tokens", tokens))
	}
	lt.record.ReasoningTokens = tokens
}

// RecordCacheTokens sets prompt cache token counts as span attributes on the
// turn span and on the per-turn record. The OTel GenAI semconv attributes
// (gen_ai.usage.cache_read_input_tokens, gen_ai.usage.cache_creation_input_tokens)
// belong on the per-call chat span, not the orchestration span. Per-turn
// cache counts let downstream cost analysis apply the cache discount /
// surcharge accurately on a per-call basis.
func (lt *LLMTurn[T]) RecordCacheTokens(cacheReadTokens, cacheCreationTokens int64) {
	if lt.span != nil {
		lt.span.SetAttributes(
			attribute.Int64("gen_ai.usage.cache_read_input_tokens", cacheReadTokens),
			attribute.Int64("gen_ai.usage.cache_creation_input_tokens", cacheCreationTokens),
		)
	}
	lt.record.CacheReadTokens = cacheReadTokens
	lt.record.CacheCreationTokens = cacheCreationTokens
}

// RecordServingContext records verified conditions for this model call. Call
// before End. Unknown conditions remain unset so pricing can report the gap.
func (lt *LLMTurn[T]) RecordServingContext(c ServingContext) error {
	if err := c.Validate(); err != nil {
		return fmt.Errorf("record serving context: %w", err)
	}
	lt.record.ServingLocation = c.Location
	lt.record.InferenceMode = c.InferenceMode
	lt.record.ServiceTier = c.ServiceTier
	if c.CacheTTLSeconds != nil {
		ttl := *c.CacheTTLSeconds
		lt.record.CacheTTLSeconds = &ttl
	} else {
		lt.record.CacheTTLSeconds = nil
	}
	return nil
}

// RecordLatency records the network timing of the HTTP attempt that returned
// this turn's response, replacing any earlier value. A zero TurnLatency clears
// it, so the turn carries no latency record. Call before End.
func (lt *LLMTurn[T]) RecordLatency(l TurnLatency) error {
	if err := l.Validate(); err != nil {
		return fmt.Errorf("record latency: %w", err)
	}
	if l.RequestStartTime.IsZero() && !l.hasTimings() {
		lt.record.Latency = nil
		return nil
	}
	lt.record.Latency = &TurnLatency{
		RequestStartTime: l.RequestStartTime,
		ConnectMS:        copyOf(l.ConnectMS),
		TLSMS:            copyOf(l.TLSMS),
		ConnReused:       copyOf(l.ConnReused),
		FirstByteMS:      copyOf(l.FirstByteMS),
		FirstTokenMS:     copyOf(l.FirstTokenMS),
	}
	return nil
}

// RecordError appends err to the turn's chronological error list and emits
// an exception event on the OTEL span. It does NOT mark the turn as failed —
// use Fail for that. RecordError is the right call for transient errors the
// turn recovered from (e.g. a 503 that succeeded on retry); a non-empty
// Errors list with Failed=false is exactly that recovery shape.
//
// A nil err is a no-op. Call before End.
func (lt *LLMTurn[T]) RecordError(err error) {
	if err == nil {
		return
	}
	if lt.span != nil {
		lt.span.RecordError(err)
	}
	lt.record.Errors = append(lt.record.Errors, err.Error())
}

// Fail marks the turn as having ultimately failed and sets the OTEL span
// status to Error — mirroring ToolCall.Complete and Trace.complete on the
// failure path. RecordedTurn.Failed flips to true unconditionally; if err is
// non-nil it is also appended to Errors and recorded as a span exception
// event.
//
// Fail(nil) is intentionally NOT symmetric with RecordError(nil). Calling
// Fail means "this turn ended in failure" — that signal must propagate even
// when the caller has no concrete error value (e.g. context cancellation
// surfaced upstream as a sentinel). The alternative (silent no-op) trades a
// loud false positive for a silent loss of failure signal in BQ; we prefer
// the loud one because it's discoverable. Callers that don't want to fail
// the turn must guard the call themselves: `if err != nil { lt.Fail(err) }`,
// which is exactly what the executor wiring does.
//
// Call before End. Safe to call multiple times: the Failed flag is sticky
// (subsequent calls don't toggle it off), and each call with non-nil err
// appends to Errors.
func (lt *LLMTurn[T]) Fail(err error) {
	lt.record.Failed = true
	if err != nil {
		lt.record.Errors = append(lt.record.Errors, err.Error())
	}
	if lt.span != nil {
		desc := ""
		if err != nil {
			lt.span.RecordError(err)
			desc = err.Error()
		}
		lt.span.SetStatus(codes.Error, desc)
	}
}

// RecordProducedTestInvocation accepts only the structured result of run_test,
// never its requested arguments or a wait/kill echo. Parallel tool handlers may
// call this method concurrently, but all must finish before End.
func (lt *LLMTurn[T]) RecordProducedTestInvocation(toolCallID, toolName string, result map[string]any) {
	if !lt.trace.recordTestInvocations || toolName != "run_test" || toolCallID == "" {
		return
	}
	id, ok := result["test_id"].(int)
	if !ok || id <= 0 {
		return
	}
	subject, _ := result["subject"].(string)
	status, _ := result["status"].(string)
	if (subject != "build" && subject != "oracle") || (status != "running" && status != "completed") {
		return
	}
	lt.trace.mu.Lock()
	defer lt.trace.mu.Unlock()
	lt.record.ProducedTestInvocations = append(lt.record.ProducedTestInvocations, ProducedTestInvocation{
		ToolCallID: toolCallID,
		TestID:     id,
		Subject:    subject,
	})
}

// End ends the turn span and restores the trace context to before the turn.
// It is idempotent: subsequent calls are no-ops. On the first call, it
// appends the accumulated RecordedTurn to the parent trace's Turns slice,
// passes it to the context's TurnSink if any, and, when a request payload was
// recorded and the trace has a spanEmitter configured, emits a per-span
// CloudEvent for the turn.
func (lt *LLMTurn[T]) End() {
	lt.once.Do(func() {
		if lt.span != nil {
			lt.span.End()
		}
		lt.record.EndTime = time.Now()
		lt.trace.mu.Lock()
		lt.trace.ctx = lt.prevCtx
		slices.SortFunc(lt.record.ProducedTestInvocations, func(a, b ProducedTestInvocation) int {
			return cmp.Or(strings.Compare(a.ToolCallID, b.ToolCallID), cmp.Compare(a.TestID, b.TestID), strings.Compare(a.Subject, b.Subject))
		})
		lt.trace.Turns = append(lt.trace.Turns, lt.record)
		emitter := lt.trace.spanEmitter
		emitCtx := lt.trace.ctx
		lt.trace.mu.Unlock()

		if sink := turnSinkFrom(emitCtx); sink != nil {
			if err := sink(emitCtx, lt.trace.ID, lt.record); err != nil {
				clog.WarnContext(emitCtx, "agent turn sink dropped",
					"trace_id", lt.trace.ID,
					"turn_index", lt.record.Index,
					"error", err.Error(),
				)
			}
		}
		// Decouple lt.record.Errors from the slice header just appended into
		// trace.Turns. The contract says "Call before End", but a violation
		// would otherwise produce capacity-dependent behavior — a post-End
		// RecordError might mutate the parent's backing array (if cap > len)
		// or be silently lost (if cap == len). After this nil-out, lt.record
		// owns no shared array; any post-End append allocates fresh and
		// writes into a private grave.
		lt.record.Errors = nil
		lt.record.ProducedTestInvocations = nil

		// localSink is the type-erased process-global sink (SetLocalSpanSink),
		// invoked in addition to the per-tracer emitter so an in-process
		// consumer that cannot register a per-response-type tracer (a CLI
		// writing a local telemetry file across many agent types) still
		// receives every turn. Build the span once and fan out to both.
		localSink := currentLocalSpanSink()
		if emitter != nil || localSink != nil {
			if span, ok := lt.buildRecordedSpan(); ok {
				// Emitters handle their own delivery retries and never return a
				// delivery error (see ceEmittingTracer.emitSpan). A non-nil
				// error here is a synchronous pre-flight failure — ce.SetData
				// rejecting the span (the bug fixed in #3303142362), or payload
				// sealing failing — and the emitter has already dropped the
				// event fail-closed. Log it at the call site so silent span
				// loss is observable in Cloud Run logs without forcing End() to
				// propagate the error: End() is the cleanup path on a deferred
				// turn and has no useful return channel. Note this WARN
				// duplicates the emitter's own ERROR for the same span — when
				// counting drops, take one or the other, not both.
				for _, sink := range []struct {
					emit SpanEmitter
					msg  string
				}{
					{emitter, "agent span emit dropped"},
					{localSink, "agent local span sink dropped"},
				} {
					if sink.emit == nil {
						continue
					}
					if err := sink.emit(emitCtx, span); err != nil {
						clog.WarnContext(emitCtx, sink.msg,
							"trace_id", lt.trace.ID,
							"span_id", span.SpanID,
							"error", err.Error(),
						)
					}
				}
			}
		}
	})
}

// StartToolCall starts a new tool call and returns it
func (t *Trace[T]) StartToolCall(id, name string, params map[string]any) *ToolCall[T] {
	tr := otelTracer()
	t.mu.Lock()
	parentCtx := t.ctx
	t.mu.Unlock()

	attrs := toolCallAttributes(id, name)

	// Only the span attributes are capped: the ToolCall keeps the full
	// params for the trace record.
	if payloadsEnabledFrom(parentCtx) {
		limit := toolPayloadLimitFrom(parentCtx)
		if paramsJSON, err := json.Marshal(params); err == nil {
			attrs = append(attrs, capToolPayload("gen_ai.input.messages", attrToolArgumentsOriginalBytes, string(paramsJSON), limit)...)
		}

		if reasoning, ok := params["reasoning"].(string); ok && reasoning != "" {
			attrs = append(attrs, capToolPayload("driftlessaf.tool.reasoning", attrToolReasoningOriginalBytes, reasoning, limit)...)
		}
	}

	ctx, span := tr.Start(parentCtx, "execute_tool "+name, oteltrace.WithAttributes(attrs...))

	return &ToolCall[T]{
		ID:        id,
		Name:      name,
		Params:    params,
		StartTime: time.Now(),
		trace:     t,
		ctx:       ctx,
		span:      span,
	}
}

// ErrUnknownTool marks a tool call naming a tool the executor has no handler
// for: a hallucinated or unregistered name. Executors wrap it into the error
// they record with BadToolCall so consumers can single out the class with
// errors.Is rather than matching the model-controlled tool name in the
// message. The executor still rejects the call as a protocol violation, but
// the eval scorers (evals.NoErrors, evals.OnlyToolCalls) treat it as a
// recovered transient when the run worked past it: they fail only when the
// trace carries an error or when no non-terminal call succeeded.
var ErrUnknownTool = errors.New("unknown tool")

// BadToolCall records a tool call that failed due to bad arguments or unknown tool
func (t *Trace[T]) BadToolCall(id, name string, params map[string]any, err error) {
	t.badToolCall(id, name, params, err, false)
}

// RejectedToolCall records a tool call the handler rejected with a
// corrective hint the model can act on — the recoverable sibling of
// BadToolCall. See ToolCall.Recoverable for the contract producers must
// honor before choosing this over BadToolCall.
func (t *Trace[T]) RejectedToolCall(id, name string, params map[string]any, err error) {
	t.badToolCall(id, name, params, err, true)
}

// badToolCall records a failed tool call that never started a span of its
// own, emitting a synthetic error span and appending the completed record.
func (t *Trace[T]) badToolCall(id, name string, params map[string]any, err error, recoverable bool) {
	tr := otelTracer()
	t.mu.Lock()
	parentCtx := t.ctx
	t.mu.Unlock()

	attrs := append(toolCallAttributes(id, name), attribute.String("error", err.Error()))
	if recoverable {
		attrs = append(attrs, attribute.Bool("driftlessaf.tool.recoverable", true))
	}
	_, span := tr.Start(parentCtx, "execute_tool "+name, oteltrace.WithAttributes(attrs...))
	span.SetStatus(codes.Error, err.Error())
	span.End()

	tc := &ToolCall[T]{
		ID:          id,
		Name:        name,
		Params:      params,
		StartTime:   time.Now(),
		EndTime:     time.Now(),
		Error:       err,
		Recoverable: recoverable,
		trace:       t,
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.ToolCalls = append(t.ToolCalls, tc)
}

// Complete marks the tool call as complete and adds it to the parent trace
func (tc *ToolCall[T]) Complete(result any, err error) {
	tc.mu.Lock()
	tc.Result = result
	tc.Error = err
	tc.EndTime = time.Now()
	trace := tc.trace
	span := tc.span
	tc.mu.Unlock()

	if span != nil {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		} else {
			if traceCtx := trace.Context(); result != nil && payloadsEnabledFrom(traceCtx) {
				if resultJSON, marshalErr := json.Marshal(result); marshalErr == nil {
					span.SetAttributes(capToolPayload("gen_ai.output.messages", attrToolResultOriginalBytes, string(resultJSON), toolPayloadLimitFrom(traceCtx))...)
				}
			}
			span.SetStatus(codes.Ok, "")
		}
		span.End()
	}

	// Auto-add to parent trace
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.ToolCalls = append(trace.ToolCalls, tc)
}

// SetAttributes adds attributes to the tool call's execute_tool span. A tool
// handler uses it to record what only the tool knows, such as the protocol
// and server a remote tool call went to. Set them before Complete: the span
// ends there and ignores later attributes. The payload policy
// (WithPayloadsEnabled) does not apply to them, so keep tool arguments,
// results and credentials out of them.
func (tc *ToolCall[T]) SetAttributes(attrs ...attribute.KeyValue) {
	tc.mu.Lock()
	span := tc.span
	tc.mu.Unlock()
	if span != nil {
		span.SetAttributes(attrs...)
	}
}

// ContextWithSpan returns a copy of ctx whose current span is the tool call's
// execute_tool span. A handler runs its work under it, so that spans it
// starts, and trace context it sends to a remote service, descend from the
// call. ctx keeps its own deadline and values. For a call without a span,
// ctx is returned unchanged.
func (tc *ToolCall[T]) ContextWithSpan(ctx context.Context) context.Context {
	tc.mu.Lock()
	span := tc.span
	tc.mu.Unlock()
	if span == nil {
		return ctx
	}
	return oteltrace.ContextWithSpan(ctx, span)
}

// CompleteRejected marks the tool call as complete with a rejection the
// model can correct: the error is recorded for observability, but the call
// is marked Recoverable because the handler returned a corrective hint and
// the conversation loop continues. See ToolCall.Recoverable for the contract
// producers must honor before choosing this over Complete.
func (tc *ToolCall[T]) CompleteRejected(err error) {
	tc.mu.Lock()
	tc.Recoverable = true
	if tc.span != nil {
		tc.span.SetAttributes(attribute.Bool("driftlessaf.tool.recoverable", true))
	}
	tc.mu.Unlock()

	tc.Complete(nil, err)
}

// CompleteTerminal marks the tool call as complete and as the call that
// committed the run's final result: the accepted terminal submit. Only that
// path may use it. See ToolCall.Terminal for why consumers single the call
// out rather than counting it as ordinary work.
func (tc *ToolCall[T]) CompleteTerminal(result any) {
	tc.mu.Lock()
	tc.Terminal = true
	if tc.span != nil {
		tc.span.SetAttributes(attribute.Bool("driftlessaf.tool.terminal", true))
	}
	tc.mu.Unlock()

	tc.Complete(result, nil)
}

// AttachToolCallReasoning merges the model-supplied reasoning for the tool
// call with the given id into that call's recorded params. Executors call
// this after dispatching a tool: the model passes a universal `reasoning`
// argument on every call (auto-injected into each tool schema by the
// executor bridges), but handlers record curated param maps that drop it.
// Attaching it here preserves the per-action rationale on the trace record —
// and, since params serialize verbatim, in BigQuery's tool_calls[].params
// JSON. A no-op when no completed call matches id (e.g. the handler bailed
// on a parameter error before recording) or when the handler already
// recorded a reasoning value.
func (t *Trace[T]) AttachToolCallReasoning(id, reasoning string) {
	if reasoning == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, tc := range slices.Backward(t.ToolCalls) {
		if tc.ID != id {
			continue
		}
		tc.mu.Lock()
		if tc.Params == nil {
			tc.Params = map[string]any{}
		}
		if _, exists := tc.Params["reasoning"]; !exists {
			tc.Params["reasoning"] = reasoning
		}
		tc.mu.Unlock()
		return
	}
}

// AppendReasoning records a block of raw model reasoning (Claude
// thinking / redacted_thinking blocks, Gemini thought parts) on the trace,
// but only when the WithPayloadsEnabled opt-in is set on the trace context.
// Model reasoning is unredacted completion content: under the Derivative
// Sensitivity Inheritance invariant it inherits the parent submission's
// confidentiality tier, so it is gated behind the same payload opt-in as
// raw prompt and completion emission rather than being captured
// unconditionally. A no-op when the content is empty or the opt-in is off.
func (t *Trace[T]) AppendReasoning(content ReasoningContent) {
	if content.Thinking == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !payloadsEnabledFrom(t.ctx) {
		return
	}
	t.Reasoning = append(t.Reasoning, content)
}

// Duration returns the duration of the tool call
func (tc *ToolCall[T]) Duration() time.Duration {
	tc.mu.Lock()
	defer tc.mu.Unlock()

	if tc.EndTime.IsZero() {
		return time.Since(tc.StartTime)
	}
	return tc.EndTime.Sub(tc.StartTime)
}

// complete marks the trace as complete with the given result. It fills in the
// result, error, and end time, and ends the OpenTelemetry span. It does NOT
// record the trace — that is the caller's responsibility (typically via the
// done callback returned by StartTrace).
func (t *Trace[T]) complete(result T, err error) {
	t.mu.Lock()
	if t.finalized {
		t.mu.Unlock()
		return
	}
	t.finalized = true
	t.Result = result
	t.Error = err
	t.EndTime = time.Now()
	span := t.span
	siAttrs := systemInstructionsAttributes(t.SystemInstructions)
	t.mu.Unlock()

	if span != nil {
		span.SetAttributes(siAttrs...)
		// Emit the final result payload on the root invoke_agent span before
		// ending it. Both gen_ai.completion and gen_ai.output.messages are
		// emitted so backends that read either OTel-semconv variant of the
		// payload attribute pick it up. Gated on the WithPayloadsEnabled
		// ctx opt-in — same reasoning as prompt emission.
		if payloadsEnabledFrom(t.ctx) && err == nil {
			if payload, mErr := json.Marshal(result); mErr == nil && len(payload) > 0 && string(payload) != "null" {
				payloadStr, truncated := truncatePayload(string(payload))
				span.SetAttributes(
					attribute.String("gen_ai.completion", payloadStr),
					attribute.String("gen_ai.output.messages", payloadStr),
				)
				if truncated {
					span.SetAttributes(attribute.Bool("driftlessaf.payload.truncated", true))
				}
			}
		}
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		} else {
			span.SetStatus(codes.Ok, "")
		}
		span.End()
	}
}

// Suspension span attributes describing a trace's terminal disposition when
// it halted mid-run instead of completing or failing.
const (
	// AttrDisposition names a trace's terminal disposition when it is neither
	// a plain success nor an error (currently only DispositionSuspended).
	AttrDisposition = "driftlessaf.disposition"
	// AttrSuspensionReason carries the free-form reason a trace suspended.
	AttrSuspensionReason = "driftlessaf.suspension.reason"
	// DispositionSuspended is the AttrDisposition value for a suspended trace.
	DispositionSuspended = "suspended"
	// AttrResumeLinkedTraceID links a resumed run's root span back to the
	// trace that suspended, and a continued run's back to the trace that ran
	// out of turns, since both mint a fresh trace rather than extending the
	// earlier one.
	AttrResumeLinkedTraceID = "driftlessaf.resume.linked_trace_id"
)

// System-instructions span attributes, set on the root span from the trace's
// SystemInstructions when it completes or suspends, each only when its field
// is non-empty.
const (
	// AttrSystemInstructionsVariant carries SystemInstructions.Variant.
	AttrSystemInstructionsVariant = "driftlessaf.system_instructions.variant"
	// AttrSystemInstructionsDigest carries SystemInstructions.Digest.
	AttrSystemInstructionsDigest = "driftlessaf.system_instructions.digest"
	// AttrSystemInstructionsFallbackVariant carries
	// SystemInstructions.FallbackVariant.
	AttrSystemInstructionsFallbackVariant = "driftlessaf.system_instructions.fallback_variant"
)

// Suspend finalizes the trace as suspended: it halted mid-run to await an
// out-of-band signal (a human answer, a checkpoint wake) rather than
// completing or failing. Unlike complete's error path, the root span is closed
// with status OK and stamped with driftlessaf.disposition=suspended and
// driftlessaf.suspension.reason=<reason>, so eval graders (e.g. NoErrors) and
// dashboards treat a suspension as a non-error terminal state. Trace.Error
// stays nil.
//
// Suspend does NOT record the trace; that remains the caller's responsibility
// (mirroring complete). It is idempotent with complete via the finalized
// guard: whichever finalizer runs first wins and the second is a no-op, so a
// suspended trace is never re-closed as an error and the root span is ended
// exactly once. Executors call this explicitly on the suspend path.
func (t *Trace[T]) Suspend(reason string) {
	t.mu.Lock()
	if t.finalized {
		t.mu.Unlock()
		return
	}
	t.finalized = true
	t.Suspended = true
	t.SuspensionReason = reason
	t.EndTime = time.Now()
	span := t.span
	siAttrs := systemInstructionsAttributes(t.SystemInstructions)
	t.mu.Unlock()

	if span != nil {
		span.SetAttributes(siAttrs...)
		span.SetAttributes(
			attribute.String(AttrDisposition, DispositionSuspended),
			attribute.String(AttrSuspensionReason, reason),
		)
		// Status OK — a suspension is an intentional halt, not a failure.
		span.SetStatus(codes.Ok, "")
		span.End()
	}
}

// Duration returns the total duration of the trace
func (t *Trace[T]) Duration() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.EndTime.IsZero() {
		return time.Since(t.StartTime)
	}
	return t.EndTime.Sub(t.StartTime)
}

// String returns a structured representation of the trace
func (t *Trace[T]) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()

	var sb strings.Builder

	// Calculate duration while we have the lock
	var duration time.Duration
	if t.EndTime.IsZero() {
		duration = time.Since(t.StartTime)
	} else {
		duration = t.EndTime.Sub(t.StartTime)
	}

	// Header
	fmt.Fprintf(&sb, "=== Trace %s ===\n", t.ID)
	fmt.Fprintf(&sb, "Prompt: %q\n", t.InputPrompt)
	fmt.Fprintf(&sb, "Duration: %v\n", duration)

	// Reasoning
	if len(t.Reasoning) > 0 {
		fmt.Fprintf(&sb, "\nReasoning (%d blocks):\n", len(t.Reasoning))
		for i, r := range t.Reasoning {
			thinkingStr := r.Thinking
			if len(thinkingStr) > 200 {
				thinkingStr = thinkingStr[:197] + "..."
			}
			fmt.Fprintf(&sb, "  [%d] %s\n", i+1, thinkingStr)
		}
	}

	// Tool calls
	if len(t.ToolCalls) > 0 {
		fmt.Fprintf(&sb, "\nTool Calls (%d):\n", len(t.ToolCalls))
		for i, tc := range t.ToolCalls {
			fmt.Fprintf(&sb, "  [%d] %s (ID: %s)\n", i+1, tc.Name, tc.ID)

			// Calculate tool call duration inline to avoid nested mutex lock
			var tcDuration time.Duration
			if tc.EndTime.IsZero() {
				tcDuration = time.Since(tc.StartTime)
			} else {
				tcDuration = tc.EndTime.Sub(tc.StartTime)
			}
			fmt.Fprintf(&sb, "      Duration: %v\n", tcDuration)

			// Parameters
			if len(tc.Params) > 0 {
				sb.WriteString("      Params:\n")
				for k, v := range tc.Params {
					fmt.Fprintf(&sb, "        %s: %v\n", k, v)
				}
			}

			// Result/Error
			if tc.Error != nil {
				fmt.Fprintf(&sb, "      Error: %v\n", tc.Error)
			} else if tc.Result != nil {
				// Limit result output to avoid huge logs
				resultStr := fmt.Sprintf("%v", tc.Result)
				if len(resultStr) > 200 {
					resultStr = resultStr[:197] + "..."
				}
				fmt.Fprintf(&sb, "      Result: %s\n", resultStr)
			}
		}
	} else {
		sb.WriteString("\nNo tool calls\n")
	}

	// Final result/error
	sb.WriteString("\nCompletion:\n")
	switch {
	case t.Error != nil:
		fmt.Fprintf(&sb, "  Error: %v\n", t.Error)
	case any(t.Result) != nil:
		// Limit result output
		resultStr := fmt.Sprintf("%v", t.Result)
		if len(resultStr) > 500 {
			resultStr = resultStr[:497] + "..."
		}
		fmt.Fprintf(&sb, "  Result: %s\n", resultStr)
	default:
		sb.WriteString("  Result: <nil>\n")
	}

	if len(t.Notes) > 0 {
		fmt.Fprintf(&sb, "\nNotes (%d):\n", len(t.Notes))
		for _, n := range t.Notes {
			fmt.Fprintf(&sb, "  %s (key %q, run %d, name %q, author %q)\n", n.Ref, n.Key, n.Run, n.Name, n.Author)
		}
	}

	if si := t.SystemInstructions; si != nil {
		fmt.Fprintf(&sb, "\nSystem instructions: digest %s, variant %q, fallback variant %q\n", si.Digest, si.Variant, si.FallbackVariant)
	}

	// Metadata if present
	if len(t.Metadata) > 0 {
		sb.WriteString("\nMetadata:\n")
		for k, v := range t.Metadata {
			fmt.Fprintf(&sb, "  %s: %v\n", k, v)
		}
	}

	return sb.String()
}

// toolCallAlias mirrors ToolCall's memory layout without its methods so
// MarshalJSON can reuse the struct tags without infinite recursion.
type toolCallAlias[T any] ToolCall[T]

// MarshalJSON implements json.Marshaler for ToolCall.
// It converts the Error field to a string and excludes unexported fields.
func (tc *ToolCall[T]) MarshalJSON() ([]byte, error) {
	var errStr string
	if tc.Error != nil {
		errStr = tc.Error.Error()
	}
	return json.Marshal(struct {
		*toolCallAlias[T]
		Error string `json:"error,omitempty"`
	}{(*toolCallAlias[T])(tc), errStr})
}

// traceAlias mirrors Trace's memory layout without its methods so MarshalJSON
// can reuse the struct tags — the single source of truth for the JSON shape
// (guarded by TestAgentTraceSchemaMatchesStruct) — without infinite recursion.
type traceAlias[T any] Trace[T]

// MarshalJSON implements json.Marshaler for Trace.
// It converts the Error field to a string and excludes unexported fields.
func (t *Trace[T]) MarshalJSON() ([]byte, error) {
	// tool_calls is shadowed rather than written back to the receiver so
	// marshaling stays read-only; the override keeps the historical `[]`
	// (not `null`) for a trace that never recorded a call.
	toolCalls := t.ToolCalls
	if toolCalls == nil {
		toolCalls = []*ToolCall[T]{}
	}
	var errStr string
	if t.Error != nil {
		errStr = t.Error.Error()
	}
	return json.Marshal(struct {
		*traceAlias[T]
		ToolCalls []*ToolCall[T] `json:"tool_calls"`
		Error     string         `json:"error,omitempty"`
	}{(*traceAlias[T])(t), toolCalls, errStr})
}

// generateTraceID generates a unique trace ID
func generateTraceID() string {
	// Generate a random component
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		// Fallback to timestamp only if random generation fails
		return time.Now().Format("20060102-150405.000000")
	}
	// Format: YYYYMMDD-HHMMSS-RRRR where RRRR is random hex
	return fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), hex.EncodeToString(b))
}
