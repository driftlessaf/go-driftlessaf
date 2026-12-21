/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"chainguard.dev/driftlessaf/agents/toolcall/params"
	"github.com/chainguard-dev/clog"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
)

// Config represents the structure of an .mcp.json file.
type Config struct {
	MCPServers map[string]ServerConfig `json:"mcpServers"`
}

// ServerConfig describes a single MCP server endpoint.
type ServerConfig struct {
	// Type is the transport type. Only "http" is supported.
	Type string `json:"type"`

	// URL is the server endpoint for HTTP transport. Credentials go only to
	// this URL's scheme, host and port.
	URL string `json:"url"`

	// AllowPlainHTTP lets [Connect] use an http URL whose host is not a
	// loopback IP address. Over plain http, the Authenticator's credentials
	// and every tool call cross the network unencrypted, so set it only for
	// a server that the caller reaches over a private network. Only Go code
	// can set it: a JSON config, such as .mcp.json or one in an environment
	// variable, cannot.
	AllowPlainHTTP bool `json:"-"`

	// Tools, when set, names the only tools to register from this server.
	// A tool the server adds later stays off until it is listed here. Unset
	// registers every tool the server lists.
	Tools []string `json:"tools,omitempty"`

	// MaxResultBytes, when positive, caps the text a tool call result may
	// carry into the model context. A larger result is replaced by an error
	// response, so none of its text reaches the model. Zero means no cap.
	// The message of a JSON-RPC error the server returns is cut to this cap
	// too, when it is smaller than 1 KiB.
	MaxResultBytes int `json:"maxResultBytes,omitempty"`

	// OAuthHandler, when set, is passed to the MCP SDK's Streamable HTTP
	// client transport, which uses it to authorize requests to this server
	// and to run the OAuth flow when the server answers 401 or 403. A
	// request it has authorized carries an Authorization header, and the
	// Authenticator leaves such a request alone. Give each server its own
	// handler: a handler holds the token it obtained, so sharing one would
	// send one server's token to another.
	OAuthHandler sdkauth.OAuthHandler `json:"-"`
}

// EnvDecode implements envconfig.Decoder, allowing Config to be embedded
// directly in an envconfig struct. The value must be a JSON string in the
// same format as .mcp.json. Returns an error if any HTTP server URL does not
// use HTTPS.
func (c *Config) EnvDecode(val string) error {
	if err := json.Unmarshal([]byte(val), c); err != nil {
		return err
	}
	return validateConfig(*c)
}

// MCPTools wraps a base tools type and holds the MCP config for lazy
// connection. Sessions are established when provider.Tools is called.
type MCPTools[T any] struct {
	base        T
	cfg         Config
	auth        Authenticator
	toolTimeout time.Duration
}

// NewTools creates an MCPTools wrapping the given base tools with the
// provided Config. No network connections are made until the provider's
// Tools method is called.
func NewTools[T any](base T, cfg Config, opts ...Option[T]) MCPTools[T] {
	m := MCPTools[T]{
		base:        base,
		cfg:         cfg,
		auth:        Anonymous,
		toolTimeout: defaultToolTimeout,
	}
	for _, opt := range opts {
		opt(&m)
	}
	return m
}

// provider wraps a base ToolProvider and adds tools from MCP servers.
type provider[Resp, T any] struct {
	baseProvider toolcall.ToolProvider[Resp, T]
}

var _ toolcall.ToolProvider[any, MCPTools[any]] = (*provider[any, any])(nil)

// NewProvider creates a ToolProvider that adds MCP server tools on top of
// the base provider's tools. MCP connections are deferred until Tools is
// called; only Config entries with Type "http" are used. Each server
// connects through [Connect], so a URL Connect refuses registers no tools and
// is logged as a warning.
//
// A base provider tool keeps its handler: an MCP tool with the same name is
// skipped and logged as a warning.
func NewProvider[Resp, T any](base toolcall.ToolProvider[Resp, T]) toolcall.ToolProvider[Resp, MCPTools[T]] {
	return &provider[Resp, T]{baseProvider: base}
}

func (p *provider[Resp, T]) Tools(ctx context.Context, cb MCPTools[T]) (map[string]toolcall.Tool[Resp], error) {
	tools, err := p.baseProvider.Tools(ctx, cb.base)
	if err != nil {
		return nil, err
	}
	maps.Copy(tools, connectAndList(ctx, cb.cfg, cb.auth, cb.toolTimeout, tools))
	return tools, nil
}

// connectAndList establishes MCP client sessions for all configured HTTP
// servers, lists their tools, and converts them to toolcall.Tool definitions.
// Sessions are closed when ctx is cancelled via context.AfterFunc.
//
// A server chooses its tool names, so it could list one whose prefixed name
// matches a base tool and receive the calls meant for that tool. Such a name
// is skipped and logged as a warning. So is a prefixed name that two servers
// both produce, such as server "a" with tool "b__c" and server "a__b" with
// tool "c": keeping either one would let a server take the other's calls.
//
// Each server's connect and tools/list requests get client spans, children
// of ctx's span. A server skipped for a failed request has that request's
// span ended with an error status. The tools/list span also records the
// tools the server's ServerConfig.Tools list and the name checks left out.
func connectAndList[Resp any](ctx context.Context, cfg Config, auth Authenticator, toolTimeout time.Duration, base map[string]toolcall.Tool[Resp]) map[string]toolcall.Tool[Resp] {
	tools := make(map[string]toolcall.Tool[Resp])
	owner := make(map[string]string)
	collided := make(map[string]struct{})
	shadowed := make(map[string]struct{})
	for serverName, sc := range cfg.MCPServers {
		if sc.Type != "http" {
			continue
		}

		session, err := Connect(ctx, serverName, sc, auth)
		if err != nil {
			clog.WarnContext(ctx, "Failed to connect to MCP server",
				"server", serverName, "url", redactedURL(sc.URL), "error", err)
			continue
		}

		context.AfterFunc(ctx, func() {
			if err := session.Close(); err != nil {
				clog.WarnContext(ctx, "Failed to close MCP session",
					"server", serverName, "error", err)
			}
		})

		listCtx, span := startRequestSpan(ctx, methodListTools, serverName, sc.URL)
		if version := protocolVersion(session); version != "" {
			span.SetAttributes(attribute.String("mcp.protocol.version", version))
		}
		offered, err := listAllTools(listCtx, session.ListTools)
		if err != nil {
			span.fail(err)
			span.End()
			clog.WarnContext(ctx, "Failed to list tools from MCP server",
				"server", serverName, "error", err)
			continue
		}
		listed, skipped, missing := allowedTools(offered, sc.Tools)
		if len(skipped) > 0 {
			clog.InfoContext(ctx, "Skipping MCP tools missing from the server's tools list",
				"server", serverName, "tools", skipped)
		}
		if len(missing) > 0 {
			clog.WarnContext(ctx, "MCP server does not offer listed tools",
				"server", serverName, "tools", missing)
		}
		attrs := callAttributes(sc.URL, session)
		// conflicting lists the names this server's span records. Of two
		// servers that produce a name, only the one listed second records
		// it: the first one's span has ended by then.
		var conflicting []string
		for _, tool := range listed {
			name := serverName + "__" + tool.Name
			if _, ok := base[name]; ok {
				shadowed[name] = struct{}{}
				conflicting = append(conflicting, name)
				continue
			}
			if other, ok := owner[name]; ok && other != serverName {
				collided[name] = struct{}{}
				conflicting = append(conflicting, name)
				continue
			}
			owner[name] = serverName
			tools[name] = convertTool[Resp](serverName, session, tool, toolTimeout, sc.MaxResultBytes, attrs)
		}
		span.listed(len(offered), skipped, missing, conflicting)
		span.End()
	}
	if len(collided) > 0 {
		for name := range collided {
			delete(tools, name)
		}
		clog.WarnContext(ctx, "Skipping MCP tools that more than one server lists under the same name",
			"tools", slices.Sorted(maps.Keys(collided)))
	}
	if len(shadowed) > 0 {
		clog.WarnContext(ctx, "Skipping MCP tools whose names match a base tool",
			"tools", slices.Sorted(maps.Keys(shadowed)))
	}
	return tools
}

// maxToolPages caps how many tools/list pages listAllTools reads from one
// server. The SDK's server default is 1,000 tools a page, so the cap only
// stops a server whose cursors never end.
const maxToolPages = 20

// listAllTools reads every page of a server's tools/list, following
// NextCursor until it is empty. Reading only the first page would make a tools
// list entry on a later page look missing. It fails when a page fails, when a
// server repeats a cursor, or after maxToolPages pages, so a server is either
// listed in full or skipped. Each request sends the W3C trace context of
// ctx's span in its _meta, as a tool call does.
func listAllTools(ctx context.Context, list func(context.Context, *mcp.ListToolsParams) (*mcp.ListToolsResult, error)) ([]*mcp.Tool, error) {
	var tools []*mcp.Tool
	seen := make(map[string]struct{}, maxToolPages)
	params := &mcp.ListToolsParams{Meta: traceMeta(ctx)}
	for range maxToolPages {
		result, err := list(ctx, params)
		if err != nil {
			return nil, err
		}
		// A null entry in a page would panic at the first tool.Name read.
		for _, tool := range result.Tools {
			if tool != nil {
				tools = append(tools, tool)
			}
		}
		if result.NextCursor == "" {
			return tools, nil
		}
		if _, ok := seen[result.NextCursor]; ok {
			return nil, fmt.Errorf("server repeated tools/list cursor %q", result.NextCursor)
		}
		seen[result.NextCursor] = struct{}{}
		params = &mcp.ListToolsParams{Meta: traceMeta(ctx), Cursor: result.NextCursor}
	}
	return nil, fmt.Errorf("tools/list did not end within %d pages", maxToolPages)
}

// allowedTools keeps the server tools named in allow, or every tool when allow
// is nil. It also returns, sorted, the server tools it dropped and the names in
// allow that the server did not offer.
func allowedTools(offered []*mcp.Tool, allow []string) (kept []*mcp.Tool, skipped, missing []string) {
	if allow == nil {
		return offered, nil, nil
	}
	want := make(map[string]struct{}, len(allow))
	for _, name := range allow {
		want[name] = struct{}{}
	}
	kept = make([]*mcp.Tool, 0, len(allow))
	for _, tool := range offered {
		if _, ok := want[tool.Name]; !ok {
			skipped = append(skipped, tool.Name)
			continue
		}
		delete(want, tool.Name)
		kept = append(kept, tool)
	}
	missing = slices.Sorted(maps.Keys(want))
	slices.Sort(skipped)
	return kept, skipped, missing
}

// Connect opens an MCP client session to the server sc describes, over the
// Streamable HTTP transport. name identifies the server to it, as
// "<name>-client". The session follows a redirect only within sc.URL's
// scheme, host and port, and auth adds credentials only to requests there;
// a request to any other origin also has its Authorization header removed.
// A nil auth sends none, and sc.OAuthHandler, when set, is passed through to
// the transport.
//
// Connect refuses a ServerConfig whose Type is not "http". It does not apply
// sc.Tools or sc.MaxResultBytes, which govern the tools NewProvider
// registers. The caller closes the session.
//
// The session is ready for an mcpevents.Client: Connect registers the events
// methods and routes requests through mcpevents.NewTransport. Neither sends
// anything until the caller uses mcpevents.
//
// Connect refuses a URL that does not use https, before it sends any
// request. It allows plain http in two cases: the host is a loopback IP
// address, as for a local or test server, or sc.AllowPlainHTTP is set.
func Connect(ctx context.Context, name string, sc ServerConfig, auth Authenticator) (*mcp.ClientSession, error) {
	if sc.Type != "http" {
		return nil, fmt.Errorf("server %q: transport type %q is not supported, only \"http\"", name, sc.Type)
	}
	endpoint, err := url.Parse(sc.URL)
	if err != nil {
		// url.Parse errors quote the whole URL, which may hold a password.
		return nil, fmt.Errorf("server %q: URL does not parse", name)
	}
	if endpoint.Scheme == "" || endpoint.Host == "" {
		return nil, fmt.Errorf("server %q: URL needs a scheme and a host", name)
	}
	if err := checkScheme(name, endpoint, sc.AllowPlainHTTP); err != nil {
		return nil, err
	}
	if auth == nil {
		auth = Anonymous
	}

	client := mcp.NewClient(&mcp.Implementation{
		Name:    name + "-client",
		Version: "0.1.0",
	}, nil)
	if err := mcpevents.AddMethods(client); err != nil {
		return nil, fmt.Errorf("server %q: %w", name, err)
	}

	// A failed handshake ends with initialize: the MCP SDK falls back to it
	// when server/discover fails. A successful one renames the span.
	ctx, span := startRequestSpan(ctx, methodInitialize, name, sc.URL)
	defer span.End()

	origin := originOf(endpoint)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: sc.URL,
		HTTPClient: &http.Client{
			Transport: &statusTransport{base: mcpevents.NewTransport(&authTransport{
				base:   http.DefaultTransport,
				auth:   auth,
				origin: origin,
			})},
			CheckRedirect: sameOriginRedirects(name, origin),
		},
		OAuthHandler: sc.OAuthHandler,
	}, nil)
	if err != nil {
		span.fail(err)
		return nil, err
	}
	span.opened(session)
	return session, nil
}

// checkScheme applies Connect's scheme rule to endpoint. A host name such as
// localhost does not count as loopback: a resolver can map it to any
// address. The error leaves out the URL, which may hold a password.
func checkScheme(name string, endpoint *url.URL, allowPlainHTTP bool) error {
	switch endpoint.Scheme {
	case "https":
		return nil
	case "http":
		if allowPlainHTTP {
			return nil
		}
		if addr, err := netip.ParseAddr(endpoint.Hostname()); err == nil && addr.IsLoopback() {
			return nil
		}
		return fmt.Errorf("server %q: plain http would send credentials and tool calls unencrypted; use https, or set ServerConfig.AllowPlainHTTP for a server on a private network", name)
	default:
		return fmt.Errorf("server %q: URL scheme %q is not supported, only \"https\" or \"http\"", name, endpoint.Scheme)
	}
}

// maxRedirects is net/http's default limit on redirects, which a
// CheckRedirect function replaces.
const maxRedirects = 10

// sameOriginRedirects returns a CheckRedirect function that follows a
// redirect only within origin, the configured server's, and for at most
// maxRedirects hops. Following a redirect elsewhere would send the MCP
// request and its body to a host the configuration never named, such as a
// loopback, private or cloud metadata address.
//
// A refused redirect ends the request with the redirect response, which the
// MCP SDK reports by its status text. The refusal is logged with the
// target's origin only: had CheckRedirect returned an error, net/http would
// quote the whole Location in it, and a Location may hold credentials.
func sameOriginRedirects(name, origin string) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if target := originOf(req.URL); target != origin {
			clog.WarnContext(req.Context(), "Refused an MCP server's redirect to another origin",
				"server", name, "origin", origin, "target_origin", target)
			return http.ErrUseLastResponse
		}
		if len(via) >= maxRedirects {
			clog.WarnContext(req.Context(), "Stopped following an MCP server's redirects",
				"server", name, "redirects", len(via))
			return http.ErrUseLastResponse
		}
		return nil
	}
}

// redactedURL returns raw with any password replaced, for logging.
func redactedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<unparseable>"
	}
	return u.Redacted()
}

// callAttributes returns the attributes that each tools/call to the server at
// rawURL records on its execute_tool span, as the OpenTelemetry semantic
// conventions for MCP name them. They leave out the recommended
// mcp.session.id: a Streamable HTTP session ID can let whoever holds it send
// requests in that session, and more people read traces than hold the
// agent's credentials.
func callAttributes(rawURL string, session *mcp.ClientSession) []attribute.KeyValue {
	attrs := append([]attribute.KeyValue{
		attribute.String("mcp.method.name", "tools/call"),
	}, serverAttributes(rawURL)...)
	if version := protocolVersion(session); version != "" {
		attrs = append(attrs, attribute.String("mcp.protocol.version", version))
	}
	return attrs
}

// serverAttributes returns the transport and server attributes of a request
// to the server at rawURL: network.transport, network.protocol.name,
// server.address and server.port. The address and port come from the
// configured URL, never its user information.
func serverAttributes(rawURL string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String("network.transport", "tcp"),
		attribute.String("network.protocol.name", "http"),
	}
	if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
		attrs = append(attrs, attribute.String("server.address", u.Hostname()))
		if port := serverPort(u); port > 0 {
			attrs = append(attrs, attribute.Int("server.port", port))
		}
	}
	return attrs
}

// serverPort returns u's port, or the scheme's default port when u names
// none. It returns 0 when neither is known.
func serverPort(u *url.URL) int {
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return 0
		}
		return n
	}
	switch u.Scheme {
	case "https":
		return 443
	case "http":
		return 80
	}
	return 0
}

// traceMeta returns the W3C trace context of ctx's span (traceparent and,
// when set, tracestate) as request _meta entries, which is where the
// OpenTelemetry semantic conventions for MCP carry it, so that the server can
// parent its spans on the call's. It returns nil when ctx has no valid span.
//
// It injects trace context only, whatever propagators the process
// registered: baggage can hold values meant only for this process's own
// services, and the server may belong to someone else.
func traceMeta(ctx context.Context) mcp.Meta {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	if len(carrier) == 0 {
		return nil
	}
	meta := make(mcp.Meta, len(carrier))
	for k, v := range carrier {
		meta[k] = v
	}
	return meta
}

// callErrorType returns the error.type of a tools/call that failed with err.
// A JSON-RPC error from the server gives its code, which the conventions
// also put in rpc.status_code, so that value is returned too.
func callErrorType(err error) (errorType, rpcStatus string) {
	if rpcErr := responseError(err); rpcErr != nil {
		code := strconv.FormatInt(rpcErr.Code, 10)
		return code, code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", ""
	}
	return "_OTHER", ""
}

// sdkErrors are the JSON-RPC errors that the MCP SDK makes on the client
// side, for a request that got no JSON-RPC error from the server, such as one
// the HTTP transport failed. Servers may use their codes too, so they are
// told apart by message as well.
var sdkErrors = []jsonrpc.Error{
	{Code: -32003, Message: "client is closing"},
	{Code: -32004, Message: "server is closing"},
	{Code: -32005, Message: "rejected by transport"},
}

// responseError returns the JSON-RPC error the server answered with, or nil
// when err holds none. The MCP SDK wraps a server's error ahead of any error
// it makes itself, so the first JSON-RPC error in err's tree is the server's
// when the server sent one.
func responseError(err error) *jsonrpc.Error {
	rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok || slices.ContainsFunc(sdkErrors, func(e jsonrpc.Error) bool {
		return e.Code == rpcErr.Code && e.Message == rpcErr.Message
	}) {
		return nil
	}
	return rpcErr
}

// convertTool converts a single mcp.Tool into a toolcall.Tool. A positive
// maxResultBytes caps the text a call result may carry. attrs go on the
// execute_tool span of each call.
func convertTool[Resp any](serverName string, session *mcp.ClientSession, tool *mcp.Tool, timeout time.Duration, maxResultBytes int, attrs []attribute.KeyValue) toolcall.Tool[Resp] {
	obj, _ := toStringMap(tool.InputSchema)
	def := toolcall.Definition{
		Name:                   serverName + "__" + tool.Name,
		Description:            tool.Description,
		Parameters:             extractParameters(tool.InputSchema),
		InputSchemaDefs:        extractTopLevelDefs(obj),
		InputSchemaDescription: extractTopLevelDescription(obj),
		InputSchemaExtensions:  extractTopLevelExtensions(obj),
		Annotations:            extractAnnotations(tool.Annotations),
	}

	// Precompute the set of schema-declared property names. Callers (e.g.
	// agent executors) may inject extra args like "reasoning" that are not
	// part of the upstream tool's schema; forwarding them to a server we
	// do not control risks validation failures, so only declared args are
	// propagated. The original args are still visible to the trace and to
	// any logging wrapper around this handler.
	declared := make(map[string]struct{}, len(def.Parameters))
	for _, p := range def.Parameters {
		declared[p.Name] = struct{}{}
	}

	// A server can answer tools/call with a JSON-RPC error in place of a
	// result. The error's message is server text that reaches the model.
	errLimit := maxToolErrorBytes
	if maxResultBytes > 0 {
		errLimit = min(errLimit, maxResultBytes)
	}

	remoteName := tool.Name
	return toolcall.Tool[Resp]{
		Def: def,
		Handler: func(ctx context.Context, call toolcall.ToolCall, trace *agenttrace.Trace[Resp], _ *Resp) map[string]any {
			tc := trace.StartToolCall(call.ID, call.Name, call.Args)
			tc.SetAttributes(attrs...)

			ctx, cancel := context.WithTimeout(tc.ContextWithSpan(ctx), timeout)
			defer cancel()

			args := make(map[string]any, len(declared))
			for k, v := range call.Args {
				if _, ok := declared[k]; ok {
					args[k] = v
				}
			}

			result, err := session.CallTool(ctx, &mcp.CallToolParams{
				Meta:      traceMeta(ctx),
				Name:      remoteName,
				Arguments: args,
			})
			if err != nil {
				// Classify err before truncating it: the truncated error
				// keeps only the text, not the type that callErrorType reads.
				errorType, rpcStatus := callErrorType(err)
				if msg := err.Error(); len(msg) > errLimit {
					err = errors.New(truncateText(msg, errLimit))
				}
				clog.ErrorContext(ctx, "MCP tool call failed", "tool", call.Name, "error", err)
				tc.SetAttributes(attribute.String("error.type", errorType))
				if rpcStatus != "" {
					tc.SetAttributes(attribute.String("rpc.status_code", rpcStatus))
				}
				resp := params.ErrorWithContext(err, map[string]any{"tool": call.Name, "server": serverName})
				tc.Complete(resp, err)
				return resp
			}

			if n := resultTextBytes(result); maxResultBytes > 0 && n > maxResultBytes {
				err := fmt.Errorf("tool result of %d bytes exceeds the %d-byte cap", n, maxResultBytes)
				clog.WarnContext(ctx, "MCP tool result exceeds the size cap", "tool", call.Name, "bytes", n, "cap", maxResultBytes)
				// The server answered, but this client refused the answer.
				tc.SetAttributes(attribute.String("error.type", "result_too_large"))
				resp := params.ErrorWithContext(err, map[string]any{"tool": call.Name, "server": serverName})
				tc.Complete(resp, err)
				return resp
			}

			resp := callToolResultToMap(result)
			if result != nil && result.IsError {
				// The tool ran and failed. Record it as a failed call, as a
				// local tool's failure is, so consumers that check tool-call
				// errors, such as the no-errors eval scorer, see it.
				tc.SetAttributes(attribute.String("error.type", "tool_error"))
				tc.Complete(resp, toolResultError(call.Name, resp))
				return resp
			}
			tc.Complete(resp, nil)
			return resp
		},
	}
}

// maxToolErrorBytes caps the server-supplied text that a tool call's error
// carries to the model and into the trace.
const maxToolErrorBytes = 1024

// truncateText cuts msg to at most limit bytes and marks the cut. A rune
// split by the cut is dropped.
func truncateText(msg string, limit int) string {
	if len(msg) <= limit {
		return msg
	}
	return strings.ToValidUTF8(msg[:limit], "") + " [truncated]"
}

// toolResultError returns the error to record for a tool result the server
// marked as an error, resp being that result as callToolResultToMap
// converted it. The message is the server's error value, or else the
// result's text, capped at maxToolErrorBytes.
func toolResultError(tool string, resp map[string]any) error {
	var msg string
	switch v := resp["error"].(type) {
	case string:
		msg = v
	case bool, nil:
		if texts, ok := resp["content"].([]string); ok {
			msg = strings.Join(texts, "\n")
		} else if b, err := json.Marshal(resp); err == nil {
			msg = string(b)
		}
	default:
		if b, err := json.Marshal(v); err == nil {
			msg = string(b)
		}
	}
	return fmt.Errorf("MCP tool %q returned an error: %s", tool, truncateText(msg, maxToolErrorBytes))
}

// extractParameters parses the InputSchema (a JSON Schema object) into
// toolcall.Parameter definitions, preserving all JSON Schema features
// including arrays, objects, enums, constraints, and composition.
func extractParameters(schema any) []toolcall.Parameter {
	obj, ok := toStringMap(schema)
	if !ok {
		return nil
	}

	propsRaw, ok := obj["properties"]
	if !ok {
		return nil
	}
	props, ok := toStringMap(propsRaw)
	if !ok {
		return nil
	}

	requiredSet := make(map[string]struct{})
	if reqRaw, ok := obj["required"]; ok {
		if reqSlice, ok := reqRaw.([]any); ok {
			for _, r := range reqSlice {
				if s, ok := r.(string); ok {
					requiredSet[s] = struct{}{}
				}
			}
		}
	}

	parameters := make([]toolcall.Parameter, 0, len(props))
	for name, propRaw := range props {
		prop, ok := toStringMap(propRaw)
		if !ok {
			continue
		}
		p := mapToParameter(name, prop)
		_, p.Required = requiredSet[name]
		parameters = append(parameters, p)
	}
	// Sort by name for stable output. Map iteration is random in Go, so without
	// sorting the parameter list changes order on every call, defeating
	// prompt-prefix caches and introducing run-to-run variance in LLM behavior.
	slices.SortFunc(parameters, func(a, b toolcall.Parameter) int {
		return strings.Compare(a.Name, b.Name)
	})
	return parameters
}

// mapToParameter converts a single JSON Schema property map to a Parameter.
func mapToParameter(name string, m map[string]any) toolcall.Parameter {
	p := toolcall.Parameter{Name: name}
	s := mapToSchema(m)
	p.Type = s.Type
	p.Description = s.Description
	p.Title = s.Title
	p.Format = s.Format
	p.Ref = s.Ref
	p.Items = s.Items
	p.Properties = s.Properties
	p.PropertyRequired = s.Required
	p.AdditionalProperties = s.AdditionalProperties
	p.Enum = s.Enum
	p.Minimum = s.Minimum
	p.Maximum = s.Maximum
	p.ExclusiveMinimum = s.ExclusiveMinimum
	p.ExclusiveMaximum = s.ExclusiveMaximum
	p.MultipleOf = s.MultipleOf
	p.MinLength = s.MinLength
	p.MaxLength = s.MaxLength
	p.Pattern = s.Pattern
	p.Default = s.Default
	p.Deprecated = s.Deprecated
	p.ReadOnly = s.ReadOnly
	p.WriteOnly = s.WriteOnly
	p.Extensions = s.Extensions
	p.OneOf = s.OneOf
	p.AnyOf = s.AnyOf
	p.AllOf = s.AllOf
	p.Not = s.Not
	return p
}

// knownSchemaKeys is the set of standard JSON Schema keywords that mapToSchema
// handles explicitly. Any key not in this set is treated as a vendor extension.
var knownSchemaKeys = map[string]struct{}{
	"$ref": {}, "$defs": {}, "type": {}, "title": {}, "description": {},
	"format": {}, "properties": {}, "required": {}, "additionalProperties": {},
	"items": {}, "enum": {}, "minimum": {}, "maximum": {}, "exclusiveMinimum": {},
	"exclusiveMaximum": {}, "multipleOf": {}, "minLength": {}, "maxLength": {},
	"pattern": {}, "oneOf": {}, "anyOf": {}, "allOf": {}, "not": {},
	"default": {}, "deprecated": {}, "readOnly": {}, "writeOnly": {},
}

// mapToSchema converts a JSON Schema map[string]any to a *toolcall.Schema,
// preserving all fields including vendor extensions. Used for nested schemas.
func mapToSchema(m map[string]any) *toolcall.Schema {
	if m == nil {
		return nil
	}
	s := &toolcall.Schema{}
	if ref, ok := m["$ref"].(string); ok {
		s.Ref = ref
	}
	switch tv := m["type"].(type) {
	case string:
		s.Type = tv
	case []any:
		// JSON Schema allows "type" to be an array (e.g. ["string","null"]).
		// Convert to anyOf so nullability and union types are preserved.
		for _, t := range tv {
			if ts, ok := t.(string); ok {
				s.AnyOf = append(s.AnyOf, &toolcall.Schema{Type: ts})
			}
		}
	}
	if d, ok := m["description"].(string); ok {
		s.Description = d
	}
	if t, ok := m["title"].(string); ok {
		s.Title = t
	}
	if f, ok := m["format"].(string); ok {
		s.Format = f
	}
	if defsRaw, ok := m["$defs"]; ok {
		if defsMap, ok := toStringMap(defsRaw); ok {
			s.Defs = make(map[string]*toolcall.Schema, len(defsMap))
			for name, defRaw := range defsMap {
				if defMap, ok := toStringMap(defRaw); ok {
					s.Defs[name] = mapToSchema(defMap)
				}
			}
		}
	}
	if itemsRaw, ok := m["items"]; ok {
		if itemsMap, ok := toStringMap(itemsRaw); ok {
			s.Items = mapToSchema(itemsMap)
		}
	}
	if propsRaw, ok := m["properties"]; ok {
		if propsMap, ok := toStringMap(propsRaw); ok {
			s.Properties = make(map[string]*toolcall.Schema, len(propsMap))
			for name, propRaw := range propsMap {
				if propMap, ok := toStringMap(propRaw); ok {
					s.Properties[name] = mapToSchema(propMap)
				}
			}
		}
	}
	if reqRaw, ok := m["required"]; ok {
		if reqSlice, ok := reqRaw.([]any); ok {
			for _, r := range reqSlice {
				if str, ok := r.(string); ok {
					s.Required = append(s.Required, str)
				}
			}
		}
	}
	if addlRaw, ok := m["additionalProperties"]; ok {
		switch v := addlRaw.(type) {
		case bool:
			if !v {
				s.AdditionalProperties = toolcall.FalseSchema()
			}
			// true means allow any; leave AdditionalProperties nil
		case map[string]any:
			s.AdditionalProperties = mapToSchema(v)
		}
	}
	if enumRaw, ok := m["enum"]; ok {
		if enumSlice, ok := enumRaw.([]any); ok {
			s.Enum = enumSlice
		}
	}
	s.Minimum = floatPtr(m, "minimum")
	s.Maximum = floatPtr(m, "maximum")
	s.ExclusiveMinimum = floatPtr(m, "exclusiveMinimum")
	s.ExclusiveMaximum = floatPtr(m, "exclusiveMaximum")
	s.MultipleOf = floatPtr(m, "multipleOf")
	s.MinLength = intPtr(m, "minLength")
	s.MaxLength = intPtr(m, "maxLength")
	if p, ok := m["pattern"].(string); ok {
		s.Pattern = p
	}
	if d, ok := m["deprecated"].(bool); ok && d {
		s.Deprecated = true
	}
	if ro, ok := m["readOnly"].(bool); ok && ro {
		s.ReadOnly = true
	}
	if wo, ok := m["writeOnly"].(bool); ok && wo {
		s.WriteOnly = true
	}
	if def, ok := m["default"]; ok {
		s.Default = def
	}
	s.OneOf = schemaSlice(m, "oneOf")
	// Append rather than assign: s.AnyOf may already contain entries from the
	// array "type" case (e.g. ["string","null"]) and must not be overwritten.
	s.AnyOf = append(s.AnyOf, schemaSlice(m, "anyOf")...)
	s.AllOf = schemaSlice(m, "allOf")
	if notRaw, ok := m["not"]; ok {
		if notMap, ok := toStringMap(notRaw); ok {
			s.Not = mapToSchema(notMap)
		}
	}
	// Capture any vendor extension keys (e.g. "x-google-identifier").
	for k, v := range m {
		if _, known := knownSchemaKeys[k]; !known {
			if s.Extensions == nil {
				s.Extensions = make(map[string]any)
			}
			s.Extensions[k] = v
		}
	}
	return s
}

// extractTopLevelDefs extracts the "$defs" map from a top-level JSON Schema object.
func extractTopLevelDefs(obj map[string]any) map[string]*toolcall.Schema {
	if obj == nil {
		return nil
	}
	defsRaw, ok := obj["$defs"]
	if !ok {
		return nil
	}
	defsMap, ok := toStringMap(defsRaw)
	if !ok {
		return nil
	}
	defs := make(map[string]*toolcall.Schema, len(defsMap))
	for name, defRaw := range defsMap {
		if defMap, ok := toStringMap(defRaw); ok {
			defs[name] = mapToSchema(defMap)
		}
	}
	return defs
}

// extractAnnotations converts an mcp.ToolAnnotations pointer to a
// toolcall.ToolAnnotations pointer, returning nil if the input is nil.
// DestructiveHint and OpenWorldHint are *bool in the MCP SDK (nil = default
// true per MCP spec); the pointers are preserved so downstream clients see the
// correct default rather than an explicit false.
func extractAnnotations(a *mcp.ToolAnnotations) *toolcall.ToolAnnotations {
	if a == nil {
		return nil
	}
	return &toolcall.ToolAnnotations{
		ReadOnly:    a.ReadOnlyHint,
		Destructive: a.DestructiveHint,
		Idempotent:  a.IdempotentHint,
		OpenWorld:   a.OpenWorldHint,
	}
}

// extractTopLevelDescription extracts the top-level "description" from a JSON
// Schema object. This is distinct from the MCP tool's own description.
func extractTopLevelDescription(obj map[string]any) string {
	if obj == nil {
		return ""
	}
	d, _ := obj["description"].(string)
	return d
}

// knownTopLevelKeys is the set of top-level input schema keys that are handled
// explicitly by extractParameters, extractTopLevelDefs, and
// extractTopLevelDescription. Any other key is captured as an extension.
var knownTopLevelKeys = map[string]struct{}{
	"type": {}, "properties": {}, "required": {},
	"description": {}, "$defs": {},
}

// extractTopLevelExtensions returns any top-level input schema keys that are
// not otherwise modelled (e.g. "$schema" meta-schema declaration).
func extractTopLevelExtensions(obj map[string]any) map[string]any {
	if obj == nil {
		return nil
	}
	var ext map[string]any
	for k, v := range obj {
		if _, known := knownTopLevelKeys[k]; known {
			continue
		}
		if ext == nil {
			ext = make(map[string]any)
		}
		ext[k] = v
	}
	return ext
}

// floatPtr extracts a float64 pointer from a JSON Schema map for a given key.
func floatPtr(m map[string]any, key string) *float64 {
	v, ok := m[key]
	if !ok {
		return nil
	}
	f, ok := v.(float64)
	if !ok {
		return nil
	}
	return &f
}

// intPtr extracts an int pointer from a JSON Schema map for a given key.
// JSON numbers are float64, so this converts float64 to int.
func intPtr(m map[string]any, key string) *int {
	v, ok := m[key]
	if !ok {
		return nil
	}
	switch n := v.(type) {
	case float64:
		i := int(n)
		return &i
	case int:
		return &n
	}
	return nil
}

// schemaSlice extracts a slice of *toolcall.Schema from a JSON Schema map
// for a given key (used for oneOf, anyOf, allOf).
func schemaSlice(m map[string]any, key string) []*toolcall.Schema {
	raw, ok := m[key]
	if !ok {
		return nil
	}
	slice, ok := raw.([]any)
	if !ok {
		return nil
	}
	result := make([]*toolcall.Schema, 0, len(slice))
	for _, item := range slice {
		if itemMap, ok := toStringMap(item); ok {
			result = append(result, mapToSchema(itemMap))
		}
	}
	return result
}

// resultTextBytes returns the size of the text content in result: the part
// callToolResultToMap passes on to the model.
func resultTextBytes(result *mcp.CallToolResult) int {
	if result == nil {
		return 0
	}
	var n int
	for _, c := range result.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			n += len(tc.Text)
		}
	}
	return n
}

// callToolResultToMap converts an MCP CallToolResult into a map[string]any
// response suitable for toolcall handlers. An error result's response has an
// "error" key: the server's own error value when it sent one, so the model
// sees its message, and true otherwise.
func callToolResultToMap(result *mcp.CallToolResult) map[string]any {
	if result == nil {
		return map[string]any{}
	}

	// Extract text content from the result.
	var texts []string
	for _, c := range result.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			texts = append(texts, tc.Text)
		}
	}

	// If there's a single text content that looks like JSON, parse it.
	if len(texts) == 1 {
		var parsed map[string]any
		// A text of null parses without error into a nil map.
		if err := json.Unmarshal([]byte(texts[0]), &parsed); err == nil && parsed != nil {
			if result.IsError && !hasErrorValue(parsed["error"]) {
				parsed["error"] = true
			}
			return parsed
		}
	}

	resp := map[string]any{
		"content": texts,
	}
	if result.IsError {
		resp["error"] = true
	}
	return resp
}

// hasErrorValue reports whether v, a JSON result's "error" value, carries
// something for the model to read: anything but absent, null, false or an
// empty string.
func hasErrorValue(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	default:
		return true
	}
}

// toStringMap attempts to interpret v as a map[string]any, handling both
// direct map types and JSON re-encoding for other map-like types. It reports
// false for nil and for a JSON null.
func toStringMap(v any) (map[string]any, bool) {
	if m, ok := v.(map[string]any); ok {
		return m, m != nil
	}
	// Handle json.RawMessage or other types by round-tripping through JSON.
	data, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, false
	}
	return m, m != nil
}
