/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import (
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func TestParamBindings(t *testing.T) {
	tests := []struct {
		name string
		// schema is the input schema as JSON. Empty means a nil schema.
		schema  string
		want    []paramBinding
		wantErr bool
	}{{
		name: "nil schema",
	}, {
		name:   "boolean schema",
		schema: `true`,
	}, {
		name:   "no annotations",
		schema: `{"type":"object","properties":{"package":{"type":"string"}}}`,
	}, {
		name: "annotations on top-level properties",
		schema: `{"type":"object","properties":{
			"package":{"type":"string","x-mcp-header":"Package"},
			"limit":{"type":"integer","x-mcp-header":"Limit"},
			"draft":{"type":"boolean","x-mcp-header":"Draft"},
			"note":{"type":"string"}}}`,
		want: []paramBinding{
			{path: []string{"draft"}, header: "Draft"},
			{path: []string{"limit"}, header: "Limit"},
			{path: []string{"package"}, header: "Package"},
		},
	}, {
		name: "annotation on a nested property",
		schema: `{"type":"object","properties":{
			"repo":{"type":"object","properties":{"owner":{"type":"string","x-mcp-header":"Owner"}}},
			"extra":true}}`,
		want: []paramBinding{{path: []string{"repo", "owner"}, header: "Owner"}},
	}, {
		name:    "annotation on the root",
		schema:  `{"type":"object","x-mcp-header":"Root"}`,
		wantErr: true,
	}, {
		name:    "annotation under items",
		schema:  `{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string","x-mcp-header":"Tag"}}}}`,
		wantErr: true,
	}, {
		name:    "annotation under anyOf",
		schema:  `{"type":"object","anyOf":[{"properties":{"a":{"type":"string","x-mcp-header":"A"}}}]}`,
		wantErr: true,
	}, {
		name:    "annotation under $defs",
		schema:  `{"type":"object","$defs":{"d":{"type":"string","x-mcp-header":"D"}}}`,
		wantErr: true,
	}, {
		name:    "annotation under additionalProperties",
		schema:  `{"type":"object","additionalProperties":{"type":"string","x-mcp-header":"Extra"}}`,
		wantErr: true,
	}, {
		name:    "number property",
		schema:  `{"type":"object","properties":{"score":{"type":"number","x-mcp-header":"Score"}}}`,
		wantErr: true,
	}, {
		name:    "property without a type",
		schema:  `{"type":"object","properties":{"package":{"x-mcp-header":"Package"}}}`,
		wantErr: true,
	}, {
		name:    "property with a list of types",
		schema:  `{"type":"object","properties":{"package":{"type":["string","null"],"x-mcp-header":"Package"}}}`,
		wantErr: true,
	}, {
		name:    "header name that is not a string",
		schema:  `{"type":"object","properties":{"package":{"type":"string","x-mcp-header":42}}}`,
		wantErr: true,
	}, {
		name:    "empty header name",
		schema:  `{"type":"object","properties":{"package":{"type":"string","x-mcp-header":""}}}`,
		wantErr: true,
	}, {
		name:    "header name with a space",
		schema:  `{"type":"object","properties":{"package":{"type":"string","x-mcp-header":"Pack age"}}}`,
		wantErr: true,
	}, {
		name:    "header name with a non-ASCII letter",
		schema:  `{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Région"}}}`,
		wantErr: true,
	}, {
		name: "header name used twice in different case",
		schema: `{"type":"object","properties":{
			"region":{"type":"string","x-mcp-header":"Region"},
			"zone":{"type":"string","x-mcp-header":"region"}}}`,
		wantErr: true,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var schema any
			if tc.schema != "" {
				if err := json.Unmarshal([]byte(tc.schema), &schema); err != nil {
					t.Fatalf("test schema: %v", err)
				}
			}

			got, err := paramBindings(schema)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("paramBindings: got = %v, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("paramBindings: %v", err)
			}
			if diff := cmp.Diff(tc.want, got, cmp.AllowUnexported(paramBinding{})); diff != "" {
				t.Errorf("paramBindings (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestParamHeaders(t *testing.T) {
	bindings := []paramBinding{
		{path: []string{"draft"}, header: "Draft"},
		{path: []string{"limit"}, header: "Limit"},
		{path: []string{"package"}, header: "Package"},
		{path: []string{"repo", "owner"}, header: "Owner"},
	}
	tests := []struct {
		name    string
		args    map[string]any
		want    map[string]string
		wantErr bool
	}{{
		name: "no arguments",
	}, {
		name: "string",
		args: map[string]any{"package": "curl"},
		want: map[string]string{"Mcp-Param-Package": "curl"},
	}, {
		name: "string that is not header-safe",
		args: map[string]any{"package": "café"},
		want: map[string]string{"Mcp-Param-Package": "=?base64?Y2Fmw6k=?="},
	}, {
		name: "empty string",
		args: map[string]any{"package": ""},
		want: map[string]string{"Mcp-Param-Package": ""},
	}, {
		name: "integers and booleans",
		args: map[string]any{"limit": 42, "draft": false},
		want: map[string]string{"Mcp-Param-Limit": "42", "Mcp-Param-Draft": "false"},
	}, {
		name: "negative integer",
		args: map[string]any{"limit": int64(-7)},
		want: map[string]string{"Mcp-Param-Limit": "-7"},
	}, {
		name: "whole float",
		args: map[string]any{"limit": float64(3)},
		want: map[string]string{"Mcp-Param-Limit": "3"},
	}, {
		name: "largest safe integer",
		args: map[string]any{"limit": int64(1<<53 - 1)},
		want: map[string]string{"Mcp-Param-Limit": "9007199254740991"},
	}, {
		name: "nested argument",
		args: map[string]any{"repo": map[string]any{"owner": "example-org"}},
		want: map[string]string{"Mcp-Param-Owner": "example-org"},
	}, {
		name: "null argument",
		args: map[string]any{"package": nil},
	}, {
		name: "value on the path that is not an object",
		args: map[string]any{"repo": "example-org"},
	}, {
		name: "integer written with a decimal point",
		args: map[string]any{"limit": json.Number("5.0")},
		want: map[string]string{"Mcp-Param-Limit": "5"},
	}, {
		name: "integer written with an exponent",
		args: map[string]any{"limit": json.Number("5e2")},
		want: map[string]string{"Mcp-Param-Limit": "500"},
	}, {
		name:    "fraction",
		args:    map[string]any{"limit": 1.5},
		wantErr: true,
	}, {
		name:    "integer beyond the safe range",
		args:    map[string]any{"limit": int64(1 << 53)},
		wantErr: true,
	}, {
		name:    "object",
		args:    map[string]any{"package": map[string]any{"name": "curl"}},
		wantErr: true,
	}, {
		name:    "array",
		args:    map[string]any{"package": []string{"curl"}},
		wantErr: true,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := paramHeaders(bindings, tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("paramHeaders: got = %v, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("paramHeaders: %v", err)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("paramHeaders (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestSameBindings(t *testing.T) {
	region := []paramBinding{{path: []string{"region"}, header: "Region"}}
	tests := []struct {
		name string
		a, b []paramBinding
		want bool
	}{{
		name: "both empty",
		want: true,
	}, {
		name: "same",
		a:    region,
		b:    []paramBinding{{path: []string{"region"}, header: "Region"}},
		want: true,
	}, {
		name: "header name in another case",
		a:    region,
		b:    []paramBinding{{path: []string{"region"}, header: "region"}},
		want: true,
	}, {
		name: "header moved to another argument",
		a:    region,
		b:    []paramBinding{{path: []string{"zone"}, header: "Region"}},
	}, {
		name: "header renamed",
		a:    region,
		b:    []paramBinding{{path: []string{"region"}, header: "Zone"}},
	}, {
		name: "header added",
		a:    region,
		b:    append(region, paramBinding{path: []string{"zone"}, header: "Zone"}),
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameBindings(tc.a, tc.b); got != tc.want {
				t.Errorf("sameBindings: got = %t, want = %t", got, tc.want)
			}
		})
	}
}
