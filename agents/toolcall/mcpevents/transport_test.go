/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestEncodeHeaderValue(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain", in: "package.published", want: "package.published"},
		{name: "inner space", in: "build failed", want: "build failed"},
		{name: "empty", in: "", want: ""},
		{name: "non-ASCII", in: "paquet.publié", want: "=?base64?cGFxdWV0LnB1Ymxpw6k=?="},
		{name: "leading space", in: " a", want: "=?base64?IGE=?="},
		{name: "trailing tab", in: "a\t", want: "=?base64?YQk=?="},
		{name: "control byte", in: "a\nb", want: "=?base64?YQpi?="},
		{name: "looks wrapped", in: "=?base64?YQ==?=", want: "=?base64?PT9iYXNlNjQ/WVE9PT89?="},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := encodeHeaderValue(tc.in); got != tc.want {
				t.Errorf("encodeHeaderValue(%q): got = %q, want = %q", tc.in, got, tc.want)
			}
		})
	}
}

// captureTransport records the last request it receives.
type captureTransport struct {
	req *http.Request
}

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.req = req
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

func TestTransport(t *testing.T) {
	params := map[string]string{
		"Mcp-Param-Package": "curl",
		"Mcp-Param-Arch":    "=?base64?YWFyY2g2NA==?=",
	}
	tests := []struct {
		name string
		// route, when set, is the routing the request's context carries.
		route *routing
		// method is the request's Mcp-Method header.
		method string
		// want are the Mcp-Name and Mcp-Param-* headers the base transport
		// must receive.
		want map[string]string
	}{{
		name:   "no routing",
		method: MethodPoll,
	}, {
		name:   "poll request",
		route:  &routing{method: MethodPoll, name: "package.published"},
		method: MethodPoll,
		want:   map[string]string{"Mcp-Name": "package.published"},
	}, {
		name:   "poll request with argument headers",
		route:  &routing{method: MethodPoll, name: "package.published", params: params},
		method: MethodPoll,
		want: map[string]string{
			"Mcp-Name":          "package.published",
			"Mcp-Param-Package": "curl",
			"Mcp-Param-Arch":    "=?base64?YWFyY2g2NA==?=",
		},
	}, {
		name:   "list request",
		route:  &routing{method: MethodList},
		method: MethodList,
	}, {
		name:   "another request of the same call",
		route:  &routing{method: MethodPoll, name: "package.published", params: params},
		method: "notifications/cancelled",
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.route != nil {
				ctx = withRouting(ctx, *tc.route)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://mcp.example.com/mcp", http.NoBody)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set(methodHeader, tc.method)
			base := &captureTransport{}

			resp, err := NewTransport(base).RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			_ = resp.Body.Close()

			if diff := cmp.Diff(tc.want, routingHeaders(base.req.Header), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("routing headers (-want, +got):\n%s", diff)
			}
			// A RoundTripper must not change the request it is given.
			if got := routingHeaders(req.Header); len(got) != 0 {
				t.Errorf("RoundTrip changed the caller's request headers: %v", got)
			}
		})
	}
}

// routingHeaders returns the Mcp-Name and Mcp-Param-* headers in h.
func routingHeaders(h http.Header) map[string]string {
	out := make(map[string]string)
	for k, v := range h {
		if k == nameHeader || strings.HasPrefix(k, paramHeaderPrefix) {
			out[k] = strings.Join(v, ",")
		}
	}
	return out
}

func TestCheckSession(t *testing.T) {
	advertised := &mcp.ServerCapabilities{}
	advertised.AddExtension(ExtensionID, nil)
	tests := []struct {
		name    string
		res     *mcp.InitializeResult
		wantErr bool
	}{{
		name:    "no handshake",
		wantErr: true,
	}, {
		name:    "older revision",
		res:     &mcp.InitializeResult{ProtocolVersion: "2025-11-25", Capabilities: advertised},
		wantErr: true,
	}, {
		name:    "no capabilities",
		res:     &mcp.InitializeResult{ProtocolVersion: "2026-07-28"},
		wantErr: true,
	}, {
		name:    "extension not listed",
		res:     &mcp.InitializeResult{ProtocolVersion: "2026-07-28", Capabilities: &mcp.ServerCapabilities{}},
		wantErr: true,
	}, {
		name: "extension settings not an object",
		res: &mcp.InitializeResult{ProtocolVersion: "2026-07-28", Capabilities: &mcp.ServerCapabilities{
			Extensions: map[string]any{ExtensionID: true},
		}},
		wantErr: true,
	}, {
		name: "advertised",
		res:  &mcp.InitializeResult{ProtocolVersion: "2026-07-28", Capabilities: advertised},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSession(tc.res)
			if tc.wantErr != (err != nil) {
				t.Fatalf("checkSession: got = %v, want error %t", err, tc.wantErr)
			}
			if err != nil && !errors.Is(err, ErrNotSupported) {
				t.Errorf("checkSession: got = %v, want an error wrapping ErrNotSupported", err)
			}
		})
	}
}

func TestPollEventsParamsJSON(t *testing.T) {
	cursor := "c_1841"
	tests := []struct {
		name   string
		params *PollEventsParams
		want   string
	}{{
		name:   "nil cursor is sent as null",
		params: &PollEventsParams{Name: "package.published"},
		want:   `{"name":"package.published","cursor":null}`,
	}, {
		name: "every field",
		params: &PollEventsParams{
			Name:      "package.published",
			Arguments: map[string]any{"package": "curl"},
			Cursor:    &cursor,
			MaxAgeMs:  300000,
			MaxEvents: 20,
		},
		want: `{"name":"package.published","arguments":{"package":"curl"},"cursor":"c_1841","maxAgeMs":300000,"maxEvents":20}`,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(tc.params)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if diff := cmp.Diff(tc.want, string(b)); diff != "" {
				t.Errorf("JSON (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestTransportCapsEventsResponses(t *testing.T) {
	tests := []struct {
		name string
		// route, when set, is the routing the request's context carries.
		route   *routing
		method  string
		size    int
		wantErr bool
	}{
		{name: "poll at the cap", method: MethodPoll, size: maxResponseBytes},
		{name: "poll past the cap", method: MethodPoll, size: maxResponseBytes + 1, wantErr: true},
		{name: "list past the cap", method: MethodList, size: maxResponseBytes + 1, wantErr: true},
		{name: "another method", method: "tools/call", size: maxResponseBytes + 1},
		{name: "resumed poll stream past the cap", route: &routing{method: MethodPoll, name: "package.published"}, size: maxResponseBytes + 1, wantErr: true},
		{name: "resumed list stream past the cap", route: &routing{method: MethodList}, size: maxResponseBytes + 1, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.route != nil {
				ctx = withRouting(ctx, *tc.route)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://mcp.example.com/mcp", http.NoBody)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set(methodHeader, tc.method)
			base := bodyTransport(strings.Repeat("a", tc.size))

			resp, err := NewTransport(base).RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if tc.wantErr != (err != nil) {
				t.Fatalf("reading the body: got = %v, want error %t", err, tc.wantErr)
			}
			if want := min(tc.size, maxResponseBytes); tc.wantErr && len(got) != want {
				t.Errorf("bytes read: got = %d, want = %d", len(got), want)
			}
			if !tc.wantErr && len(got) != tc.size {
				t.Errorf("bytes read: got = %d, want = %d", len(got), tc.size)
			}
			if _, again := resp.Body.Read(make([]byte, 1)); tc.wantErr && (again == nil || errors.Is(again, io.EOF)) {
				t.Errorf("read after the cap: got = %v, want the same error", again)
			}
		})
	}
}

// bodyTransport answers each request with itself as the body.
type bodyTransport string

func (b bodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(b))), Request: req}, nil
}

func TestPollEventsResultWait(t *testing.T) {
	tests := []struct {
		name  string
		res   PollEventsResult
		floor time.Duration
		want  time.Duration
	}{
		{name: "server's wait", res: PollEventsResult{NextPollMs: 30000}, want: 30 * time.Second},
		{name: "default floor", res: PollEventsResult{NextPollMs: 5}, want: time.Second},
		{name: "negative wait", res: PollEventsResult{NextPollMs: -5}, want: time.Second},
		{name: "smallest number", res: PollEventsResult{NextPollMs: math.MinInt64}, want: time.Second},
		{name: "caller's floor", res: PollEventsResult{NextPollMs: 5000}, floor: time.Minute, want: time.Minute},
		{name: "more events", res: PollEventsResult{HasMore: true, NextPollMs: 5000}, floor: time.Minute, want: 0},
		{name: "number that overflows", res: PollEventsResult{NextPollMs: math.MaxInt64}, want: math.MaxInt64 / time.Millisecond * time.Millisecond},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.res.Wait(tc.floor); got != tc.want {
				t.Errorf("Wait(%s): got = %s, want = %s", tc.floor, got, tc.want)
			}
		})
	}
}
