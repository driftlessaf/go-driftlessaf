/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import (
	"encoding/json"
	"math"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ExtensionID is the identifier of the events extension. A server that
// supports it lists it in its capabilities' extensions.
const ExtensionID = "io.modelcontextprotocol/events"

// Methods of the events extension that this package sends.
const (
	MethodList = "events/list"
	MethodPoll = "events/poll"
)

// CodeHeaderMismatch is the JSON-RPC error code that a Streamable HTTP server
// returns, with HTTP 400, when the Mcp-Name or an Mcp-Param-* header is
// missing or does not match the request body. The MCP specification defines
// it for every method, not only for events.
const CodeHeaderMismatch = mcp.CodeHeaderMismatch

// JSON-RPC error codes that the events extension defines. A server also uses
// -32602 (invalid params) for arguments that do not match an event type's
// input schema, and [CodeHeaderMismatch] for routing headers.
const (
	// CodeNotFound reports an unknown event name. Its data's kind field is
	// "event".
	CodeNotFound = -32023
	// CodeForbidden reports that the principal may not receive this event
	// with these arguments, or lost access to it.
	CodeForbidden = -32024
	// CodeResourceExhausted reports a server limit or quota. Its data's
	// limit field names it, and max may give the ceiling.
	CodeResourceExhausted = -32025
	// CodeUnsupported reports a well-formed request for something the server
	// does not support here. Its data's feature field names it, for example
	// "deliveryMode", or "inputSchema" with reason "schema_changed".
	CodeUnsupported = -32026
	// CodeCallbackEndpoint reports a webhook callback that failed
	// verification or could not be reached. Webhook delivery only.
	CodeCallbackEndpoint = -32027
)

// DeliveryMode is a way a server can deliver an event type's occurrences.
type DeliveryMode string

// Delivery modes. An event type lists one or more.
const (
	DeliveryPoll    DeliveryMode = "poll"
	DeliveryPush    DeliveryMode = "push"
	DeliveryWebhook DeliveryMode = "webhook"
)

// EventType describes one event type that a server offers, as events/list
// returns it.
type EventType struct {
	// Name identifies the event type in events/poll.
	Name string `json:"name"`
	// Title is an optional display name. Show Name when it is empty.
	Title string `json:"title,omitempty"`
	// Description says when the event occurs.
	Description string `json:"description"`
	// Delivery lists the modes the server offers for this event type.
	Delivery []DeliveryMode `json:"delivery"`
	// InputSchema is the JSON Schema of the arguments a subscription takes.
	InputSchema any `json:"inputSchema"`
	// PayloadSchema is the JSON Schema of an occurrence's Data.
	PayloadSchema any `json:"payloadSchema"`
	// Meta carries protocol and extension metadata.
	Meta mcp.Meta `json:"_meta,omitempty"`
}

// Occurrence is one event that a server delivers.
type Occurrence struct {
	// EventID identifies the upstream event. Within one subscription, an
	// occurrence with an EventID already seen is a duplicate.
	EventID string `json:"eventId"`
	// Name is the event type's name.
	Name string `json:"name"`
	// Timestamp is when the event occurred, in ISO 8601.
	Timestamp string `json:"timestamp"`
	// Data is the payload, which should match the event type's
	// PayloadSchema. It comes from the server and is untrusted.
	Data json.RawMessage `json:"data"`
	// Cursor is the subscription's position after this event, in push and
	// webhook delivery. A poll result carries its cursor on the result.
	Cursor *string `json:"cursor,omitempty"`
	// Meta carries protocol and extension metadata.
	Meta mcp.Meta `json:"_meta,omitempty"`
}

// ListEventsParams are the parameters of an events/list request.
type ListEventsParams struct {
	mcp.ParamsBase
	// Cursor asks for the page after a previous result's NextCursor.
	Cursor string `json:"cursor,omitempty"`
}

// ListEventsResult is one page of an events/list result.
type ListEventsResult struct {
	mcp.ResultBase
	// ResultType is "complete", or empty from a server that leaves it out.
	ResultType string `json:"resultType,omitempty"`
	// Events are the event types on this page.
	Events []*EventType `json:"events"`
	// NextCursor, when set, asks for another page.
	NextCursor string `json:"nextCursor,omitempty"`
}

// PollEventsParams are the parameters of an events/poll request. Each
// request carries one subscription: its event name and arguments, and the
// cursor of the last poll.
type PollEventsParams struct {
	mcp.ParamsBase
	// Name is the event type to poll.
	Name string `json:"name"`
	// Arguments are the subscription's arguments, as the event type's
	// InputSchema describes them. Each argument that the schema marks with
	// x-mcp-header must be a string, a boolean or an integer within
	// 2^53 - 1 of zero, because it also travels in an Mcp-Param-* header.
	// Proxies on the way can read and log those headers. The server chooses
	// which arguments to mark, so put no secret in any of them.
	Arguments map[string]any `json:"arguments,omitempty"`
	// Cursor is the Cursor of the last poll result. Nil starts from now: the
	// server returns no events and a cursor for later polls.
	Cursor *string `json:"cursor"`
	// MaxAgeMs, when positive, bounds a replay to events no older than this
	// many milliseconds. A server that skips events for it sets Truncated.
	MaxAgeMs int64 `json:"maxAgeMs,omitempty"`
	// MaxEvents, when positive, caps the events one result carries.
	MaxEvents int `json:"maxEvents,omitempty"`
}

// PollEventsResult is the result of an events/poll request.
type PollEventsResult struct {
	mcp.ResultBase
	// ResultType is "complete", or empty from a server that leaves it out.
	ResultType string `json:"resultType,omitempty"`
	// Events are the occurrences since the request's cursor, oldest first.
	Events []*Occurrence `json:"events"`
	// Cursor is the position to send on the next poll. Nil means the event
	// type has no replay: poll again with a nil cursor.
	Cursor *string `json:"cursor"`
	// Truncated reports that the server skipped events after the request's
	// cursor, for example because the cursor was older than the upstream
	// keeps. It is a gap, not an error.
	Truncated bool `json:"truncated"`
	// HasMore asks the client to poll again at once with Cursor. Nothing
	// stops a server from always setting it.
	HasMore bool `json:"hasMore"`
	// NextPollMs is how long the server asks the client to wait before the
	// next poll, when HasMore is false. The server can send any number, so
	// read it through [PollEventsResult.Wait].
	NextPollMs int64 `json:"nextPollMs"`
}

// DefaultPollFloor is the shortest wait between polls that the specification
// recommends.
const DefaultPollFloor = time.Second

// Wait returns how long to wait before the next poll: zero when HasMore is
// true, and otherwise NextPollMs, but at least floor. A floor of zero or
// less means [DefaultPollFloor].
//
// The floor keeps a faulty server from causing a tight loop. It does not
// apply while HasMore is true, so a caller must also limit how many times in
// a row it polls without a wait.
func (r *PollEventsResult) Wait(floor time.Duration) time.Duration {
	if r.HasMore {
		return 0
	}
	if floor <= 0 {
		floor = DefaultPollFloor
	}
	// Clamp first: a larger number of milliseconds overflows a Duration.
	ms := min(max(r.NextPollMs, 0), math.MaxInt64/int64(time.Millisecond))
	return max(floor, time.Duration(ms)*time.Millisecond)
}
