/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
)

// Headers of the Streamable HTTP transport that route a request.
const (
	methodHeader = "Mcp-Method"
	nameHeader   = "Mcp-Name"
)

// eventsPrefix starts the name of every method of the events extension.
const eventsPrefix = "events/"

// maxResponseBytes caps the body of one events/poll response, and of all the
// pages of one List together, which are in memory at once. The MCP SDK reads
// a JSON response whole, so without a cap a server could exhaust the memory
// of a process that polls it.
const maxResponseBytes = 10 << 20

// routingKey is the context key under which a Client passes a request's
// routing to the transport.
type routingKey struct{}

// routing holds the header values for one events/* request.
type routing struct {
	// method is the JSON-RPC method, which the MCP SDK also puts in the
	// Mcp-Method header. The transport sets headers only on a request whose
	// Mcp-Method matches it.
	method string
	// name is the event name for the Mcp-Name header. It is empty for
	// events/list, which has none.
	name string
	// params are the Mcp-Param-* headers, keyed by full header name, with
	// their values already encoded.
	params map[string]string
	// left, when set, is how many bytes the responses may still give. The
	// pages of a list share one.
	left *atomic.Int64
}

// withRouting returns ctx carrying r for the transport.
func withRouting(ctx context.Context, r routing) context.Context {
	return context.WithValue(ctx, routingKey{}, r)
}

// NewTransport returns an [http.RoundTripper] that adds the Mcp-Name and
// Mcp-Param-* headers to the events/poll requests a [Client] sends, and fails
// the read of an events/* response body after 10 MiB, also when the MCP SDK
// resumes its stream. It passes every other request to base unchanged. A nil
// base means [http.DefaultTransport]. It is safe for concurrent use when base
// is.
//
// Put it in the HTTPClient of the session's
// [mcp.StreamableClientTransport]. mcpclient.Connect does.
func NewTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &transport{base: base}
}

// transport sets the routing headers that a Client passes in a request's
// context, and caps the responses to events/* requests.
type transport struct {
	base http.RoundTripper
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	method := req.Header.Get(methodHeader)
	// The context reaches every HTTP request the call makes. All of them get
	// the cap: the GET with which the MCP SDK resumes an interrupted stream
	// has no Mcp-Method, but carries the answer. Only the events/* request
	// itself gets the headers.
	r, inCall := req.Context().Value(routingKey{}).(routing)
	if !inCall && !strings.HasPrefix(method, eventsPrefix) {
		return t.base.RoundTrip(req)
	}
	if r.name != "" && method == r.method {
		req = req.Clone(req.Context())
		req.Header.Set(nameHeader, encodeHeaderValue(r.name))
		for k, v := range r.params {
			req.Header.Set(k, v)
		}
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	left := r.left
	if left == nil {
		left = newBudget()
	}
	resp.Body = &cappedBody{ReadCloser: resp.Body, left: left}
	return resp, nil
}

// newBudget returns a count of maxResponseBytes for a routing or a body.
func newBudget() *atomic.Int64 {
	left := new(atomic.Int64)
	left.Store(maxResponseBytes)
	return left
}

// cappedBody is a response body whose reads fail once left bytes were read
// and it holds more.
type cappedBody struct {
	io.ReadCloser
	// left is how many bytes the body may still give, or negative past the
	// cap. It is atomic because the MCP SDK may still drain one page's body
	// when it reads the next.
	left *atomic.Int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	left := b.left.Load()
	if left < 0 {
		return 0, errTooLarge
	}
	// Ask for one byte more than is left, to tell a body that ends at the cap
	// from one that goes on.
	if int64(len(p)) > left+1 {
		p = p[:left+1]
	}
	n, err := b.ReadCloser.Read(p)
	if int64(n) > left {
		b.left.Store(-1)
		return int(left), errTooLarge
	}
	b.left.Add(-int64(n))
	return n, err
}

// errTooLarge fails the read of a response past the cap.
var errTooLarge = fmt.Errorf("mcpevents: the server sent more than %d bytes", maxResponseBytes)

// Markers of a Base64-wrapped header value.
const (
	base64Prefix = "=?base64?"
	base64Suffix = "?="
)

// encodeHeaderValue returns s as the Streamable HTTP transport carries a
// name in a header: as is when it is visible ASCII or spaces inside, and
// otherwise Base64-wrapped as =?base64?...?=. A value that already looks
// wrapped is wrapped again, so the server does not decode it.
func encodeHeaderValue(s string) string {
	if needsBase64(s) {
		return base64Prefix + base64.StdEncoding.EncodeToString([]byte(s)) + base64Suffix
	}
	return s
}

// needsBase64 reports whether s cannot travel as a plain header value: it
// has a byte outside printable ASCII, leading or trailing white space, or
// the Base64 markers around it.
func needsBase64(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == ' ' || s[0] == '\t' || s[len(s)-1] == ' ' || s[len(s)-1] == '\t' {
		return true
	}
	for i := range len(s) {
		if c := s[i]; c < 0x20 || c > 0x7e {
			return true
		}
	}
	return strings.HasPrefix(s, base64Prefix) && strings.HasSuffix(s, base64Suffix)
}
