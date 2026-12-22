/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpeventsreconciler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"github.com/chainguard-dev/clog"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// poll sends one poll of sub from cursor. It reports restarted when the server
// refused the cursor because the event type's schema changed, and the result
// therefore starts from now.
//
// Its error is an [endedError] when the server ended the subscription.
func (r *Reconciler) poll(ctx context.Context, sub subscription, cursor *string) (res *mcpevents.PollEventsResult, restarted bool, err error) {
	s, err := r.sessions.acquire(ctx)
	if errors.Is(err, mcpevents.ErrNotSupported) {
		return nil, false, &endedError{err: err, reason: "the server does not offer events"}
	}
	if err != nil {
		return nil, false, fmt.Errorf("open MCP session: %w", err)
	}
	broken := false
	defer func() {
		if err := r.sessions.release(s, broken); err != nil {
			clog.WarnContextf(ctx, "Closing the MCP session failed: %v", err)
		}
	}()

	params := &mcpevents.PollEventsParams{
		Name:      sub.Event,
		Arguments: sub.Arguments,
		Cursor:    cursor,
		MaxAgeMs:  sub.MaxAge.Milliseconds(),
		MaxEvents: sub.MaxEvents,
	}
	res, err = s.client.Poll(ctx, params)
	// Both of these can rest on an event type that changed since the client
	// listed it, so list again and poll once more.
	restarted = schemaChanged(err)
	if restarted || errors.Is(err, mcpevents.ErrUnknownEventType) {
		types, listErr := s.client.List(ctx)
		if listErr != nil {
			broken = connectionFailed(ctx, listErr)
			// The code of this error says nothing about the subscription.
			return nil, false, fmt.Errorf("list event types: %w", listErr)
		}
		offered := slices.ContainsFunc(types, func(t *mcpevents.EventType) bool { return t.Name == sub.Event })
		if offered {
			if restarted {
				clog.WarnContextf(ctx, "The schema of event type %q changed, starting subscription %q over", sub.Event, sub.Key)
				params.Cursor = nil
			}
			res, err = s.client.Poll(ctx, params)
		}
	}
	if err != nil {
		if reason := ended(err); reason != "" {
			return nil, false, &endedError{err: fmt.Errorf("poll event type %q: %w", sub.Event, err), reason: reason}
		}
		broken = connectionFailed(ctx, err)
		return nil, false, fmt.Errorf("poll event type %q: %w", sub.Event, err)
	}
	return res, restarted, nil
}

// endedError reports that the server ended a subscription. A
// [workqueue.DeadLetterError] does not wrap its cause, so Reconcile makes one
// only after it recorded the server's code.
type endedError struct {
	err    error
	reason string
}

func (e *endedError) Error() string { return e.err.Error() }
func (e *endedError) Unwrap() error { return e.err }

// ended returns why err ends a subscription, or "" when polling again can
// succeed.
func ended(err error) string {
	if errors.Is(err, mcpevents.ErrUnknownEventType) {
		return "the server does not offer the event type"
	}
	rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok {
		return ""
	}
	switch rpcErr.Code {
	case mcpevents.CodeForbidden:
		return "the server forbids the subscription"
	case mcpevents.CodeNotFound:
		return "the server does not offer the event type"
	case mcpevents.CodeUnsupported:
		return "the server does not support the subscription"
	case jsonrpc.CodeInvalidParams:
		return "the server refused the arguments"
	}
	return ""
}

// schemaChanged reports whether err ends a subscription because the event
// type's schema changed, after which it can start over.
func schemaChanged(err error) bool {
	rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok || rpcErr.Code != mcpevents.CodeUnsupported {
		return false
	}
	var data struct {
		Reason string `json:"reason"`
	}
	return json.Unmarshal(rpcErr.Data, &data) == nil && data.Reason == "schema_changed"
}

// connectionFailed reports whether err may mean that the session is no longer
// usable. The MCP SDK returns a *jsonrpc.Error when the server answered, and
// also when an HTTP request failed in a way that leaves the session usable,
// such as with status 503.
func connectionFailed(ctx context.Context, err error) bool {
	_, usable := errors.AsType[*jsonrpc.Error](err)
	return !usable && ctx.Err() == nil
}
