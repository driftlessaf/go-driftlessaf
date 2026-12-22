/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// NewHandler wraps next, the MCP SDK's Streamable HTTP handler, so that a
// poll with wrong routing headers gets HTTP 400, as the specification
// requires. The server from [AddSources] refuses such a poll in any case,
// but the MCP SDK sends that error with HTTP 200. Other requests pass
// through unchanged. mcpserver.NewHTTPHandler does this.
func NewHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The MCP SDK refuses a request whose Mcp-Method is not its method.
		if r.Header.Get(methodHeader) != MethodPoll {
			next.ServeHTTP(w, r)
			return
		}
		ref := &refusal{}
		next.ServeHTTP(
			&refusalWriter{ResponseWriter: w, refusal: ref},
			r.WithContext(context.WithValue(r.Context(), refusalKey{}, ref)),
		)
	})
}

// refusalKey is the context key under which NewHandler gives the server the
// request's refusal.
type refusalKey struct{}

// refusal carries the response to a poll with wrong headers from the server
// to the HTTP handler. The two run on different goroutines.
type refusal struct {
	body atomic.Pointer[[]byte]
}

// refuseHeaders returns the error for a poll whose headers fail with err,
// and hands NewHandler, if it is there, the HTTP response to send.
func refuseHeaders(ctx context.Context, err error) error {
	rpcErr := &jsonrpc.Error{Code: CodeHeaderMismatch, Message: "header mismatch: " + err.Error()}
	ref, ok := ctx.Value(refusalKey{}).(*refusal)
	if !ok {
		return rpcErr
	}
	info, _ := ctx.Value(requestKey{}).(requestInfo)
	// Without a body, the client gets the same error with HTTP 200.
	if body, err := jsonrpc.EncodeMessage(&jsonrpc.Response{ID: info.id, Error: rpcErr}); err == nil {
		ref.body.Store(&body)
	}
	return rpcErr
}

// refusalWriter sends a refusal, once there is one, in place of the response
// that the MCP SDK writes. The SDK writes nothing for a poll before its
// handler returns, so the status can still change then.
type refusalWriter struct {
	http.ResponseWriter
	refusal *refusal
	// wrote reports whether the status went out, and refused whether it was
	// the refusal's.
	wrote, refused bool
}

func (w *refusalWriter) WriteHeader(status int) {
	if w.wrote {
		if !w.refused {
			w.ResponseWriter.WriteHeader(status)
		}
		return
	}
	w.wrote = true
	body := w.refusal.body.Load()
	if body == nil {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.refused = true
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(*body)))
	w.ResponseWriter.WriteHeader(http.StatusBadRequest)
	// The client is gone if this fails, and there is no one to tell.
	_, _ = w.ResponseWriter.Write(*body)
}

func (w *refusalWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if w.refused {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

// Unwrap lets an http.ResponseController flush the response.
func (w *refusalWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// checkNameHeader reports whether the Mcp-Name header carries name.
func checkNameHeader(h http.Header, name string) error {
	got, ok, err := singleHeader(h, nameHeader)
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("the %s header is missing", nameHeader)
	case got != name:
		return fmt.Errorf("the %s header does not match the event name", nameHeader)
	}
	return nil
}

// checkParamHeaders reports whether h carries each header of bindings with
// the value of its argument in args. A header whose argument is absent or
// null must be absent too. want is what paramHeaders returns for args.
func checkParamHeaders(h http.Header, bindings []paramBinding, args map[string]any, want map[string]string) error {
	for _, b := range bindings {
		name := paramHeaderPrefix + b.header
		got, sent, err := singleHeader(h, name)
		if err != nil {
			return err
		}
		encoded, wanted := want[name]
		switch {
		case !wanted && sent:
			return fmt.Errorf("the %s header has no matching argument", name)
		case !wanted:
			continue
		case !sent:
			return fmt.Errorf("the %s header is missing", name)
		}
		if value, err := decodeHeaderValue(encoded); err != nil || !sameValue(got, value, isNumber(args, b.path)) {
			return fmt.Errorf("the %s header does not match its argument", name)
		}
	}
	return nil
}

// sameValue reports whether the header value got stands for want. A number
// may be spelled in another way, such as 5.0 for 5.
func sameValue(got, want string, number bool) bool {
	if got == want {
		return true
	}
	if !number {
		return false
	}
	g, err := strconv.ParseFloat(got, 64)
	if err != nil {
		return false
	}
	w, err := strconv.ParseFloat(want, 64)
	return err == nil && g == w
}

// isNumber reports whether the argument at path in args is a number.
func isNumber(args map[string]any, path []string) bool {
	var v any = args
	for _, name := range path {
		obj, _ := v.(map[string]any)
		v = obj[name]
	}
	_, ok := v.(float64)
	return ok
}

// singleHeader returns the decoded value of the header name, and whether the
// request has it. It returns an error when the request repeats the header or
// its Base64 is not valid.
func singleHeader(h http.Header, name string) (value string, ok bool, err error) {
	switch v := h.Values(name); len(v) {
	case 0:
		return "", false, nil
	case 1:
		value, err := decodeHeaderValue(v[0])
		if err != nil {
			return "", false, fmt.Errorf("the %s header: %w", name, err)
		}
		return value, true, nil
	default:
		return "", false, fmt.Errorf("the %s header is repeated", name)
	}
}

// decodeHeaderValue reverses encodeHeaderValue.
func decodeHeaderValue(s string) (string, error) {
	encoded, ok := strings.CutPrefix(s, base64Prefix)
	if !ok {
		return s, nil
	}
	if encoded, ok = strings.CutSuffix(encoded, base64Suffix); !ok {
		return s, nil
	}
	b, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", errors.New("its Base64 is not valid")
	}
	return string(b), nil
}
