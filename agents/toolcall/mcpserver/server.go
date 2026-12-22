/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Option configures the server.
type Option func(*config)

type config struct {
	version      string
	instructions string
	events       []mcpevents.Source
}

// WithVersion sets the server version reported in MCP initialization.
func WithVersion(version string) Option {
	return func(c *config) { c.version = version }
}

// WithInstructions sets the server instructions in MCP initialization,
// which tell an LLM client what the server is for.
func WithInstructions(instructions string) Option {
	return func(c *config) { c.instructions = instructions }
}

// WithEvents also offers the event types of sources, which clients poll
// through the MCP events extension (see package mcpevents). Without it, the
// server does not offer the extension. Several WithEvents options add up.
//
// Every caller can list the event types, as it can the tools. A source's
// Authorize decides who may poll it.
func WithEvents(sources ...mcpevents.Source) Option {
	return func(c *config) { c.events = append(c.events, sources...) }
}

// NewServer lists provider's tools with cb and serves them. It returns an
// error when listing fails or when a source from WithEvents is not valid.
func NewServer[CB any](ctx context.Context, name string, provider toolcall.ToolProvider[any, CB], cb CB, opts ...Option) (*mcp.Server, error) {
	tools, err := provider.Tools(ctx, cb)
	if err != nil {
		return nil, fmt.Errorf("listing tools: %w", err)
	}
	return fromTools(name, tools, opts)
}

// FromTools serves tools. It panics when a source from WithEvents is not
// valid; NewServer returns that error.
func FromTools(name string, tools map[string]toolcall.Tool[any], opts ...Option) *mcp.Server {
	server, err := fromTools(name, tools, opts)
	if err != nil {
		panic(err)
	}
	return server
}

func fromTools(name string, tools map[string]toolcall.Tool[any], opts []Option) (*mcp.Server, error) {
	cfg := config{version: "0.0.1"}
	for _, opt := range opts {
		opt(&cfg)
	}
	serverOpts := &mcp.ServerOptions{Instructions: cfg.instructions}
	if len(cfg.events) > 0 {
		// Setting Capabilities replaces the MCP SDK's default, which is
		// logging alone. The SDK still adds tools.
		//nolint:staticcheck // Deprecated, but still the default that events must not change.
		serverOpts.Capabilities = &mcp.ServerCapabilities{Logging: &mcp.LoggingCapabilities{}}
		serverOpts.Capabilities.AddExtension(mcpevents.ExtensionID, nil)
	}
	server := mcp.NewServer(&mcp.Implementation{
		Name:    name,
		Version: cfg.version,
	}, serverOpts)
	if len(cfg.events) > 0 {
		if err := mcpevents.AddSources(server, cfg.events...); err != nil {
			return nil, err
		}
		names := make(map[string]struct{}, len(cfg.events))
		for _, source := range cfg.events {
			names[source.Type.Name] = struct{}{}
		}
		server.AddReceivingMiddleware(tracePolls(names))
	}
	for _, tool := range tools {
		server.AddTool(mcpTool(tool.Def), mcpHandler(tool))
	}
	return server, nil
}

// mcpTool converts a toolcall.Definition to an mcp.Tool.
func mcpTool(def toolcall.Definition) *mcp.Tool {
	props := make(map[string]any, len(def.Parameters))
	var required []string

	for _, p := range def.Parameters {
		props[p.Name] = toolcall.ParameterToMap(p)
		if p.Required {
			required = append(required, p.Name)
		}
	}

	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	// Only include "required" when non-empty; a null value is invalid JSON Schema
	// and causes some MCP clients (e.g. Claude Code) to reject the tool list.
	if len(required) > 0 {
		schema["required"] = required
	}
	// Preserve the top-level description (proto message description) if present.
	if def.InputSchemaDescription != "" {
		schema["description"] = def.InputSchemaDescription
	}
	// Preserve "$defs" so that "$ref" references within parameters remain valid.
	if len(def.InputSchemaDefs) > 0 {
		defs := make(map[string]any, len(def.InputSchemaDefs))
		for name, s := range def.InputSchemaDefs {
			defs[name] = toolcall.SchemaToMap(s)
		}
		schema["$defs"] = defs
	}
	// Preserve any other top-level keywords (e.g. "$schema" meta-schema URL).
	maps.Copy(schema, def.InputSchemaExtensions)

	t := &mcp.Tool{
		Name:        def.Name,
		Description: def.Description,
		InputSchema: schema,
	}
	if def.OutputSchema != nil {
		t.OutputSchema = toolcall.SchemaToMap(def.OutputSchema)
	}
	if a := def.Annotations; a != nil {
		t.Annotations = &mcp.ToolAnnotations{
			ReadOnlyHint:    a.ReadOnly,
			DestructiveHint: a.Destructive,
			IdempotentHint:  a.Idempotent,
			OpenWorldHint:   a.OpenWorld,
		}
	}
	return t
}

// mcpHandler creates an mcp.ToolHandler from a unified tool. Each call runs
// under its own server span; see startCallSpan.
func mcpHandler(tool toolcall.Tool[any]) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ctx, span := startCallSpan(ctx, tool.Def.Name, req.Params.Meta)
		defer span.End()

		var args map[string]any
		if req.Params.Arguments != nil {
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				result := errorResult("failed to parse tool arguments: %v", err)
				failCallSpan(span, result.GetError())
				return result, nil
			}
		}
		if args == nil {
			args = make(map[string]any)
		}

		resp := tool.Handler(ctx, toolcall.ToolCall{
			// TODO: go-sdk does not surface the JSON-RPC request id to tool
			// handlers, so the tool name stands in for the call id and the
			// span has no jsonrpc.request.id. Each call gets its own trace,
			// so an ID only has to be unique within one call.
			ID:   req.Params.Name,
			Name: req.Params.Name,
			Args: args,
		}, agenttrace.NewToolCallTrace[any](ctx), new(any))

		// Record tool errors and response serialization failures on the
		// span, so that failure monitoring does not count them as successes.
		callResult := toCallToolResult(resp)
		if callResult.IsError {
			err := callResult.GetError()
			if err == nil {
				err = fmt.Errorf("tool %q failed: %v", req.Params.Name, resp["error"])
			}
			failCallSpan(span, err)
		}
		return callResult, nil
	}
}

// toCallToolResult converts a tool handler's map[string]any response to an
// mcp.CallToolResult.
func toCallToolResult(resp map[string]any) *mcp.CallToolResult {
	if resp == nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "{}"}},
		}
	}

	data, err := json.Marshal(resp)
	if err != nil {
		return errorResult("failed to marshal tool response: %v", err)
	}

	result := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(data)}},
	}
	if _, hasError := resp["error"]; hasError {
		result.IsError = true
	}
	return result
}

func errorResult(format string, args ...any) *mcp.CallToolResult {
	result := &mcp.CallToolResult{}
	result.SetError(fmt.Errorf(format, args...))
	return result
}
