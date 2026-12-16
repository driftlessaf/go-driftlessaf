/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package schema_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"chainguard.dev/driftlessaf/agents/judge"
	"chainguard.dev/driftlessaf/agents/schema"
	"github.com/google/go-cmp/cmp"
	"github.com/invopop/jsonschema"
)

func TestReflect(t *testing.T) {
	type nested struct {
		Value string `json:"value" jsonschema:"description=Nested value"`
	}
	type sample struct {
		Name   string  `json:"name" jsonschema:"description=Name,required"`
		Count  int     `json:"count,omitempty"`
		Nested *nested `json:"nested,omitempty"`
	}

	s := schema.Reflect(&sample{})
	if s == nil {
		t.Fatal("schema: got = nil, want = non-nil")
	}

	if len(s.Required) != 1 || s.Required[0] != "name" {
		t.Fatalf("required: got = %#v, want = [name]", s.Required)
	}

	props := s.Properties
	if props == nil {
		t.Fatal("properties: got = nil, want = non-nil")
	}

	name, ok := props.Get("name")
	if !ok {
		t.Fatal("missing name property")
	}
	if name.Description != "Name" {
		t.Fatalf("description: got = %q, want = %q", name.Description, "Name")
	}

	nestedSchema, ok := props.Get("nested")
	if !ok {
		t.Fatal("missing nested property")
	}
	nestedProps := nestedSchema.Properties
	if nestedProps == nil {
		t.Fatal("nested properties: got = nil, want = non-nil")
	}
	valueSchema, ok := nestedProps.Get("value")
	if !ok {
		t.Fatal("missing nested value property")
	}
	if valueSchema.Description != "Nested value" {
		t.Fatalf("nested description: got = %q, want = %q", valueSchema.Description, "Nested value")
	}
}

// describedEnum lists its values and their meanings the way a generated
// JSONSchemaExtend does.
type describedEnum string

func (describedEnum) JSONSchemaExtend(s *jsonschema.Schema) {
	s.Enum = []any{"RED", "GREEN", "UNKNOWN"}
	s.Extras = map[string]any{
		schema.EnumDescriptionsKey: []string{"Stop", "Go", ""},
	}
}

func TestReflectDescribesEnumValues(t *testing.T) {
	type sample struct {
		Described   describedEnum   `json:"described" jsonschema:"description=The light's colour"`
		Undescribed describedEnum   `json:"undescribed"`
		List        []describedEnum `json:"list" jsonschema:"description=Colours in order"`
	}

	got := map[string]any{}
	for name, prop := range schema.Reflect(&sample{}).Properties.FromOldest() {
		encoded, err := json.Marshal(prop)
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		var decoded any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("unmarshal %s: %v", name, err)
		}
		got[name] = decoded
	}

	enum := []any{"RED", "GREEN", "UNKNOWN"}
	want := map[string]any{
		"described": map[string]any{
			"type":        "string",
			"enum":        enum,
			"description": "The light's colour\n\n- RED: Stop\n- GREEN: Go",
		},
		"undescribed": map[string]any{
			"type":        "string",
			"enum":        enum,
			"description": "- RED: Stop\n- GREEN: Go",
		},
		"list": map[string]any{
			"type":        "array",
			"description": "Colours in order",
			"items": map[string]any{
				"type":        "string",
				"enum":        enum,
				"description": "- RED: Stop\n- GREEN: Go",
			},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("enum properties (-want +got):\n%s", diff)
	}
}

// TestRealAgentTypeSchemas validates schema generation works correctly with actual production agent types,
// ensuring all types from simple to complex have proper structure and descriptions.
func TestRealAgentTypeSchemas(t *testing.T) {
	tests := []struct {
		name string
		test func(t *testing.T)
	}{{
		name: "validates_schema_structure",
		test: func(t *testing.T) {
			// This test validates that the schema generator produces correct structure
			// For specific agent type validation, see agents/internal/tooling/submitresulttest/schema_test.go
			// which tests the full integration with real agent response types.

			type simpleStruct struct {
				Name  string `json:"name" jsonschema:"description=Name field"`
				Count int    `json:"count" jsonschema:"description=Count field"`
			}

			s := schema.Reflect(&simpleStruct{})

			// Validate basic structure
			if s.Type != "object" {
				t.Errorf("type: got = %s, want = object", s.Type)
			}

			// Validate properties exist
			nameProp, ok := s.Properties.Get("name")
			if !ok {
				t.Error("missing name property")
			}
			if nameProp.Description != "Name field" {
				t.Errorf("description: got = %q, want = %q", nameProp.Description, "Name field")
			}
		},
	}, {
		name: "handles_nested_structures",
		test: func(t *testing.T) {
			type innerStruct struct {
				Value string `json:"value" jsonschema:"description=Inner value"`
			}
			type outerStruct struct {
				Items []innerStruct `json:"items" jsonschema:"description=List of items"`
			}

			s := schema.Reflect(&outerStruct{})

			itemsProp, ok := s.Properties.Get("items")
			if !ok || itemsProp.Type != "array" {
				t.Error("items should be array")
			}
			if itemsProp.Description != "List of items" {
				t.Errorf("description: got = %q, want = %q", itemsProp.Description, "List of items")
			}

			// Validate nested object in array
			if itemsProp.Items.Type != "object" {
				t.Error("items should contain objects")
			}
			valueProp, ok := itemsProp.Items.Properties.Get("value")
			if !ok {
				t.Error("missing nested value property")
			}
			if valueProp.Description != "Inner value" {
				t.Errorf("nested description: got = %q, want = %q", valueProp.Description, "Inner value")
			}
		},
	}}

	for _, tt := range tests {
		t.Run(tt.name, tt.test)
	}
}

// TestJudgeTypeSchema validates that the judge result type generates correct schema.
// Tests for other agent types (fixer, loganalyzer, qackage, version) remain in
// agents/internal/schema/generator_test.go since those types are private.
func TestJudgeTypeSchema(t *testing.T) {
	tests := []struct {
		name           string
		responseType   any
		expectedSchema string // JSON representation of expected schema
	}{{
		name:         "judge_judgement",
		responseType: &judge.Judgement{},
		expectedSchema: `{
			"type": "object",
			"properties": {
				"mode": {
					"type": "string"
				},
				"score": {
					"type": "number"
				},
				"reasoning": {
					"type": "string"
				},
				"suggestions": {
					"type": "array",
					"items": {
						"type": "string"
					}
				}
			}
		}`,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			generatedSchema := schema.Reflect(tt.responseType)
			if generatedSchema == nil {
				t.Fatal("generated schema: got = nil, want = non-nil")
			}

			actualJSON, err := json.MarshalIndent(generatedSchema, "", "  ")
			if err != nil {
				t.Fatalf("failed to marshal actual schema: %v", err)
			}

			var expected map[string]any
			if err := json.Unmarshal([]byte(tt.expectedSchema), &expected); err != nil {
				t.Fatalf("failed to parse expected schema: %v", err)
			}

			var actual map[string]any
			if err := json.Unmarshal(actualJSON, &actual); err != nil {
				t.Fatalf("failed to parse actual schema: %v", err)
			}

			if err := compareSchemas(expected, actual, ""); err != nil {
				t.Errorf("schema: got = %s, want = match; mismatch: %v", string(actualJSON), err)
			}
		})
	}
}

// compareSchemas recursively compares expected (subset) with actual schema
func compareSchemas(expected, actual map[string]any, path string) error {
	for key, expectedVal := range expected {
		currentPath := path + "." + key
		if currentPath == "."+key {
			currentPath = key
		}

		actualVal, ok := actual[key]
		if !ok {
			return fmt.Errorf("missing key %q in actual schema", currentPath)
		}

		switch expV := expectedVal.(type) {
		case map[string]any:
			actV, ok := actualVal.(map[string]any)
			if !ok {
				return fmt.Errorf("at %q: expected object, got %T", currentPath, actualVal)
			}
			if err := compareSchemas(expV, actV, currentPath); err != nil {
				return err
			}

		case []any:
			actV, ok := actualVal.([]any)
			if !ok {
				return fmt.Errorf("at %q: expected array, got %T", currentPath, actualVal)
			}
			if len(expV) > 0 && len(actV) > 0 {
				if expObj, ok := expV[0].(map[string]any); ok {
					if actObj, ok := actV[0].(map[string]any); ok {
						if err := compareSchemas(expObj, actObj, currentPath+"[0]"); err != nil {
							return err
						}
					}
				}
			}

		case string:
			actV, ok := actualVal.(string)
			if !ok {
				return fmt.Errorf("at %q: expected string %q, got %T=%v", currentPath, expV, actualVal, actualVal)
			}
			if !strings.EqualFold(expV, actV) {
				return fmt.Errorf("at %q: expected %q, got %q", currentPath, expV, actV)
			}

		default:
			if expectedVal != actualVal {
				return fmt.Errorf("at %q: expected %v, got %v", currentPath, expectedVal, actualVal)
			}
		}
	}
	return nil
}
