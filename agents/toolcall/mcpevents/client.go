/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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

// Client sends events requests on one MCP client session. It holds no state
// of its own beyond the session, so it is safe for concurrent use.
type Client struct {
	session *mcp.ClientSession
	// timeout bounds each request, when positive.
	timeout time.Duration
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
	c := &Client{session: session, timeout: defaultRequestTimeout}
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
// or after 20 pages, so it returns either the whole list or an error. It
// drops null entries.
func (c *Client) List(ctx context.Context) ([]*EventType, error) {
	var types []*EventType
	seen := make(map[string]struct{}, maxListPages)
	params := &ListEventsParams{}
	ctx = withRouting(ctx, routing{method: MethodList})
	for range maxListPages {
		res, err := call[*ListEventsParams, *ListEventsResult](ctx, c, MethodList, params)
		if err != nil {
			return nil, err
		}
		if err := checkResultType(res.ResultType); err != nil {
			return nil, fmt.Errorf("%s: %w", MethodList, err)
		}
		for _, t := range res.Events {
			if t != nil {
				types = append(types, t)
			}
		}
		if res.NextCursor == "" {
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

// Poll sends one events/poll request for the subscription params describes,
// with params.Name in the Mcp-Name header. It drops null entries from the
// result's Events. A JSON-RPC error from the server is returned as the MCP
// SDK reports it, so its code can be read with errors.AsType.
func (c *Client) Poll(ctx context.Context, params *PollEventsParams) (*PollEventsResult, error) {
	if params == nil {
		return nil, errors.New("mcpevents: nil poll params")
	}
	if params.Name == "" {
		return nil, errors.New("mcpevents: poll params have no event name")
	}
	ctx = withRouting(ctx, routing{method: MethodPoll, name: params.Name})
	res, err := call[*PollEventsParams, *PollEventsResult](ctx, c, MethodPoll, params)
	if err != nil {
		return nil, err
	}
	if err := checkResultType(res.ResultType); err != nil {
		return nil, fmt.Errorf("%s %q: %w", MethodPoll, params.Name, err)
	}
	res.Events = slices.DeleteFunc(res.Events, func(o *Occurrence) bool { return o == nil })
	return res, nil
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
