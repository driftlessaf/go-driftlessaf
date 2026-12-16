/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package schema

import (
	"fmt"
	"strings"

	"github.com/invopop/jsonschema"
)

// describeEnums moves the EnumDescriptionsKey extension of s and of every
// subschema into that schema's description, and removes the extension.
//
// A struct field's description tag replaces the description set by its
// type's JSONSchemaExtend, but leaves Extras in place, so an enum type records
// its value descriptions there. Model providers read descriptions and do not
// read unknown keywords.
func describeEnums(s *jsonschema.Schema) {
	if s == nil {
		return
	}

	describeEnumValues(s)

	if s.Properties != nil {
		for _, sub := range s.Properties.FromOldest() {
			describeEnums(sub)
		}
	}

	for _, subs := range [][]*jsonschema.Schema{s.AllOf, s.AnyOf, s.OneOf, s.PrefixItems} {
		for _, sub := range subs {
			describeEnums(sub)
		}
	}

	for _, subs := range []map[string]*jsonschema.Schema{s.Definitions, s.DependentSchemas, s.PatternProperties} {
		for _, sub := range subs {
			describeEnums(sub)
		}
	}

	for _, sub := range []*jsonschema.Schema{
		s.Not, s.If, s.Then, s.Else, s.Items, s.Contains,
		s.AdditionalProperties, s.PropertyNames, s.ContentSchema,
	} {
		describeEnums(sub)
	}
}

// describeEnumValues appends a line for each enum value that has a non-empty
// description to s.Description. The extension's value is a []string in the
// order of s.Enum.
func describeEnumValues(s *jsonschema.Schema) {
	raw, ok := s.Extras[EnumDescriptionsKey]
	if !ok {
		return
	}

	delete(s.Extras, EnumDescriptionsKey)
	if len(s.Extras) == 0 {
		s.Extras = nil
	}

	descriptions, _ := raw.([]string)
	lines := make([]string, 0, len(descriptions))
	for i, value := range s.Enum {
		if i >= len(descriptions) || descriptions[i] == "" {
			continue
		}

		lines = append(lines, fmt.Sprintf("- %v: %s", value, descriptions[i]))
	}

	if len(lines) == 0 {
		return
	}

	list := strings.Join(lines, "\n")
	if s.Description == "" {
		s.Description = list
		return
	}

	s.Description += "\n\n" + list
}
