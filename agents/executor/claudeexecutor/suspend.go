/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package claudeexecutor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"chainguard.dev/driftlessaf/agents/checkpoint"
	agentexecutor "chainguard.dev/driftlessaf/agents/executor"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
	"chainguard.dev/driftlessaf/agents/toolcall/claudetool"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/chainguard-dev/clog"
)

// suspendProviderName is the checkpoint.Envelope.Provider value stamped by this
// executor. It names the executor backend that produced ProviderState (an
// anthropic.MessageNewParams JSON blob), NOT the serving provider (Vertex vs
// the first-party API) — a resume must reconstruct an Anthropic request
// regardless of which backend serves it.
const suspendProviderName = checkpoint.ProviderAnthropic

// SuspendProvider constructs the tool definition for the held-out ask-a-friend
// suspend tool. It mirrors SubmitResultProvider's shape (a constructor that can
// fail) so callers wire suspension the same way they wire the terminal submit
// tool.
type SuspendProvider func() (anthropic.ToolParam, error)

// WithSuspendTool registers the ask-a-friend suspend tool advertised to the model.
// When the model calls it, Execute halts after the turn quiesces (every sibling
// tool call has produced its real tool_result) and returns a
// *checkpoint.Suspension — an error value carrying the full envelope needed to
// resume later — instead of a Response.
//
// This is fully opt-in: without WithSuspendTool the suspend tool is never
// advertised, isSuspend is always false, and Execute's behavior is byte-for-byte
// unchanged. The suspend tool name must differ from the terminal submit tool's
// name (validated at construction) and from every caller-registered tool
// (validated in Execute, where the run's tool map is known); a collision would
// make dispatch ambiguous or silently drop the pause.
func WithSuspendTool[Request promptbuilder.Bindable, Response any](provider SuspendProvider) Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		if provider == nil {
			return errors.New("suspend tool provider cannot be nil")
		}
		def, err := provider()
		if err != nil {
			return err
		}
		if def.Name == "" {
			return errors.New("suspend tool definition must have a name")
		}
		e.suspendTool = &def
		return nil
	}
}

// WithSuspendOnSubmit makes an accepted submission pause the conversation
// instead of ending it, for a caller that reviews the work and may send it
// back: the model keeps its context, where a fresh Execute would start over.
//
// When the submit tool commits a result (its validators passed), Execute
// returns that Response together with a *checkpoint.Suspension error with
// Reason checkpoint.ReasonSubmitted, whose one pending call is the submit
// call. Read the submission from the Response, not from the call's
// InputJSON: that is the model's raw input, which the submit tool may have
// repaired before validating it. ResumeWithResults (ResultResumer) continues
// the conversation with the caller's review as the submit call's tool
// result; Resume would frame it as a human's answer instead. The
// conversation then runs to the next submission or ask, and a resumed run
// returns a submission the same way. These suspensions are not questions for
// a human, so a caller parks them itself rather than through the suspend
// package's Coordinator.
//
// Such a run never ends with a Response and a nil error: a regular tool
// writing a result through its result pointer does not end it either. Only
// the turn's first submission is reviewed; a second gets an error result,
// and a suspend-tool call in the same turn is answered as not asked. A
// submission on the last turn of the budget parks with no turns left, so it
// cannot be resumed; leave room in WithMaxTurns for the rounds a review may
// send back.
//
// The option requires a submit tool (WithSubmitResultProvider). It is part of
// the resume config digest, so an envelope parked with it does not resume on
// an executor without it.
func WithSuspendOnSubmit[Request promptbuilder.Bindable, Response any]() Option[Request, Response] {
	return func(e *executor[Request, Response]) error {
		e.suspendOnSubmit = true
		return nil
	}
}

// buildSubmitSuspension is buildSuspension for an accepted submission under
// WithSuspendOnSubmit: the same envelope, with the submit call pending and
// Reason checkpoint.ReasonSubmitted.
func (e *executor[Request, Response]) buildSubmitSuspension(
	params anthropic.MessageNewParams,
	tools map[string]claudetool.Metadata[Response],
	turn int,
	submitCall anthropic.ToolUseBlock,
	traceID string,
	state loopState,
) (*checkpoint.Suspension, error) {
	susp, err := e.buildSuspension(params, tools, turn, submitCall, traceID, state)
	if err != nil {
		return nil, err
	}
	// The ask-a-friend constructor derives a question from the call's input;
	// a submission carries none.
	susp.Reason, susp.Question = checkpoint.ReasonSubmitted, ""
	return susp, nil
}

// extraSubmissionResult answers a submission after the first in one turn
// under WithSuspendOnSubmit: only the first is reviewed.
func extraSubmissionResult(id string) anthropic.ContentBlockParamUnion {
	return anthropic.ContentBlockParamUnion{
		OfToolResult: &anthropic.ToolResultBlockParam{
			ToolUseID: id,
			IsError:   anthropic.Bool(true),
			Content: []anthropic.ToolResultBlockParamContentUnion{{
				OfText: &anthropic.TextBlockParam{
					Text: `{"error":"only one submission per turn is reviewed; an earlier submit call in this turn is the one under review"}`,
				},
			}},
		},
	}
}

// extraAskResult answers a suspend-tool call after the first in one turn. Its
// question was never sent, and the model must know that: an answer to the
// first question does not decide this one.
func extraAskResult(id string) anthropic.ContentBlockParamUnion {
	return anthropic.ContentBlockParamUnion{
		OfToolResult: &anthropic.ToolResultBlockParam{
			ToolUseID: id,
			Content: []anthropic.ToolResultBlockParamContentUnion{{
				OfText: &anthropic.TextBlockParam{
					Text: `{"status":"not_asked","reason":"only one question per turn can be sent, and this one was not sent; ask it again in a later turn if you still need an answer"}`,
				},
			}},
		},
	}
}

// notAskedResult answers a suspend-tool call that a suspending submission in
// the same turn overtook. The question was never sent, and the model must
// know that, since its conversation continues.
func notAskedResult(id string) anthropic.ContentBlockParamUnion {
	return anthropic.ContentBlockParamUnion{
		OfToolResult: &anthropic.ToolResultBlockParam{
			ToolUseID: id,
			Content: []anthropic.ToolResultBlockParamContentUnion{{
				OfText: &anthropic.TextBlockParam{
					Text: `{"status":"not_asked","reason":"you submitted in the same turn, so the question was not sent; ask again if you still need an answer"}`,
				},
			}},
		},
	}
}

// suspendToolName returns the configured ask-a-friend suspend tool's name, or ""
// when WithSuspendTool was not applied. Symmetric with submitToolName.
func (e *executor[Request, Response]) suspendToolName() string {
	if e.suspendTool == nil {
		return ""
	}
	return e.suspendTool.Name
}

// buildSuspension assembles the checkpoint.Suspension returned when the model
// calls the suspend tool. params is the request as it stands at the pause point
// — the assistant tool_use message plus the siblings' real tool_results, with
// the suspend call left unanswered — captured verbatim as ProviderState so a
// resume can rebuild the exact Anthropic request. suspendCall is the tool_use
// block that triggered the pause; its provider-assigned ID is persisted so
// resume pairs the human answer back to this exact call rather than re-deriving
// it from the tool name.
func (e *executor[Request, Response]) buildSuspension(
	params anthropic.MessageNewParams,
	tools map[string]claudetool.Metadata[Response],
	turn int,
	suspendCall anthropic.ToolUseBlock,
	traceID string,
	state loopState,
) (*checkpoint.Suspension, error) {
	providerState, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("marshal provider state: %w", err)
	}
	loopStateJSON, err := state.marshal()
	if err != nil {
		return nil, fmt.Errorf("marshal loop state: %w", err)
	}

	// ConfigDigest is taken over the turn-invariant request prefix (tools,
	// system, sampling) — exactly the configuration a resume must match to
	// replay safely. buildStaticParams leaves Messages unset, so the digest is
	// stable across turns and independent of the growing conversation.
	digest, err := e.configDigest(tools)
	if err != nil {
		return nil, err
	}

	// NewAskAFriendSuspension stamps the schema version, the shared reason, and
	// the clamped remaining-turn budget; this executor supplies only the
	// provider-typed pieces. The parked turn index lives in Envelope.Turn and
	// Resume re-enters the loop at Turn+1; LoopState carries the per-run
	// counters that must survive the pause.
	return checkpoint.NewAskAFriendSuspension(suspendProviderName, e.modelName, digest, turn, e.maxTurns,
		checkpoint.PendingToolCall{
			ID:        suspendCall.ID,
			Name:      suspendCall.Name,
			InputJSON: normalizeToolUseInput(suspendCall.Input),
		}, providerState, loopStateJSON, traceID), nil
}

// maxTurnsError is the error a run that spent its turn budget returns. It
// carries the conversation as it stood after turn, the last turn that ran, so
// a caller can continue it at a larger budget. Every turn that does not end
// the run closes on a user message (tool results or a nudge), so the captured
// request is ready to send as it is. budget is the run's own budget, which the
// error reports.
//
// A conversation that cannot be captured costs only the continuation: the
// run's outcome is the exhaustion either way, so the error then carries none.
//
// The capture marshals the whole request and digests the config on every
// exhaustion, whether or not the caller continues. That cost is accepted: it
// is small next to the run that spent its budget, and a lazy capture would
// have to keep the run's mutable state alive past its return.
func (e *executor[Request, Response]) maxTurnsError(
	ctx context.Context,
	params anthropic.MessageNewParams,
	tools map[string]claudetool.Metadata[Response],
	turn, budget int,
	traceID string,
	state loopState,
) error {
	exhausted := &agentexecutor.MaxTurnsError{Turns: budget}
	env, err := e.exhaustedEnvelope(params, tools, turn, traceID, state)
	if err != nil {
		clog.WarnContext(ctx, "the exhausted conversation could not be captured; it cannot be continued", "error", err)
		return exhausted
	}
	exhausted.Continuation = env
	return exhausted
}

// interruptedError is the error a run whose context ended returns: err, the
// error it stopped with, carrying the conversation as it stood after turn,
// the last whole turn. A turn that ran is closed on a user message, so the
// interrupted turn left at most an assistant message whose calls have no
// results, and that message is dropped. Its calls may have run; the
// continued conversation asks the model again from the turn before.
//
// No turn finished when turn is negative, and the error carries nothing to
// continue, as it does when the conversation cannot be captured.
func (e *executor[Request, Response]) interruptedError(
	ctx context.Context,
	err error,
	params anthropic.MessageNewParams,
	tools map[string]claudetool.Metadata[Response],
	turn int,
	traceID string,
	state loopState,
) error {
	interrupted := &agentexecutor.InterruptedError{Err: err}
	if turn < 0 {
		return interrupted
	}
	if n := len(params.Messages); n > 0 && params.Messages[n-1].Role == anthropic.MessageParamRoleAssistant {
		params.Messages = params.Messages[:n-1]
	}
	env, cerr := e.exhaustedEnvelope(params, tools, turn, traceID, state)
	if cerr != nil {
		clog.WarnContext(ctx, "the interrupted conversation could not be captured; it cannot be continued", "error", cerr)
		return interrupted
	}
	env.Reason = checkpoint.ReasonInterrupted
	interrupted.Continuation = env
	return interrupted
}

// exhaustedEnvelope captures an exhausted conversation in the envelope shape
// Resume reads: the same provider state, loop state and config digest a
// suspension carries, with no pending call and no remaining budget.
func (e *executor[Request, Response]) exhaustedEnvelope(
	params anthropic.MessageNewParams,
	tools map[string]claudetool.Metadata[Response],
	turn int,
	traceID string,
	state loopState,
) (*checkpoint.Envelope, error) {
	providerState, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("marshal provider state: %w", err)
	}
	loopStateJSON, err := state.marshal()
	if err != nil {
		return nil, fmt.Errorf("marshal loop state: %w", err)
	}
	digest, err := e.configDigest(tools)
	if err != nil {
		return nil, err
	}
	return &checkpoint.Envelope{
		Version:       checkpoint.EnvelopeVersion,
		Provider:      suspendProviderName,
		Model:         e.modelName,
		ConfigDigest:  digest,
		Turn:          turn,
		Reason:        checkpoint.ReasonTurnsExhausted,
		ProviderState: providerState,
		LoopState:     loopStateJSON,
		TraceID:       traceID,
	}, nil
}

// configDigest digests the turn-invariant request prefix (tools, system,
// sampling) that a resume must match to replay safely. The prefix is built
// without a cache TTL, so the digest does not depend on it: the TTL changes
// what a request costs, not what the model sees, and Resume re-stamps the
// restored prefix with the live TTL. Because an unset TTL is omitted from the
// marshaled markers, envelopes from executors without WithCacheTTL keep the
// digest they were parked with.
//
// WithSuspendOnSubmit changes what a resumed conversation's submit does, so it
// joins the digest. Only executors with the option digest the flag, so
// envelopes from executors without it keep resuming.
func (e *executor[Request, Response]) configDigest(tools map[string]claudetool.Metadata[Response]) (string, error) {
	staticParams, _, _, err := e.buildStaticParams(tools, "")
	if err != nil {
		return "", fmt.Errorf("build static params for digest: %w", err)
	}
	if e.suspendOnSubmit {
		return checkpoint.DigestJSON(struct {
			Params          anthropic.MessageNewParams `json:"params"`
			SuspendOnSubmit bool                       `json:"suspend_on_submit"`
		}{Params: staticParams, SuspendOnSubmit: true})
	}
	return checkpoint.DigestJSON(staticParams)
}

// loopState is the executor-loop bookkeeping a suspension (or an exhausted
// run's continuation) carries so the conversation, once it runs again,
// continues the run's per-run bounds instead of restarting them.
// The turn index is not here: the envelope carries it as Envelope.Turn.
type loopState struct {
	// TruncatedToolCalls is the run's count of turns the output cap cut off
	// mid tool call, bounded by truncatedToolCallRetries.
	TruncatedToolCalls int `json:"truncated_tool_calls,omitempty"`
}

// loopStateKey is the envelope key the executor's state sits under: the
// provider name the envelope already carries, so the executor has one name.
// Namespacing lets decodeLoopState tell the executor's own record from a
// foreign object a caller wrote into LoopState, which would otherwise decode
// to zero counts without a word.
const loopStateKey = suspendProviderName

// marshal encodes the state for the envelope, or nil when nothing is set, so
// a run that never tripped a bound seals the same envelope it always did.
func (s loopState) marshal() (json.RawMessage, error) {
	if s == (loopState{}) {
		return nil, nil
	}
	return json.Marshal(map[string]loopState{loopStateKey: s})
}

// decodeLoopState reads a resumed envelope's loop state. An envelope sealed
// before any state was carried has none, and resumes with zero counts. A
// non-empty object without the executor's key was written by someone else;
// it resumes with zero counts too, but says so, since the per-run bounds
// the state carries restart from that point.
func decodeLoopState(ctx context.Context, raw json.RawMessage) (loopState, error) {
	if len(raw) == 0 {
		return loopState{}, nil
	}
	var wrapped map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return loopState{}, fmt.Errorf("resume: unmarshal loop state: %w", err)
	}
	own, ok := wrapped[loopStateKey]
	if !ok {
		clog.WarnContext(ctx, "the envelope's loop state carries no record under the executor's key; a caller replaced it, and the run's per-run bounds restart from here",
			"keys", slices.Sorted(maps.Keys(wrapped)))
		return loopState{}, nil
	}
	var s loopState
	if err := json.Unmarshal(own, &s); err != nil {
		return s, fmt.Errorf("resume: unmarshal loop state: %w", err)
	}
	return s, nil
}
