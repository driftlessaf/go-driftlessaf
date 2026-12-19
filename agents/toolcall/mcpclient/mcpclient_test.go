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
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"chainguard.dev/driftlessaf/agents/agenttrace"
	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

func TestExtractParameters(t *testing.T) {
	tests := []struct {
		name       string
		schema     any
		wantCount  int
		wantParams map[string]toolcall.Parameter
	}{{
		name:      "nil schema",
		schema:    nil,
		wantCount: 0,
	}, {
		name: "null property schema skipped",
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"broken": nil,
				"query":  map[string]any{"type": "string"},
			},
		},
		wantCount: 1,
		wantParams: map[string]toolcall.Parameter{
			"query": {Name: "query", Type: "string"},
		},
	}, {
		name:      "null property schema in raw JSON skipped",
		schema:    json.RawMessage(`{"type":"object","properties":{"broken":null}}`),
		wantCount: 0,
	}, {
		name: "basic parameters",
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "File path",
				},
				"offset": map[string]any{
					"type":        "integer",
					"description": "Byte offset",
				},
			},
			"required": []any{"path"},
		},
		wantCount: 2,
		wantParams: map[string]toolcall.Parameter{
			"path": {
				Name:        "path",
				Type:        "string",
				Description: "File path",
				Required:    true,
			},
			"offset": {
				Name:        "offset",
				Type:        "integer",
				Description: "Byte offset",
				Required:    false,
			},
		},
	}, {
		name: "no required field",
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "Search query",
				},
			},
		},
		wantCount: 1,
		wantParams: map[string]toolcall.Parameter{
			"query": {
				Name:        "query",
				Type:        "string",
				Description: "Search query",
				Required:    false,
			},
		},
	}, {
		name: "array parameter with items",
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tags": map[string]any{
					"type":        "array",
					"description": "Tag list",
					"items":       map[string]any{"type": "string"},
				},
			},
		},
		wantCount: 1,
		wantParams: map[string]toolcall.Parameter{
			"tags": {
				Name:        "tags",
				Type:        "array",
				Description: "Tag list",
				Required:    false,
			},
		},
	}, {
		name: "enum parameter",
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"arch": map[string]any{
					"type": "string",
					"enum": []any{"amd64", "arm64"},
				},
			},
			"required": []any{"arch"},
		},
		wantCount: 1,
		wantParams: map[string]toolcall.Parameter{
			"arch": {
				Name:     "arch",
				Type:     "string",
				Required: true,
			},
		},
	}, {
		name: "array type value (nullable string)",
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"value": map[string]any{
					"type": []any{"string", "null"},
				},
			},
		},
		wantCount: 1,
		wantParams: map[string]toolcall.Parameter{
			"value": {
				Name:     "value",
				Type:     "",
				Required: false,
			},
		},
	}, {
		name: "object parameter with properties",
		schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"config": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"host": map[string]any{"type": "string"},
						"port": map[string]any{"type": "integer"},
					},
					"required": []any{"host"},
				},
			},
		},
		wantCount: 1,
		wantParams: map[string]toolcall.Parameter{
			"config": {
				Name:     "config",
				Type:     "object",
				Required: false,
			},
		},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractParameters(tt.schema)
			if len(got) != tt.wantCount {
				t.Fatalf("parameter count: got = %d, wanted = %d", len(got), tt.wantCount)
			}
			byName := make(map[string]toolcall.Parameter, len(got))
			for _, p := range got {
				byName[p.Name] = p
			}
			for _, p := range got {
				want, ok := tt.wantParams[p.Name]
				if !ok {
					t.Errorf("unexpected parameter %q", p.Name)
					continue
				}
				if p.Type != want.Type {
					t.Errorf("parameter %q type: got = %q, wanted = %q", p.Name, p.Type, want.Type)
				}
				if p.Description != want.Description {
					t.Errorf("parameter %q description: got = %q, wanted = %q", p.Name, p.Description, want.Description)
				}
				if p.Required != want.Required {
					t.Errorf("parameter %q required: got = %v, wanted = %v", p.Name, p.Required, want.Required)
				}
			}
		})
	}
}

// TestExtractParametersComplex verifies that extractParameters preserves
// non-scalar schema features (arrays, objects, enums, constraints, composition).
func TestExtractParametersComplex(t *testing.T) {
	t.Run("array items preserved", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ids": map[string]any{
					"type":  "array",
					"items": map[string]any{"type": "integer"},
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 1 {
			t.Fatalf("param count: got = %d, wanted = 1", len(params))
		}
		p := params[0]
		if p.Type != "array" {
			t.Errorf("type: got = %q, wanted = array", p.Type)
		}
		if p.Items == nil {
			t.Fatal("Items: got = nil, wanted = non-nil")
		}
		if p.Items.Type != "integer" {
			t.Errorf("Items.Type: got = %q, wanted = integer", p.Items.Type)
		}
	})

	t.Run("enum preserved", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"arch": map[string]any{
					"type": "string",
					"enum": []any{"amd64", "arm64", "s390x"},
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 1 {
			t.Fatalf("param count: got = %d, wanted = 1", len(params))
		}
		if len(params[0].Enum) != 3 {
			t.Errorf("Enum length: got = %d, wanted = 3", len(params[0].Enum))
		}
	})

	t.Run("object sub-properties and required preserved", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"config": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"host": map[string]any{"type": "string"},
						"port": map[string]any{"type": "integer"},
					},
					"required": []any{"host"},
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 1 {
			t.Fatalf("param count: got = %d, wanted = 1", len(params))
		}
		p := params[0]
		if p.Type != "object" {
			t.Errorf("type: got = %q, wanted = object", p.Type)
		}
		if len(p.Properties) != 2 {
			t.Errorf("Properties count: got = %d, wanted = 2", len(p.Properties))
		}
		if len(p.PropertyRequired) != 1 || p.PropertyRequired[0] != "host" {
			t.Errorf("PropertyRequired: got = %v, wanted = [host]", p.PropertyRequired)
		}
	})

	t.Run("additionalProperties false preserved", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"strict": map[string]any{
					"type":                 "object",
					"properties":           map[string]any{"x": map[string]any{"type": "string"}},
					"additionalProperties": false,
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 1 {
			t.Fatalf("param count: got = %d, wanted = 1", len(params))
		}
		p := params[0]
		if p.AdditionalProperties == nil {
			t.Fatal("AdditionalProperties: got = nil, wanted = FalseSchema")
		}
		if !p.AdditionalProperties.False {
			t.Error("AdditionalProperties.False: got = false, wanted = true")
		}
	})

	t.Run("additionalProperties typed preserved", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"labels": map[string]any{
					"type":                 "object",
					"additionalProperties": map[string]any{"type": "string"},
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 1 {
			t.Fatalf("param count: got = %d, wanted = 1", len(params))
		}
		p := params[0]
		if p.AdditionalProperties == nil {
			t.Fatal("AdditionalProperties: got = nil, wanted = non-nil schema")
		}
		if p.AdditionalProperties.False {
			t.Error("AdditionalProperties.False: got = true, wanted = false")
		}
		if p.AdditionalProperties.Type != "string" {
			t.Errorf("AdditionalProperties.Type: got = %q, wanted = string", p.AdditionalProperties.Type)
		}
	})

	t.Run("numeric constraints preserved", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"score": map[string]any{
					"type":    "number",
					"minimum": float64(0),
					"maximum": float64(1),
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 1 {
			t.Fatalf("param count: got = %d, wanted = 1", len(params))
		}
		p := params[0]
		if p.Minimum == nil || *p.Minimum != 0 {
			t.Errorf("Minimum: got = %v, wanted = 0", p.Minimum)
		}
		if p.Maximum == nil || *p.Maximum != 1 {
			t.Errorf("Maximum: got = %v, wanted = 1", p.Maximum)
		}
	})

	t.Run("string constraints preserved", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"slug": map[string]any{
					"type":      "string",
					"minLength": float64(1),
					"maxLength": float64(64),
					"pattern":   "^[a-z0-9-]+$",
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 1 {
			t.Fatalf("param count: got = %d, wanted = 1", len(params))
		}
		p := params[0]
		if p.MinLength == nil || *p.MinLength != 1 {
			t.Errorf("MinLength: got = %v, wanted = 1", p.MinLength)
		}
		if p.MaxLength == nil || *p.MaxLength != 64 {
			t.Errorf("MaxLength: got = %v, wanted = 64", p.MaxLength)
		}
		if p.Pattern != "^[a-z0-9-]+$" {
			t.Errorf("Pattern: got = %q, wanted = ^[a-z0-9-]+$", p.Pattern)
		}
	})

	t.Run("oneOf preserved", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{
					"oneOf": []any{
						map[string]any{"type": "string"},
						map[string]any{"type": "integer"},
					},
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 1 {
			t.Fatalf("param count: got = %d, wanted = 1", len(params))
		}
		if len(params[0].OneOf) != 2 {
			t.Errorf("OneOf length: got = %d, wanted = 2", len(params[0].OneOf))
		}
	})

	t.Run("format preserved", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"created_at": map[string]any{
					"type":   "string",
					"format": "date-time",
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 1 {
			t.Fatalf("param count: got = %d, wanted = 1", len(params))
		}
		if params[0].Format != "date-time" {
			t.Errorf("Format: got = %q, wanted = date-time", params[0].Format)
		}
	})

	t.Run("array type value converted to anyOf", func(t *testing.T) {
		// ["string", "null"] is common in OpenAPI-derived MCP servers (e.g. REST→MCP
		// bridges). The type must not be silently dropped.
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"value": map[string]any{
					"type": []any{"string", "null"},
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 1 {
			t.Fatalf("param count: got = %d, wanted = 1", len(params))
		}
		p := params[0]
		// Type should be empty (union expressed via AnyOf).
		if p.Type != "" {
			t.Errorf("Type: got = %q, wanted empty (union in AnyOf)", p.Type)
		}
		if len(p.AnyOf) != 2 {
			t.Fatalf("AnyOf length: got = %d, wanted = 2", len(p.AnyOf))
		}
		types := make(map[string]struct{})
		for _, s := range p.AnyOf {
			types[s.Type] = struct{}{}
		}
		if _, ok := types["string"]; !ok {
			t.Error("AnyOf: missing string branch")
		}
		if _, ok := types["null"]; !ok {
			t.Error("AnyOf: missing null branch")
		}
	})

	t.Run("null nested schemas dropped", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"config": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"a": nil,
						"b": map[string]any{
							"type": "object",
							"$defs": map[string]any{
								"gone": nil,
								"kept": map[string]any{"type": "string"},
							},
						},
					},
				},
				"id": map[string]any{
					"oneOf": []any{nil, map[string]any{"type": "string"}},
					"anyOf": []any{nil, map[string]any{"type": "integer"}},
					"allOf": []any{nil, map[string]any{"minimum": float64(0)}},
				},
			},
		}
		params := extractParameters(schema)
		if len(params) != 2 {
			t.Fatalf("param count: got = %d, wanted = 2", len(params))
		}
		config, id := params[0], params[1]
		if got := slices.Sorted(maps.Keys(config.Properties)); !slices.Equal(got, []string{"b"}) {
			t.Fatalf("config.Properties: got = %v, wanted = [b]", got)
		}
		if got := slices.Sorted(maps.Keys(config.Properties["b"].Defs)); !slices.Equal(got, []string{"kept"}) {
			t.Errorf("b.Defs: got = %v, wanted = [kept]", got)
		}
		for name, branches := range map[string][]*toolcall.Schema{"oneOf": id.OneOf, "anyOf": id.AnyOf, "allOf": id.AllOf} {
			if len(branches) != 1 || branches[0] == nil {
				t.Errorf("%s: got = %v, wanted one non-nil schema", name, branches)
			}
		}
	})
}

// TestExtractParameters_StableOrder verifies that extractParameters returns
// parameters in alphabetical order regardless of map iteration order.
// Non-deterministic ordering defeats prompt-prefix caches and introduces
// run-to-run LLM variance.
func TestExtractParameters_StableOrder(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"zebra":  map[string]any{"type": "string"},
			"apple":  map[string]any{"type": "string"},
			"mango":  map[string]any{"type": "string"},
			"banana": map[string]any{"type": "string"},
		},
	}

	// Run many times to surface any non-determinism from map iteration.
	want := []string{"apple", "banana", "mango", "zebra"}
	for range 50 {
		params := extractParameters(schema)
		if len(params) != len(want) {
			t.Fatalf("param count: got = %d, wanted = %d", len(params), len(want))
		}
		for i, p := range params {
			if p.Name != want[i] {
				t.Errorf("order[%d]: got = %q, wanted = %q", i, p.Name, want[i])
			}
		}
	}
}

// TestExtractAnnotations_NilPreservation verifies that nil DestructiveHint and
// OpenWorldHint are preserved as nil through extractAnnotations, not collapsed
// to false. Per the MCP spec these fields default to true when absent, so
// converting nil→false silently downgrades destructive-by-default tools.
func TestExtractAnnotations_NilPreservation(t *testing.T) {
	t.Run("nil annotations returns nil", func(t *testing.T) {
		if got := extractAnnotations(nil); got != nil {
			t.Errorf("extractAnnotations(nil): got = %v, wanted = nil", got)
		}
	})

	t.Run("nil DestructiveHint stays nil", func(t *testing.T) {
		got := extractAnnotations(&mcp.ToolAnnotations{
			// DestructiveHint and OpenWorldHint intentionally omitted (nil).
			ReadOnlyHint:   true,
			IdempotentHint: true,
		})
		if got == nil {
			t.Fatal("got = nil, wanted non-nil")
		}
		if got.Destructive != nil {
			t.Errorf("Destructive: got = %v, wanted = nil (MCP default is true)", got.Destructive)
		}
		if got.OpenWorld != nil {
			t.Errorf("OpenWorld: got = %v, wanted = nil (MCP default is true)", got.OpenWorld)
		}
	})

	t.Run("explicit false DestructiveHint is preserved", func(t *testing.T) {
		f := false
		got := extractAnnotations(&mcp.ToolAnnotations{DestructiveHint: &f})
		if got == nil || got.Destructive == nil {
			t.Fatal("Destructive: got = nil, wanted &false")
		}
		if *got.Destructive != false {
			t.Errorf("Destructive: got = %v, wanted = false", *got.Destructive)
		}
	})

	t.Run("explicit true DestructiveHint is preserved", func(t *testing.T) {
		tr := true
		got := extractAnnotations(&mcp.ToolAnnotations{DestructiveHint: &tr})
		if got == nil || got.Destructive == nil {
			t.Fatal("Destructive: got = nil, wanted &true")
		}
		if *got.Destructive != true {
			t.Errorf("Destructive: got = %v, wanted = true", *got.Destructive)
		}
	})
}

// TestMCPSchemaRoundTrip verifies that a toolcall.Definition can be converted
// to an mcp.Tool InputSchema and back without loss of schema information.
func TestMCPSchemaRoundTrip(t *testing.T) {
	// Build a definition with complex parameter types.
	f64 := func(v float64) *float64 { return &v }
	intv := func(v int) *int { return &v }

	def := toolcall.Definition{
		Name:        "complex_tool",
		Description: "A tool with complex parameter types",
		Parameters: []toolcall.Parameter{{
			Name:        "query",
			Type:        "string",
			Description: "Search query",
			Required:    true,
			MinLength:   intv(1),
			MaxLength:   intv(256),
		}, {
			Name:  "tags",
			Type:  "array",
			Items: &toolcall.Schema{Type: "string"},
		}, {
			Name: "arch",
			Type: "string",
			Enum: []any{"amd64", "arm64"},
		}, {
			Name: "config",
			Type: "object",
			Properties: map[string]*toolcall.Schema{
				"host":    {Type: "string"},
				"timeout": {Type: "number", Minimum: f64(0)},
			},
			PropertyRequired:     []string{"host"},
			AdditionalProperties: toolcall.FalseSchema(),
		}},
	}

	// Convert Definition → MCP InputSchema map.
	mcpInput := buildMCPInputSchema(def)

	// Convert MCP InputSchema → []Parameter.
	restored := extractParameters(mcpInput)

	// Index restored params by name.
	byName := make(map[string]toolcall.Parameter, len(restored))
	for _, p := range restored {
		byName[p.Name] = p
	}

	// query: required, string with length constraints.
	query, ok := byName["query"]
	if !ok {
		t.Fatal("missing query parameter after round-trip")
	}
	if query.Type != "string" {
		t.Errorf("query type: got = %q, wanted = string", query.Type)
	}
	if !query.Required {
		t.Error("query required: got = false, wanted = true")
	}
	if query.MinLength == nil || *query.MinLength != 1 {
		t.Errorf("query MinLength: got = %v, wanted = 1", query.MinLength)
	}
	if query.MaxLength == nil || *query.MaxLength != 256 {
		t.Errorf("query MaxLength: got = %v, wanted = 256", query.MaxLength)
	}

	// tags: array of strings.
	tags, ok := byName["tags"]
	if !ok {
		t.Fatal("missing tags parameter after round-trip")
	}
	if tags.Type != "array" {
		t.Errorf("tags type: got = %q, wanted = array", tags.Type)
	}
	if tags.Items == nil || tags.Items.Type != "string" {
		t.Errorf("tags items type: got = %v, wanted = string", tags.Items)
	}

	// arch: enum.
	arch, ok := byName["arch"]
	if !ok {
		t.Fatal("missing arch parameter after round-trip")
	}
	if len(arch.Enum) != 2 {
		t.Errorf("arch enum length: got = %d, wanted = 2", len(arch.Enum))
	}

	// config: object with required sub-properties and additionalProperties false.
	config, ok := byName["config"]
	if !ok {
		t.Fatal("missing config parameter after round-trip")
	}
	if config.Type != "object" {
		t.Errorf("config type: got = %q, wanted = object", config.Type)
	}
	if len(config.Properties) != 2 {
		t.Errorf("config properties count: got = %d, wanted = 2", len(config.Properties))
	}
	if len(config.PropertyRequired) != 1 || config.PropertyRequired[0] != "host" {
		t.Errorf("config PropertyRequired: got = %v, wanted = [host]", config.PropertyRequired)
	}
	if config.AdditionalProperties == nil || !config.AdditionalProperties.False {
		t.Error("config AdditionalProperties: wanted FalseSchema")
	}
}

// buildMCPInputSchema produces the map[string]any InputSchema that mcpTool
// would emit for a given Definition. This mirrors the logic in server.go so
// the round-trip test does not need an HTTP server.
func buildMCPInputSchema(def toolcall.Definition) map[string]any {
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
	if len(required) > 0 {
		schema["required"] = required
	}
	// Round-trip through JSON to simulate wire encoding (numbers become float64).
	data, _ := json.Marshal(schema)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return out
}

func TestCallToolResultToMap(t *testing.T) {
	tests := []struct {
		name   string
		result *mcp.CallToolResult
		want   map[string]any
	}{{
		name:   "nil result",
		result: nil,
		want:   map[string]any{},
	}, {
		name: "JSON text content",
		result: &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"data":"hello"}`}},
		},
		want: map[string]any{"data": "hello"},
	}, {
		name: "error result without an error value",
		result: &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"message":"not found"}`}},
			IsError: true,
		},
		want: map[string]any{"message": "not found", "error": true},
	}, {
		name: "error result keeps the server's message",
		result: &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"error":"widget not found","id":"w-1"}`}},
			IsError: true,
		},
		want: map[string]any{"error": "widget not found", "id": "w-1"},
	}, {
		name: "error result keeps a structured error",
		result: &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"error":{"code":404}}`}},
			IsError: true,
		},
		want: map[string]any{"error": map[string]any{"code": float64(404)}},
	}, {
		name: "error result with an empty error value",
		result: &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"error":""}`}},
			IsError: true,
		},
		want: map[string]any{"error": true},
	}, {
		name: "error result with a false error value",
		result: &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: `{"error":false}`}},
			IsError: true,
		},
		want: map[string]any{"error": true},
	}, {
		name: "plain text error result",
		result: &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "permission denied"}},
			IsError: true,
		},
		want: map[string]any{"content": []string{"permission denied"}, "error": true},
	}, {
		name: "error result whose text is null",
		result: &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "null"}},
			IsError: true,
		},
		want: map[string]any{"content": []string{"null"}, "error": true},
	}, {
		name: "text null",
		result: &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "null"}},
		},
		want: map[string]any{"content": []string{"null"}},
	}, {
		name: "plain text content",
		result: &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "plain text response"}},
		},
		want: map[string]any{"content": []string{"plain text response"}},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := callToolResultToMap(tt.result)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("callToolResultToMap (-want +got):\n%s", diff)
			}
		})
	}
}

// TestToolErrorResult checks that a tool result the server marks as an
// error is recorded on the trace as a failed call carrying the server's
// message, and that a successful result is not.
func TestToolErrorResult(t *testing.T) {
	message := fmt.Sprintf("widget-%d not found", rand.Int64())
	long := strings.Repeat("x", 2*maxToolErrorBytes)

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0.1.0"}, nil)
	addTool := func(name string, result *mcp.CallToolResult) {
		server.AddTool(&mcp.Tool{
			Name:        name,
			InputSchema: map[string]any{"type": "object"},
		}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return result, nil
		})
	}
	failed := &mcp.CallToolResult{}
	failed.SetError(errors.New(message))
	addTool("json_error", &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: `{"error":"` + message + `"}`}},
		IsError: true,
	})
	addTool("text_error", failed)
	addTool("long_error", &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: long}},
		IsError: true,
	})
	addTool("ok", &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: `{"found":true}`}},
	})

	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)

	cfg := Config{MCPServers: map[string]ServerConfig{"test": {Type: "http", URL: ts.URL + "/"}}}
	tools, err := NewProvider(toolcall.NewEmptyToolsProvider[any]()).Tools(t.Context(), NewTools(toolcall.EmptyTools{}, cfg))
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}

	tests := []struct {
		tool      string
		wantErr   string // a substring of the recorded error; empty for none
		wantModel any    // the "error" value the model sees
		maxErrLen int    // when positive, the longest the recorded error may be
	}{{
		tool:      "test__json_error",
		wantErr:   message,
		wantModel: message,
	}, {
		tool:      "test__text_error",
		wantErr:   message,
		wantModel: true,
	}, {
		tool:      "test__long_error",
		wantErr:   "[truncated]",
		wantModel: true,
		maxErrLen: maxToolErrorBytes + 100,
	}, {
		tool: "test__ok",
	}}

	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			tool, ok := tools[tt.tool]
			if !ok {
				t.Fatalf("tool %s: got = missing, wanted = present; have %v", tt.tool, slices.Collect(maps.Keys(tools)))
			}
			trace, _ := agenttrace.StartTrace[any](t.Context(), "test")
			resp := tool.Handler(t.Context(), toolcall.ToolCall{ID: "call-1", Name: tt.tool}, trace, new(any))

			if len(trace.ToolCalls) != 1 {
				t.Fatalf("recorded tool calls: got = %d, wanted = 1", len(trace.ToolCalls))
			}
			gotErr := trace.ToolCalls[0].Error
			if tt.wantErr == "" {
				if gotErr != nil {
					t.Errorf("recorded error: got = %v, wanted = nil", gotErr)
				}
				if _, has := resp["error"]; has {
					t.Errorf("response error: got = %v, wanted = absent", resp["error"])
				}
				return
			}
			if gotErr == nil {
				t.Fatalf("recorded error: got = nil, wanted one containing %q", tt.wantErr)
			}
			if !strings.Contains(gotErr.Error(), tt.wantErr) {
				t.Errorf("recorded error: got = %q, wanted it to contain %q", gotErr, tt.wantErr)
			}
			if tt.maxErrLen > 0 && len(gotErr.Error()) > tt.maxErrLen {
				t.Errorf("recorded error length: got = %d, wanted at most %d", len(gotErr.Error()), tt.maxErrLen)
			}
			if trace.ToolCalls[0].Recoverable {
				t.Error("recorded call Recoverable: got = true, wanted = false")
			}
			if diff := cmp.Diff(tt.wantModel, resp["error"]); diff != "" {
				t.Errorf("response error (-want +got):\n%s", diff)
			}
		})
	}
}

func TestConfigFiltering(t *testing.T) {
	cfg := Config{
		MCPServers: map[string]ServerConfig{
			"http-server":  {Type: "http", URL: "http://localhost:8080/"},
			"stdio-server": {Type: "stdio"},
			"other-server": {Type: "sse"},
		},
	}

	// Verify only http servers are included.
	var httpCount int
	for _, sc := range cfg.MCPServers {
		if sc.Type == "http" {
			httpCount++
		}
	}
	if httpCount != 1 {
		t.Fatalf("http server count: got = %d, wanted = 1", httpCount)
	}
}

func TestConfigJSON(t *testing.T) {
	raw := `{
		"mcpServers": {
			"my-server": {
				"type": "http",
				"url": "http://localhost:9090/"
			},
			"skip-me": {
				"type": "stdio"
			}
		}
	}`

	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if len(cfg.MCPServers) != 2 {
		t.Fatalf("server count: got = %d, wanted = 2", len(cfg.MCPServers))
	}

	sc, ok := cfg.MCPServers["my-server"]
	if !ok {
		t.Fatal("missing my-server")
	}
	if sc.Type != "http" {
		t.Errorf("type: got = %q, wanted = %q", sc.Type, "http")
	}
	if sc.URL != "http://localhost:9090/" {
		t.Errorf("url: got = %q, wanted = %q", sc.URL, "http://localhost:9090/")
	}
}

func TestFromTokenSource(t *testing.T) {
	token := fmt.Sprintf("test-token-%d", rand.Int64())

	ts := oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: token,
		TokenType:   "Bearer",
	})

	auth := FromTokenSource(ts)

	req, err := http.NewRequest(http.MethodGet, "http://example.com/", nil)
	if err != nil {
		t.Fatalf("creating request: %v", err)
	}

	if err := auth.AddAuth(t.Context(), req); err != nil {
		t.Fatalf("AddAuth: %v", err)
	}

	want := "Bearer " + token
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("Authorization header: got = %q, wanted = %q", got, want)
	}
}

func TestConfigEnvDecode(t *testing.T) {
	serverName := fmt.Sprintf("server-%d", rand.Int64())
	serverURL := fmt.Sprintf("https://host-%d.example.com/", rand.Int64())

	tests := []struct {
		name    string
		input   string
		wantErr bool
		check   func(t *testing.T, cfg Config)
	}{{
		name:  "valid config",
		input: fmt.Sprintf(`{"mcpServers":{%q:{"type":"http","url":%q}}}`, serverName, serverURL),
		check: func(t *testing.T, cfg Config) {
			if len(cfg.MCPServers) != 1 {
				t.Fatalf("server count: got = %d, wanted = 1", len(cfg.MCPServers))
			}
			sc, ok := cfg.MCPServers[serverName]
			if !ok {
				t.Fatalf("server %q not found", serverName)
			}
			if sc.Type != "http" {
				t.Errorf("type: got = %q, wanted = %q", sc.Type, "http")
			}
			if sc.URL != serverURL {
				t.Errorf("url: got = %q, wanted = %q", sc.URL, serverURL)
			}
		},
	}, {
		name:  "tools list decoded",
		input: fmt.Sprintf(`{"mcpServers":{%q:{"type":"http","url":%q,"tools":["list_traces","get_trace"]}}}`, serverName, serverURL),
		check: func(t *testing.T, cfg Config) {
			if diff := cmp.Diff([]string{"list_traces", "get_trace"}, cfg.MCPServers[serverName].Tools); diff != "" {
				t.Errorf("tools (-want, +got):\n%s", diff)
			}
		},
	}, {
		name:  "null tools means every tool",
		input: fmt.Sprintf(`{"mcpServers":{%q:{"type":"http","url":%q,"tools":null}}}`, serverName, serverURL),
		check: func(t *testing.T, cfg Config) {
			if got := cfg.MCPServers[serverName].Tools; got != nil {
				t.Errorf("tools: got = %q, want = nil", got)
			}
		},
	}, {
		name:  "result cap decoded",
		input: fmt.Sprintf(`{"mcpServers":{%q:{"type":"http","url":%q,"maxResultBytes":65536}}}`, serverName, serverURL),
		check: func(t *testing.T, cfg Config) {
			if got := cfg.MCPServers[serverName].MaxResultBytes; got != 65536 {
				t.Errorf("maxResultBytes: got = %d, wanted = 65536", got)
			}
		},
	}, {
		name:    "negative result cap rejected",
		input:   fmt.Sprintf(`{"mcpServers":{%q:{"type":"http","url":%q,"maxResultBytes":-1}}}`, serverName, serverURL),
		wantErr: true,
	}, {
		name:    "empty tools list rejected",
		input:   fmt.Sprintf(`{"mcpServers":{%q:{"type":"http","url":%q,"tools":[]}}}`, serverName, serverURL),
		wantErr: true,
	}, {
		name:    "duplicate tool rejected",
		input:   fmt.Sprintf(`{"mcpServers":{%q:{"type":"http","url":%q,"tools":["a","a"]}}}`, serverName, serverURL),
		wantErr: true,
	}, {
		name:    "invalid JSON",
		input:   "not json",
		wantErr: true,
	}, {
		name:    "http URL rejected",
		input:   `{"mcpServers":{"s":{"type":"http","url":"http://example.com/"}}}`,
		wantErr: true,
	}, {
		name:    "http URL with an AllowPlainHTTP key rejected",
		input:   `{"mcpServers":{"s":{"type":"http","url":"http://example.com/","AllowPlainHTTP":true}}}`,
		wantErr: true,
	}, {
		name:    "http URL to a loopback IP address rejected",
		input:   `{"mcpServers":{"s":{"type":"http","url":"http://127.0.0.1:8080/"}}}`,
		wantErr: true,
	}, {
		name:  "non-http type allows http URL",
		input: `{"mcpServers":{"s":{"type":"stdio"}}}`,
		check: func(t *testing.T, cfg Config) {
			if len(cfg.MCPServers) != 1 {
				t.Errorf("server count: got = %d, wanted = 1", len(cfg.MCPServers))
			}
		},
	}, {
		name:  "empty servers",
		input: `{"mcpServers":{}}`,
		check: func(t *testing.T, cfg Config) {
			if len(cfg.MCPServers) != 0 {
				t.Errorf("server count: got = %d, wanted = 0", len(cfg.MCPServers))
			}
		},
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config
			err := cfg.EnvDecode(tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("EnvDecode error: got = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr && tt.check != nil {
				tt.check(t, cfg)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr bool
	}{{
		name:    "https URL accepted",
		content: `{"mcpServers":{"s":{"type":"http","url":"https://example.com/"}}}`,
	}, {
		name:    "http URL rejected",
		content: `{"mcpServers":{"s":{"type":"http","url":"http://example.com/"}}}`,
		wantErr: true,
	}, {
		name:    "http URL with an AllowPlainHTTP key rejected",
		content: `{"mcpServers":{"s":{"type":"http","url":"http://example.com/","AllowPlainHTTP":true}}}`,
		wantErr: true,
	}, {
		name:    "non-http type with http URL accepted",
		content: `{"mcpServers":{"s":{"type":"stdio"}}}`,
	}, {
		name:    "tools list accepted",
		content: `{"mcpServers":{"s":{"type":"http","url":"https://example.com/","tools":["search"]}}}`,
	}, {
		name:    "blank tool name rejected",
		content: `{"mcpServers":{"s":{"type":"http","url":"https://example.com/","tools":[""]}}}`,
		wantErr: true,
	}, {
		name:    "invalid JSON",
		content: "not json",
		wantErr: true,
	}, {
		name:    "missing file",
		content: "",
		wantErr: true,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fsys fs.FS
			if tt.content == "" {
				fsys = fstest.MapFS{}
			} else {
				fsys = fstest.MapFS{
					".mcp.json": &fstest.MapFile{Data: []byte(tt.content)},
				}
			}
			_, err := LoadConfig(fsys)
			if (err != nil) != tt.wantErr {
				t.Fatalf("LoadConfig error: got = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestNewProvider(t *testing.T) {
	base := toolcall.NewEmptyToolsProvider[any]()

	p := NewProvider(base)
	tools, err := p.Tools(t.Context(), NewTools(toolcall.EmptyTools{}, Config{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 0 {
		t.Errorf("tool count: got = %d, wanted = 0", len(tools))
	}
}

func TestRoundTrip(t *testing.T) {
	sentinel := fmt.Sprintf("test-echo-%d", rand.Int64())

	// Set up an MCP server with an echo tool.
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "test-server",
		Version: "0.1.0",
	}, nil)
	server.AddTool(&mcp.Tool{
		Name:        "echo",
		Description: "Echo a message",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message": map[string]any{
					"type":        "string",
					"description": "Message to echo",
				},
			},
			"required": []any{"message"},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args map[string]any
		if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
			return nil, err
		}
		data, err := json.Marshal(map[string]any{"echo": args["message"]})
		if err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(data)}},
		}, nil
	})

	// Serve over HTTP.
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true}))
	defer ts.Close()

	// Build tools via the provider — connections are deferred until Tools().
	cfg := Config{
		MCPServers: map[string]ServerConfig{
			"test": {Type: "http", URL: ts.URL + "/"},
		},
	}
	base := toolcall.NewEmptyToolsProvider[any]()
	p := NewProvider(base)
	tools, err := p.Tools(t.Context(), NewTools(toolcall.EmptyTools{}, cfg))
	if err != nil {
		t.Fatal(err)
	}

	echoTool, ok := tools["test__echo"]
	if !ok {
		t.Fatalf("missing test__echo tool, have: %v", slices.Collect(maps.Keys(tools)))
	}

	if echoTool.Def.Description != "Echo a message" {
		t.Errorf("description: got = %q, wanted = %q", echoTool.Def.Description, "Echo a message")
	}

	// Verify parameters were extracted.
	if len(echoTool.Def.Parameters) != 1 {
		t.Fatalf("parameter count: got = %d, wanted = 1", len(echoTool.Def.Parameters))
	}
	if echoTool.Def.Parameters[0].Name != "message" {
		t.Errorf("parameter name: got = %q, wanted = %q", echoTool.Def.Parameters[0].Name, "message")
	}

	// Call the tool.
	trace, _ := agenttrace.StartTrace[any](t.Context(), "test")
	resp := echoTool.Handler(t.Context(), toolcall.ToolCall{
		ID:   "call-1",
		Name: "test__echo",
		Args: map[string]any{"message": sentinel},
	}, trace, new(any))

	echo, ok := resp["echo"].(string)
	if !ok {
		t.Fatalf("echo type: got = %T, wanted = string; resp = %v", resp["echo"], resp)
	}
	if echo != sentinel {
		t.Errorf("echo: got = %q, wanted = %q", echo, sentinel)
	}
}
