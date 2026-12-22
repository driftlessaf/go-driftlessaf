/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/chainguard-dev/clog"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/propagation"
)

// minProtocolVersion is the first protocol revision that defines the events
// extension.
const minProtocolVersion = "2026-07-28"

// maxListPages caps how many events/list pages List reads, so that a server
// whose cursors never end cannot hold the caller.
const maxListPages = 20

// ErrNotSupported reports a session whose server does not offer the events
// extension, or that did not negotiate a protocol revision that defines it.
var ErrNotSupported = errors.New("mcpevents: the server does not offer the events extension on this session")

// AddMethods registers events/list and events/poll on c, so that a [Client]
// can send them on c's sessions. Registering sends nothing.
func AddMethods(c *mcp.Client) error {
	if err := mcp.AddSendingCustomMethod[*ListEventsParams, *ListEventsResult](c, MethodList); err != nil {
		return err
	}
	return mcp.AddSendingCustomMethod[*PollEventsParams, *PollEventsResult](c, MethodPoll)
}

// ErrUnknownEventType reports a poll for an event type that the server does
// not list, or lists with x-mcp-header annotations that break the
// specification. The list it rests on can be up to 30 seconds old, because
// polls pause listing after a list that did not help. Before you give up a
// subscription, call [Client.List], which always asks the server.
var ErrUnknownEventType = errors.New("mcpevents: the server does not offer this event type")

// ErrListFailed reports a poll that was not sent because the events/list
// request it needed first failed. It does not carry the server's error code,
// which says nothing about the subscription. Call [Client.List] to read it.
var ErrListFailed = errors.New("mcpevents: listing event types before a poll failed")

// listPause is how long polls send no events/list after one that failed or
// did not help. Without it, every poll for a misspelled event name, or to a
// server that always answers CodeHeaderMismatch, would read all pages again.
const listPause = 30 * time.Second

// Client sends events requests on one MCP client session. It keeps the
// header annotations of the event types that List last returned, behind a
// mutex, so it is safe for concurrent use. Share one Client between the
// polls of a session: they then share its event types too.
type Client struct {
	session *mcp.ClientSession
	// timeout bounds each request, when positive.
	timeout time.Duration

	// now is time.Now, except in tests.
	now func() time.Time
	// listing holds a token while a poll lists the event types.
	listing chan struct{}

	mu sync.Mutex
	// bindings maps each event type that List last returned to the
	// Mcp-Param-* bindings of its input schema. It is nil until a List
	// succeeds.
	bindings map[string][]paramBinding
	// gen counts the Lists that succeeded.
	gen uint64
	// Until pausedUntil, polls send no events/list. listErr is the error of
	// the list that caused the pause, or nil if it succeeded but did not help.
	pausedUntil time.Time
	listErr     error
}

// defaultRequestTimeout bounds one events/list or events/poll request. A
// server answers both at once: it never holds a poll open to wait for events.
const defaultRequestTimeout = 30 * time.Second

// Option configures a [Client].
type Option func(*Client)

// WithRequestTimeout sets how long the Client waits for the answer to one
// request. The default is 30 seconds. List sends one request for each page.
// Zero or less leaves only the deadline of the caller's context.
func WithRequestTimeout(d time.Duration) Option {
	return func(c *Client) { c.timeout = d }
}

// NewClient returns a Client for session. It returns an error wrapping
// [ErrNotSupported] when the session negotiated a protocol revision older
// than 2026-07-28, or when its server did not list [ExtensionID] in its
// capabilities. The session's client must have the methods from
// [AddMethods], and its HTTP transport must go through [NewTransport].
func NewClient(session *mcp.ClientSession, opts ...Option) (*Client, error) {
	if session == nil {
		return nil, errors.New("mcpevents: nil session")
	}
	if err := checkSession(session.InitializeResult()); err != nil {
		return nil, err
	}
	c := &Client{
		session: session,
		timeout: defaultRequestTimeout,
		now:     time.Now,
		listing: make(chan struct{}, 1),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// checkSession returns an error wrapping ErrNotSupported unless res, a
// session's handshake result, negotiated 2026-07-28 or later and lists the
// extension with a settings object.
func checkSession(res *mcp.InitializeResult) error {
	if res == nil {
		return fmt.Errorf("%w: the session has no handshake result", ErrNotSupported)
	}
	// Revisions are dates in YYYY-MM-DD form, so they order as strings.
	if res.ProtocolVersion < minProtocolVersion {
		return fmt.Errorf("%w: protocol revision %q is older than %s", ErrNotSupported, res.ProtocolVersion, minProtocolVersion)
	}
	if res.Capabilities == nil {
		return fmt.Errorf("%w: the server sent no capabilities", ErrNotSupported)
	}
	if _, ok := res.Capabilities.Extensions[ExtensionID].(map[string]any); !ok {
		return fmt.Errorf("%w: the server does not list %s", ErrNotSupported, ExtensionID)
	}
	return nil
}

// List returns every event type the server offers, reading all pages of
// events/list. It fails when a page fails, when the server repeats a cursor,
// after 20 pages, or when the pages together are larger than 10 MiB, so it
// returns either the whole list or an error. It drops null entries, and, as
// the specification requires, event types whose input schema breaks the
// x-mcp-header rules; it logs a warning for each of those. The Client keeps
// the annotations of the result for later polls.
func (c *Client) List(ctx context.Context) ([]*EventType, error) {
	var types []*EventType
	bindings := make(map[string][]paramBinding)
	seen := make(map[string]struct{}, maxListPages)
	params := &ListEventsParams{}
	ctx = withRouting(ctx, routing{method: MethodList, left: newBudget()})
	for range maxListPages {
		res, err := call[*ListEventsParams, *ListEventsResult](ctx, c, MethodList, params)
		if err != nil {
			return nil, err
		}
		if err := checkResultType(res.ResultType); err != nil {
			return nil, fmt.Errorf("%s: %w", MethodList, err)
		}
		for _, t := range res.Events {
			if t == nil {
				continue
			}
			b, err := paramBindings(t.InputSchema)
			if err != nil {
				clog.WarnContext(ctx, "mcpevents: dropping an event type with invalid x-mcp-header annotations", "event", t.Name, "error", err)
				continue
			}
			types = append(types, t)
			bindings[t.Name] = b
		}
		if res.NextCursor == "" {
			c.mu.Lock()
			c.bindings = bindings
			c.gen++
			c.pausedUntil, c.listErr = time.Time{}, nil
			c.mu.Unlock()
			return types, nil
		}
		if _, ok := seen[res.NextCursor]; ok {
			return nil, fmt.Errorf("%s: the server repeated cursor %q", MethodList, res.NextCursor)
		}
		seen[res.NextCursor] = struct{}{}
		params = &ListEventsParams{Cursor: res.NextCursor}
	}
	return nil, fmt.Errorf("%s did not end within %d pages", MethodList, maxListPages)
}

// Poll sends one events/poll request for the subscription params describes.
// It puts params.Name in the Mcp-Name header, and each argument that the
// event type's input schema marks with x-mcp-header in an Mcp-Param-*
// header. It reads those marks from the event types of the last List, and
// calls List first when that List did not return params.Name.
//
// Poll sends nothing, and returns an error, when the server does not offer
// the event type or offers it with annotations List drops (the error wraps
// [ErrUnknownEventType]), or when a marked argument holds a value that a
// header cannot carry. When the server answers [CodeHeaderMismatch], Poll
// lists the event types again and, if the event type's annotations changed,
// sends the poll once more.
//
// Polls that need a list at the same time share one. After a list that fails
// or does not help, polls send no other for 30 seconds; calling List does. A
// poll whose list fails returns an error wrapping [ErrListFailed].
//
// Poll sends the W3C trace context of the span in ctx in the request's _meta,
// unless params.Meta already has a traceparent, so that the server's spans
// can join the caller's trace. It never sends baggage.
//
// It drops null entries from the result's Events. A JSON-RPC error from the
// server is returned as the MCP SDK reports it, so its code can be read with
// errors.AsType.
func (c *Client) Poll(ctx context.Context, params *PollEventsParams) (*PollEventsResult, error) {
	if params == nil {
		return nil, errors.New("mcpevents: nil poll params")
	}
	if params.Name == "" {
		return nil, errors.New("mcpevents: poll params have no event name")
	}
	bindings, gen, err := c.eventBindings(ctx, params.Name)
	if err != nil {
		return nil, err
	}
	res, err := c.poll(ctx, params, bindings)
	if !isHeaderMismatch(err) {
		return res, err
	}
	// The event type's annotations may have changed since the last List.
	// Retry only if they did: the same headers would fail again.
	if refreshErr := c.refresh(ctx, gen); refreshErr != nil {
		return nil, err
	}
	if fresh, _, ok := c.lookup(params.Name); ok && !sameBindings(bindings, fresh) {
		if res, err = c.poll(ctx, params, fresh); !isHeaderMismatch(err) {
			return res, err
		}
	}
	c.pauseListing(nil)
	return nil, err
}

// isHeaderMismatch reports whether err is the server's CodeHeaderMismatch.
func isHeaderMismatch(err error) bool {
	rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
	return ok && rpcErr.Code == CodeHeaderMismatch
}

// lookup returns the header bindings of the event type name, the generation
// they belong to, and whether the last List returned name.
func (c *Client) lookup(name string) (b []paramBinding, gen uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok = c.bindings[name]
	return b, c.gen, ok
}

// eventBindings returns the header bindings of the event type name, and the
// generation they belong to. It lists first when the last List did not
// return name.
func (c *Client) eventBindings(ctx context.Context, name string) ([]paramBinding, uint64, error) {
	b, gen, ok := c.lookup(name)
	if ok {
		return b, gen, nil
	}
	if err := c.refresh(ctx, gen); err != nil {
		if ctx.Err() != nil {
			return nil, 0, fmt.Errorf("%s %q: listing event types: %w", MethodPoll, name, err)
		}
		// Not wrapped: a code such as CodeForbidden would read as the
		// server's answer to the poll.
		return nil, 0, fmt.Errorf("%w: %q: %s", ErrListFailed, name, err.Error())
	}
	if b, gen, ok = c.lookup(name); ok {
		return b, gen, nil
	}
	c.pauseListing(nil)
	return nil, 0, fmt.Errorf("%w: %q", ErrUnknownEventType, name)
}

// refresh lists the event types on behalf of a poll that found generation
// gen of the bindings missing or out of date. Polls that need a list at the
// same time share one: each waits its turn, and sends nothing if another
// replaced gen meanwhile. While listing is paused, refresh sends nothing and
// returns the error of the list that caused the pause, if it failed.
func (c *Client) refresh(ctx context.Context, gen uint64) error {
	select {
	case c.listing <- struct{}{}:
		defer func() { <-c.listing }()
	case <-ctx.Done():
		return ctx.Err()
	}
	c.mu.Lock()
	replaced, paused, listErr := c.gen != gen, c.now().Before(c.pausedUntil), c.listErr
	c.mu.Unlock()
	switch {
	case replaced:
		return nil
	case paused:
		return listErr
	}
	// Bound the whole list, not only each page: a poll is waiting for it.
	listCtx := ctx
	if c.timeout > 0 {
		var cancel context.CancelFunc
		listCtx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	_, err := c.List(listCtx)
	if err != nil && ctx.Err() == nil {
		c.pauseListing(err)
	}
	return err
}

// pauseListing keeps polls from listing for listPause, after a list that
// failed with err or, when err is nil, that did not help. It does not extend
// a pause, so polls that keep coming cannot hold listing off for good.
func (c *Client) pauseListing(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now := c.now(); !now.Before(c.pausedUntil) {
		c.pausedUntil, c.listErr = now.Add(listPause), err
	}
}

// poll sends one events/poll request with the Mcp-Param-* headers that
// bindings give.
func (c *Client) poll(ctx context.Context, params *PollEventsParams, bindings []paramBinding) (*PollEventsResult, error) {
	headers, err := paramHeaders(bindings, params.Arguments)
	if err != nil {
		return nil, fmt.Errorf("%s %q: %w", MethodPoll, params.Name, err)
	}
	ctx = withRouting(ctx, routing{method: MethodPoll, name: params.Name, params: headers})
	res, err := call[*PollEventsParams, *PollEventsResult](ctx, c, MethodPoll, withTraceContext(ctx, params))
	if err != nil {
		return nil, err
	}
	if err := checkResultType(res.ResultType); err != nil {
		return nil, fmt.Errorf("%s %q: %w", MethodPoll, params.Name, err)
	}
	res.Events = slices.DeleteFunc(res.Events, func(o *Occurrence) bool { return o == nil })
	return res, nil
}

// withTraceContext returns a copy of params whose _meta carries the W3C trace
// context of ctx's span. It returns params itself when ctx has no valid span
// or when _meta already has a trace context. It leaves out baggage, whatever
// propagators the process registered: the server may belong to someone else.
func withTraceContext(ctx context.Context, params *PollEventsParams) *PollEventsParams {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	if _, ok := params.Meta["traceparent"]; ok || len(carrier) == 0 {
		return params
	}
	meta := make(mcp.Meta, len(params.Meta)+len(carrier))
	maps.Copy(meta, params.Meta)
	for k, v := range carrier {
		meta[k] = v
	}
	traced := *params
	traced.Meta = meta
	return &traced
}

// params is the constraint that mcp.CallCustomMethod puts on a method's
// parameters: a pointer to a struct that embeds mcp.ParamsBase.
type params[T any] interface {
	*T
	mcp.Params
}

// call sends one request on c's session, bounded by c's timeout.
func call[P params[T], R mcp.Result, T any](ctx context.Context, c *Client, method string, p P) (R, error) {
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	return mcp.CallCustomMethod[P, R](ctx, c.session, method, p)
}

// checkResultType refuses a result that is not complete. The events methods
// define no other result type.
func checkResultType(t string) error {
	if t == "" || t == "complete" {
		return nil
	}
	return fmt.Errorf("unexpected result type %q", t)
}
