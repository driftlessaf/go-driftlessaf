/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/chainguard-dev/clog"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Limits on one events/poll result. A full result holds at most 8 MiB of
// payloads. The other limits keep the rest, whose characters can each take 6
// bytes in JSON, below the 10 MiB that a [Client] reads. A client that
// refused a result would ask for the same one again on every poll.
const (
	// maxPollEvents caps the events in one result.
	maxPollEvents = 32
	// maxPayloadBytes caps the JSON of one event's payload.
	maxPayloadBytes = 256 << 10
	// maxEventIDBytes caps the ID of one event.
	maxEventIDBytes = 1 << 10
	// maxCursorBytes caps the cursor of a result.
	maxCursorBytes = 16 << 10
)

const (
	// defaultNextPoll is the wait a result asks for when the source gives
	// none.
	defaultNextPoll = 30 * time.Second
	// sourceTimeout bounds a source's Authorize and Poll together. It is
	// shorter than a Client's default timeout, so the client gets an answer.
	sourceTimeout = 20 * time.Second
)

// ErrForbidden is the error with which a [Source] refuses a caller.
var ErrForbidden = errors.New("mcpevents: forbidden")

// Source is one event type that a server offers for poll delivery.
type Source struct {
	// Type describes the event type. Name, Description, InputSchema and
	// PayloadSchema are required. InputSchema must be the schema of an
	// object. Leave Delivery empty: poll is the only mode offered.
	//
	// InputSchema may mark arguments with x-mcp-header. Proxies can then
	// read those arguments, so do not mark one that may be sensitive.
	Type EventType

	// Authorize reports whether the caller may receive this event type with
	// these arguments. It is required, and runs on every poll before Poll
	// does: a poll subscription has no other point at which to end access.
	// Read the caller's verified token with auth.TokenInfoFromContext. For
	// an event type that is open to every caller, use [AllowAll].
	//
	// Return an error wrapping [ErrForbidden] to refuse the caller, which
	// ends its subscription. Any other error also fails the poll, but as an
	// internal error that the client retries, such as when the
	// authorization service cannot be reached.
	Authorize func(ctx context.Context, args map[string]any) error

	// Poll returns the events after a cursor. It is required. Every
	// subscriber calls it at each poll interval, so it must be a cheap read.
	//
	// A *jsonrpc.Error reaches the client as it is, for example one with
	// [CodeResourceExhausted]. Do not return one that came from another
	// server: its code would speak for this one. The client sees any other
	// error only as an internal error, and the server logs it.
	Poll func(ctx context.Context, req PollRequest) (*Page, error)
}

// AllowAll is a [Source.Authorize] for an event type that every caller of
// the server may receive.
func AllowAll(context.Context, map[string]any) error { return nil }

// PollRequest is one poll of a [Source].
type PollRequest struct {
	// Arguments match the event type's InputSchema, with its defaults
	// filled in. It is never nil.
	Arguments map[string]any
	// Cursor is the Page.Cursor of the subscription's last poll. Nil starts
	// from now: return no events and the current position. The client sends
	// it, so check it like any other input, and base no access decision on
	// it. For a cursor older than the source keeps, start from the oldest
	// event it has and set Page.Truncated.
	Cursor *string
	// NotBefore, when not zero, is the time of the oldest event the client
	// wants. The server drops older events from the page, so a source uses
	// it only to skip work.
	NotBefore time.Time
	// Limit is the most events the page may hold. It is at least 1.
	Limit int
}

// Page is a [Source]'s answer to one poll.
type Page struct {
	// Events are the events after the request's cursor, oldest first.
	Events []Event
	// Cursor is the position after the last event. Leave it nil on every
	// page of an event type that has no replay. A cursor over 16 KiB fails
	// the poll.
	Cursor *string
	// Truncated reports that events after the request's cursor were skipped.
	Truncated bool
	// HasMore reports that more events are ready after Cursor. The client
	// then polls again at once.
	HasMore bool
	// NextPoll asks the client to wait this long before the next poll. Raise
	// it to shed load. Zero means 30 seconds, and the least is one second.
	NextPoll time.Duration
}

// Event is one occurrence in a [Page].
type Event struct {
	// ID identifies the upstream event, so that a client can drop a
	// duplicate. Use the upstream's own identifier when it has one. It has
	// at most 1 KiB.
	ID string
	// Time is when the event occurred.
	Time time.Time
	// Data is the payload. It marshals to JSON that matches the event type's
	// PayloadSchema, of at most 256 KiB. Keep it to what identifies the
	// event: a client reads the rest with a tool, under that tool's own
	// authorization.
	Data any
}

// AddSources makes server answer events/list and events/poll for sources.
// It returns an error when a source is incomplete, when its input schema
// breaks the x-mcp-header rules, or when two sources share a name. Call it
// once for a server: a second call replaces the sources of the first.
//
// The server must also list [ExtensionID] in its capabilities, and its
// Streamable HTTP handler must go through [NewHandler].
// mcpserver.WithEvents and mcpserver.NewHTTPHandler do both.
func AddSources(server *mcp.Server, sources ...Source) error {
	set := &sourceSet{byName: make(map[string]*source, len(sources))}
	for _, s := range sources {
		src, err := newSource(s)
		if err != nil {
			return fmt.Errorf("mcpevents: event type %q: %w", s.Type.Name, err)
		}
		if _, dup := set.byName[s.Type.Name]; dup {
			return fmt.Errorf("mcpevents: event type %q: added twice", s.Type.Name)
		}
		set.byName[s.Type.Name] = src
		set.types = append(set.types, &src.Type)
	}
	if err := mcp.AddReceivingCustomMethod(server, MethodList, set.list); err != nil {
		return err
	}
	if err := mcp.AddReceivingCustomMethod(server, MethodPoll, set.poll); err != nil {
		return err
	}
	server.AddReceivingMiddleware(passRequest)
	return nil
}

// source is a Source that is ready to serve.
type source struct {
	Source
	schema   *jsonschema.Resolved
	bindings []paramBinding
}

// newSource checks s and prepares its input schema.
func newSource(s Source) (*source, error) {
	switch {
	case s.Type.Name == "":
		return nil, errors.New("no name")
	case s.Type.Description == "":
		return nil, errors.New("no description")
	case s.Type.InputSchema == nil:
		return nil, errors.New("no input schema")
	case s.Type.PayloadSchema == nil:
		return nil, errors.New("no payload schema")
	case s.Authorize == nil:
		return nil, errors.New("no Authorize: use AllowAll for an event type that is open to every caller")
	case s.Poll == nil:
		return nil, errors.New("no Poll")
	}
	for _, mode := range s.Type.Delivery {
		if mode != DeliveryPoll {
			return nil, fmt.Errorf("delivery mode %q is not supported", mode)
		}
	}
	s.Type.Delivery = []DeliveryMode{DeliveryPoll}

	// Keep the schemas as JSON, so that later changes to the caller's values
	// cannot part what the server lists from what it checks.
	input, err := json.Marshal(s.Type.InputSchema)
	if err != nil {
		return nil, fmt.Errorf("encoding the input schema: %w", err)
	}
	payload, err := json.Marshal(s.Type.PayloadSchema)
	if err != nil {
		return nil, fmt.Errorf("encoding the payload schema: %w", err)
	}
	s.Type.InputSchema, s.Type.PayloadSchema = json.RawMessage(input), json.RawMessage(payload)

	var schema jsonschema.Schema
	if err := json.Unmarshal(input, &schema); err != nil {
		return nil, fmt.Errorf("input schema: %w", err)
	}
	if schema.Type != "object" {
		return nil, fmt.Errorf("input schema has type %q, not object", schema.Type)
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	if err != nil {
		return nil, fmt.Errorf("input schema: %w", err)
	}
	bindings, err := paramBindings(s.Type.InputSchema)
	if err != nil {
		return nil, fmt.Errorf("input schema: %w", err)
	}
	return &source{Source: s, schema: resolved, bindings: bindings}, nil
}

// sourceSet answers the events methods of one server.
type sourceSet struct {
	types  []*EventType
	byName map[string]*source
}

func (s *sourceSet) list(_ context.Context, _ *mcp.ServerSession, params *ListEventsParams) (*ListEventsResult, error) {
	if params == nil {
		params = &ListEventsParams{}
	}
	if err := checkRevision(params.GetMeta(), MethodList); err != nil {
		return nil, err
	}
	// Every event type fits on one page, so no cursor is valid.
	if params.Cursor != "" {
		return nil, invalidParams("unknown cursor")
	}
	return &ListEventsResult{ResultType: "complete", Events: slices.Clone(s.types)}, nil
}

func (s *sourceSet) poll(ctx context.Context, _ *mcp.ServerSession, params *PollEventsParams) (*PollEventsResult, error) {
	if params == nil {
		params = &PollEventsParams{}
	}
	if err := checkRevision(params.GetMeta(), MethodPoll); err != nil {
		return nil, err
	}
	// Nil on a transport other than HTTP, which has no headers to check.
	header := requestHeader(ctx)
	if header != nil {
		if err := checkNameHeader(header, params.Name); err != nil {
			return nil, refuseHeaders(ctx, err)
		}
	}
	src, ok := s.byName[params.Name]
	if !ok {
		return nil, &jsonrpc.Error{
			Code:    CodeNotFound,
			Message: fmt.Sprintf("unknown event %q", params.Name),
			Data:    json.RawMessage(`{"kind":"event"}`),
		}
	}
	args := params.Arguments
	if args == nil {
		args = make(map[string]any)
	}
	if header != nil {
		want, err := paramHeaders(src.bindings, args)
		if err != nil {
			return nil, invalidParams(err.Error())
		}
		if err := checkParamHeaders(header, src.bindings, args, want); err != nil {
			return nil, refuseHeaders(ctx, err)
		}
	}
	if err := src.schema.ApplyDefaults(&args); err != nil {
		return nil, invalidParams(err.Error())
	}
	if err := src.schema.Validate(args); err != nil {
		return nil, invalidParams(err.Error())
	}
	return src.answer(ctx, params, args)
}

// answer authorizes a poll whose arguments are valid, and runs it.
func (s *source) answer(ctx context.Context, params *PollEventsParams, args map[string]any) (*PollEventsResult, error) {
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	if err := s.Authorize(ctx, args); err != nil {
		if errors.Is(err, ErrForbidden) {
			return nil, &jsonrpc.Error{Code: CodeForbidden, Message: "Forbidden"}
		}
		return nil, s.internal(ctx, "authorizing a poll failed", err)
	}
	req := PollRequest{Arguments: args, Cursor: params.Cursor, Limit: maxPollEvents}
	if params.MaxEvents > 0 {
		req.Limit = min(params.MaxEvents, maxPollEvents)
	}
	// From now on, there is nothing to replay.
	if params.Cursor != nil && params.MaxAgeMs > 0 {
		// Clamp first: a larger number of milliseconds overflows a Duration.
		ms := min(params.MaxAgeMs, math.MaxInt64/int64(time.Millisecond))
		req.NotBefore = time.Now().Add(-time.Duration(ms) * time.Millisecond)
	}
	page, err := s.Poll(ctx, req)
	if err != nil {
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); ok {
			return nil, rpcErr
		}
		return nil, s.internal(ctx, "polling a source failed", err)
	}
	if page == nil {
		return nil, s.internal(ctx, "polling a source failed", errors.New("the source returned no page"))
	}
	// Dropping it would restart the subscription from now, without a gap.
	if page.Cursor != nil && len(*page.Cursor) > maxCursorBytes {
		return nil, s.internal(ctx, "polling a source failed", fmt.Errorf("the source returned a cursor of %d bytes, more than %d", len(*page.Cursor), maxCursorBytes))
	}
	return s.result(ctx, req, page), nil
}

// internal logs err and returns the error the client sees in its place: the
// text of err may name hosts or queries that are not the client's to know.
func (s *source) internal(ctx context.Context, msg string, err error) error {
	clog.ErrorContext(ctx, "mcpevents: "+msg, "event", s.Type.Name, "error", err)
	return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "internal error"}
}

// result converts page to the answer for req. It leaves out each event that
// the answer cannot carry and reports a gap instead. An error would come
// back on every poll from the same cursor, and hold the subscription there.
func (s *source) result(ctx context.Context, req PollRequest, page *Page) *PollEventsResult {
	res := &PollEventsResult{
		ResultType: "complete",
		Events:     make([]*Occurrence, 0, min(len(page.Events), req.Limit)),
		Cursor:     page.Cursor,
		Truncated:  page.Truncated,
		HasMore:    page.HasMore,
		NextPollMs: nextPollMs(page.NextPoll),
	}
	events := page.Events
	// A nil cursor starts from now, so nothing has happened yet. An event
	// type without replay has no other cursor: its events pass.
	if req.Cursor == nil && page.Cursor != nil && len(events) > 0 {
		clog.WarnContext(ctx, "mcpevents: dropping events from a first poll", "event", s.Type.Name, "count", len(events))
		events = nil
	}
	for i, e := range events {
		if e.Time.Before(req.NotBefore) {
			res.Truncated = true
			continue
		}
		if len(res.Events) == req.Limit {
			clog.WarnContext(ctx, "mcpevents: dropping events over the limit of a poll", "event", s.Type.Name, "limit", req.Limit, "count", len(events)-i)
			res.Truncated = true
			break
		}
		o, err := s.occurrence(e)
		if err != nil {
			clog.WarnContext(ctx, "mcpevents: dropping an event", "event", s.Type.Name, "id", e.ID[:min(len(e.ID), maxEventIDBytes)], "error", err)
			res.Truncated = true
			continue
		}
		res.Events = append(res.Events, o)
	}
	return res
}

// occurrence converts e to its wire form.
func (s *source) occurrence(e Event) (*Occurrence, error) {
	if e.ID == "" {
		return nil, errors.New("the event has no ID")
	}
	if len(e.ID) > maxEventIDBytes {
		return nil, fmt.Errorf("the ID has %d bytes, more than %d", len(e.ID), maxEventIDBytes)
	}
	if e.Time.IsZero() {
		return nil, errors.New("the event has no time")
	}
	data, err := json.Marshal(e.Data)
	if err != nil {
		return nil, fmt.Errorf("encoding the payload: %w", err)
	}
	if len(data) > maxPayloadBytes {
		return nil, fmt.Errorf("the payload has %d bytes, more than %d", len(data), maxPayloadBytes)
	}
	return &Occurrence{
		EventID:   e.ID,
		Name:      s.Type.Name,
		Timestamp: e.Time.UTC().Format(time.RFC3339Nano),
		Data:      data,
	}, nil
}

// nextPollMs returns the wait d in milliseconds, rounded up, with the
// default for zero and the floor that clients apply.
func nextPollMs(d time.Duration) int64 {
	d = max(cmp.Or(d, defaultNextPoll), DefaultPollFloor)
	ms := d.Milliseconds()
	if d%time.Millisecond != 0 {
		ms++
	}
	return ms
}

// checkRevision refuses an events method on a protocol revision that does
// not define the extension, as a server without it would. From 2026-07-28
// on, every request names its revision in _meta.
func checkRevision(meta mcp.Meta, method string) error {
	// Revisions are dates in YYYY-MM-DD form, so they order as strings.
	if v, _ := meta[mcp.MetaKeyProtocolVersion].(string); v < minProtocolVersion {
		return &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: fmt.Sprintf("method not found: %q", method)}
	}
	return nil
}

func invalidParams(msg string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: msg}
}

// requestKey is the context key under which passRequest gives a method
// handler the HTTP headers and the ID of its request.
type requestKey struct{}

type requestInfo struct {
	header http.Header
	id     jsonrpc.ID
}

// passRequest is server middleware that puts an events/poll request's HTTP
// headers and ID in the context. The MCP SDK gives them to middleware, but
// not to the handler of a custom method.
func passRequest(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if extra := req.GetExtra(); method == MethodPoll && extra != nil {
			ctx = context.WithValue(ctx, requestKey{}, requestInfo{header: extra.Header, id: req.GetID()})
		}
		return next(ctx, method, req)
	}
}

// requestHeader returns the HTTP headers of the request, or nil when it did
// not come over HTTP.
func requestHeader(ctx context.Context) http.Header {
	info, _ := ctx.Value(requestKey{}).(requestInfo)
	return info.header
}
