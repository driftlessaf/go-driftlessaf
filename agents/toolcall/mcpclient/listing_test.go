/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient

// The listings in testdata/ are synthetic tools/list results. Between them
// they use every JSON Schema feature the converter keeps: $defs and $ref
// (including $ref in items), enums, numeric and string constraints, formats
// and patterns, composition (oneOf, anyOf, allOf, not), additionalProperties,
// readOnly, writeOnly and deprecated, defaults, top-level descriptions, the
// top-level $schema keyword, unknown keywords and vendor "x-" extensions,
// and tool annotations.

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/toolcall"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// listingFiles are the synthetic tool listings in testdata/.
var listingFiles = []string{
	"testdata/deploy-tools.json",
	"testdata/cluster-tools.json",
	"testdata/database-tools.json",
	"testdata/tracker-tools.json",
}

// mcpToolAnnotations matches the MCP tool annotations shape in testdata JSON.
type mcpToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

// mcpToolEntry matches the shape of a single tool in the testdata JSON files.
type mcpToolEntry struct {
	Name        string              `json:"name"`
	Description string              `json:"description"`
	InputSchema map[string]any      `json:"inputSchema"`
	Annotations *mcpToolAnnotations `json:"annotations"`
}

// TestListingSchemaRoundTrip verifies that every tool in the listings
// round-trips through the toolcall types without losing schema information:
//
//	inputSchema (tools/list JSON)
//	  → extractParameters + extractTopLevelDefs/Description/Extensions
//	  → Definition
//	  → rebuilt schema map, as the mcpserver package builds it
//	  → compare with the original inputSchema (JSON-normalised)
func TestListingSchemaRoundTrip(t *testing.T) {
	for _, file := range listingFiles {
		t.Run(file, func(t *testing.T) {
			tools := loadTools(t, file)
			if len(tools) == 0 {
				t.Fatalf("no tools in %s", file)
			}
			for _, tool := range tools {
				t.Run(tool.Name, func(t *testing.T) {
					checkInputSchemaRoundTrip(t, tool.InputSchema)
				})
			}
		})
	}
}

// checkInputSchemaRoundTrip performs the round-trip for a single tool's
// inputSchema and fails if the reconstructed schema differs from the original.
func checkInputSchemaRoundTrip(t *testing.T, inputSchema map[string]any) {
	t.Helper()

	def := toolcall.Definition{
		Name:                   "test_tool",
		Description:            "test",
		Parameters:             extractParameters(inputSchema),
		InputSchemaDefs:        extractTopLevelDefs(inputSchema),
		InputSchemaDescription: extractTopLevelDescription(inputSchema),
		InputSchemaExtensions:  extractTopLevelExtensions(inputSchema),
	}

	// Normalise both sides through JSON to get consistent types (numbers
	// always float64, slices always []any), then sort "required" arrays,
	// which JSON Schema treats as sets.
	want := sortRequired(normaliseJSON(t, inputSchema))
	got := sortRequired(normaliseJSON(t, rebuildInputSchema(def)))
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("input schema round-trip (-want, +got):\n%s", diff)
	}
}

// rebuildInputSchema mirrors mcpserver's conversion of a Definition, producing
// the map[string]any it sets as mcp.Tool.InputSchema.
func rebuildInputSchema(def toolcall.Definition) map[string]any {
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
	if def.InputSchemaDescription != "" {
		schema["description"] = def.InputSchemaDescription
	}
	if len(def.InputSchemaDefs) > 0 {
		defs := make(map[string]any, len(def.InputSchemaDefs))
		for name, s := range def.InputSchemaDefs {
			defs[name] = toolcall.SchemaToMap(s)
		}
		schema["$defs"] = defs
	}
	maps.Copy(schema, def.InputSchemaExtensions)
	return schema
}

// sortRequired recursively sorts all "required" arrays in a JSON Schema value.
func sortRequired(v any) any {
	switch m := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(m))
		for k, val := range m {
			if arr, ok := val.([]any); ok && k == "required" {
				sorted := slices.Clone(arr)
				slices.SortFunc(sorted, func(a, b any) int {
					as, _ := a.(string)
					bs, _ := b.(string)
					return strings.Compare(as, bs)
				})
				out[k] = sorted
				continue
			}
			out[k] = sortRequired(val)
		}
		return out
	case []any:
		out := make([]any, len(m))
		for i, item := range m {
			out[i] = sortRequired(item)
		}
		return out
	}
	return v
}

// normaliseJSON marshals v to JSON and unmarshals it back so that all types
// are in the canonical JSON-decoded form (numbers → float64, arrays → []any).
func normaliseJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

// TestListingCoverage verifies that the testdata files contain the expected
// tools, catching any accidental truncation.
func TestListingCoverage(t *testing.T) {
	cases := []struct {
		file      string
		wantNames []string
	}{{
		file: "testdata/deploy-tools.json",
		wantNames: []string{
			"deploy_from_archive",
			"deploy_from_file_contents",
			"deploy_from_image",
			"get_service",
			"list_services",
		},
	}, {
		file: "testdata/cluster-tools.json",
		wantNames: []string{
			"apply_manifest",
			"delete_resource",
			"get_cluster",
			"get_logs",
			"get_resource",
			"list_clusters",
			"list_resources",
		},
	}, {
		file: "testdata/database-tools.json",
		wantNames: []string{
			"create_table",
			"drop_table",
			"execute_query",
		},
	}, {
		file: "testdata/tracker-tools.json",
		wantNames: []string{
			"create_attachment",
			"delete_attachment",
			"get_attachment",
			"list_issues",
		},
	}}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			tools := loadTools(t, tc.file)
			got := make([]string, 0, len(tools))
			for _, tool := range tools {
				got = append(got, tool.Name)
			}
			slices.Sort(got)
			if diff := cmp.Diff(tc.wantNames, got); diff != "" {
				t.Errorf("tool names (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestListingSchemaFeatures spot-checks that specific schema features in the
// listings are extracted into the right toolcall fields.
func TestListingSchemaFeatures(t *testing.T) {
	t.Run("deploy_from_image has $defs", func(t *testing.T) {
		tool := findTool(t, loadTools(t, "testdata/deploy-tools.json"), "deploy_from_image")
		defs := extractTopLevelDefs(tool.InputSchema)
		want := []string{"Container", "EnvVar", "EnvVarSource", "Port", "SecretRef", "Service", "Template"}
		if diff := cmp.Diff(want, slices.Sorted(maps.Keys(defs))); diff != "" {
			t.Errorf("$defs names (-want, +got):\n%s", diff)
		}
	})

	t.Run("deploy_from_image service parameter uses $ref", func(t *testing.T) {
		tool := findTool(t, loadTools(t, "testdata/deploy-tools.json"), "deploy_from_image")
		params := extractParameters(tool.InputSchema)
		if len(params) != 1 {
			t.Fatalf("parameter count: got = %d, wanted = 1", len(params))
		}
		if got := params[0].Name; got != "service" {
			t.Errorf("param name: got = %q, wanted = service", got)
		}
		if got := params[0].Ref; got != "#/$defs/Service" {
			t.Errorf("param Ref: got = %q, wanted = #/$defs/Service", got)
		}
	})

	t.Run("get_resource outputFormat keeps enum and vendor extension", func(t *testing.T) {
		tool := findTool(t, loadTools(t, "testdata/cluster-tools.json"), "get_resource")
		outputFormat := findParam(t, extractParameters(tool.InputSchema), "outputFormat")
		if len(outputFormat.Enum) == 0 {
			t.Error("outputFormat Enum: got = empty, wanted non-empty")
		}
		if _, ok := outputFormat.Extensions["x-example-enum-descriptions"]; !ok {
			t.Error("outputFormat missing x-example-enum-descriptions extension")
		}
	})

	t.Run("Service $defs entry keeps a property's vendor extension", func(t *testing.T) {
		tool := findTool(t, loadTools(t, "testdata/deploy-tools.json"), "deploy_from_image")
		service, ok := extractTopLevelDefs(tool.InputSchema)["Service"]
		if !ok {
			t.Fatal("missing Service in $defs")
		}
		nameProp, ok := service.Properties["name"]
		if !ok {
			t.Fatal("missing name property in Service schema")
		}
		if _, ok := nameProp.Extensions["x-example-identifier"]; !ok {
			t.Error("name property missing x-example-identifier extension")
		}
	})

	t.Run("deploy_from_archive keeps writeOnly", func(t *testing.T) {
		tool := findTool(t, loadTools(t, "testdata/deploy-tools.json"), "deploy_from_archive")
		sourceFile, ok := extractTopLevelDefs(tool.InputSchema)["SourceFile"]
		if !ok {
			t.Fatal("missing SourceFile in $defs")
		}
		content, ok := sourceFile.Properties["content"]
		if !ok {
			t.Fatal("missing content property in SourceFile")
		}
		if !content.WriteOnly {
			t.Error("content WriteOnly: got = false, wanted = true")
		}
	})

	t.Run("list_clusters readMask keeps format and pattern", func(t *testing.T) {
		tool := findTool(t, loadTools(t, "testdata/cluster-tools.json"), "list_clusters")
		readMask := findParam(t, extractParameters(tool.InputSchema), "readMask")
		if readMask.Format != "field-mask" {
			t.Errorf("readMask Format: got = %q, wanted = field-mask", readMask.Format)
		}
		if readMask.Pattern == "" {
			t.Error("readMask Pattern: got = empty, wanted non-empty")
		}
	})

	t.Run("list_clusters top-level description preserved", func(t *testing.T) {
		tool := findTool(t, loadTools(t, "testdata/cluster-tools.json"), "list_clusters")
		if extractTopLevelDescription(tool.InputSchema) == "" {
			t.Error("top-level description: got = empty, want non-empty")
		}
	})

	t.Run("list_resources keeps $ref in items", func(t *testing.T) {
		tool := findTool(t, loadTools(t, "testdata/cluster-tools.json"), "list_resources")
		selectors := findParam(t, extractParameters(tool.InputSchema), "selectors")
		if selectors.Items == nil {
			t.Fatal("selectors Items: got = nil")
		}
		if got := selectors.Items.Ref; got != "#/$defs/Selector" {
			t.Errorf("selectors Items.Ref: got = %q, wanted = #/$defs/Selector", got)
		}
	})

	t.Run("execute_query keeps $schema as a top-level extension", func(t *testing.T) {
		tool := findTool(t, loadTools(t, "testdata/database-tools.json"), "execute_query")
		if _, ok := extractTopLevelExtensions(tool.InputSchema)["$schema"]; !ok {
			t.Error("top-level extensions: missing $schema")
		}
	})

	t.Run("all deploy tools rebuild to an object schema", func(t *testing.T) {
		for _, tool := range loadTools(t, "testdata/deploy-tools.json") {
			got := rebuildInputSchema(toolcall.Definition{
				Name:                   tool.Name,
				Parameters:             extractParameters(tool.InputSchema),
				InputSchemaDefs:        extractTopLevelDefs(tool.InputSchema),
				InputSchemaDescription: extractTopLevelDescription(tool.InputSchema),
			})
			if got["type"] != "object" {
				t.Errorf("tool %q: rebuilt schema type: got = %v, wanted = object", tool.Name, got["type"])
			}
		}
	})

	t.Run("all property keys preserved across the cluster tools", func(t *testing.T) {
		for _, tool := range loadTools(t, "testdata/cluster-tools.json") {
			t.Run(tool.Name, func(t *testing.T) {
				rebuilt := rebuildInputSchema(toolcall.Definition{
					Name:                   tool.Name,
					Parameters:             extractParameters(tool.InputSchema),
					InputSchemaDefs:        extractTopLevelDefs(tool.InputSchema),
					InputSchemaDescription: extractTopLevelDescription(tool.InputSchema),
				})
				if diff := cmp.Diff(propertyNames(tool.InputSchema), propertyNames(rebuilt)); diff != "" {
					t.Errorf("property names (-want, +got):\n%s", diff)
				}
			})
		}
	})
}

// TestAnnotationsRoundTrip verifies that tool annotations (readOnly,
// destructive, idempotent, openWorld) survive the conversion from the MCP
// shape to toolcall.ToolAnnotations.
func TestAnnotationsRoundTrip(t *testing.T) {
	tools := loadTools(t, "testdata/tracker-tools.json")

	cases := []struct {
		name        string
		wantRO      bool
		wantDestroy bool
		wantIdem    bool
	}{{
		name:     "get_attachment",
		wantRO:   true,
		wantIdem: true,
	}, {
		name:        "delete_attachment",
		wantDestroy: true,
	}, {
		name: "create_attachment",
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool := findTool(t, tools, tc.name)
			if tool.Annotations == nil {
				t.Fatalf("%s: no annotations in testdata", tc.name)
			}
			got := extractAnnotations(mcpAnnotations(tool.Annotations))
			if got == nil {
				t.Fatal("annotations: got = nil")
			}
			if got.ReadOnly != tc.wantRO {
				t.Errorf("ReadOnly: got = %v, wanted = %v", got.ReadOnly, tc.wantRO)
			}
			if gotDestroy := got.Destructive != nil && *got.Destructive; gotDestroy != tc.wantDestroy {
				t.Errorf("Destructive: got = %v, wanted = %v", gotDestroy, tc.wantDestroy)
			}
			if got.Idempotent != tc.wantIdem {
				t.Errorf("Idempotent: got = %v, wanted = %v", got.Idempotent, tc.wantIdem)
			}
		})
	}
}

// mcpAnnotations converts the testdata annotation struct into the
// mcp.ToolAnnotations a server lists.
func mcpAnnotations(a *mcpToolAnnotations) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		ReadOnlyHint:    a.ReadOnlyHint,
		DestructiveHint: new(a.DestructiveHint),
		IdempotentHint:  a.IdempotentHint,
		OpenWorldHint:   new(a.OpenWorldHint),
	}
}

// loadTools parses a testdata file into a slice of mcpToolEntry values.
func loadTools(t *testing.T, file string) []mcpToolEntry {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("reading %s: %v", file, err)
	}
	var tools []mcpToolEntry
	if err := json.Unmarshal(raw, &tools); err != nil {
		t.Fatalf("parsing %s: %v", file, err)
	}
	return tools
}

// findTool returns the first tool with the given name.
func findTool(t *testing.T, tools []mcpToolEntry, name string) mcpToolEntry {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found", name)
	return mcpToolEntry{}
}

// findParam returns the parameter with the given name.
func findParam(t *testing.T, params []toolcall.Parameter, name string) toolcall.Parameter {
	t.Helper()
	for _, p := range params {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("parameter %q not found", name)
	return toolcall.Parameter{}
}

// propertyNames returns the sorted property names of a JSON Schema object.
func propertyNames(schema map[string]any) []string {
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return nil
	}
	return slices.Sorted(maps.Keys(props))
}
