/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

// paramHeaderPrefix starts the name of a header that mirrors an argument an
// input schema marks with x-mcp-header.
const paramHeaderPrefix = "Mcp-Param-"

// headerAnnotation is the input-schema keyword that marks an argument to
// mirror in a header. Its value is the header name after the prefix.
const headerAnnotation = "x-mcp-header"

// maxSafeInteger bounds the integers a header can carry: the largest that an
// IEEE 754 double holds exactly, 2^53 - 1.
const maxSafeInteger = 1<<53 - 1

// paramBinding maps an argument, by its path of property names from the
// schema root, to the header that mirrors it.
type paramBinding struct {
	path []string
	// header is the x-mcp-header value, without the Mcp-Param- prefix.
	header string
}

// JSON Schema keywords, other than "properties", whose values are
// subschemas. The specification allows x-mcp-header only on a property
// reached from the root through "properties" alone, so an annotation under
// any of these makes the event type invalid.
var (
	// The value is a schema or an array of schemas.
	subschemaKeywords = []string{
		"additionalItems", "additionalProperties", "allOf", "anyOf", "contains",
		"contentSchema", "else", "if", "items", "not", "oneOf", "prefixItems",
		"propertyNames", "then", "unevaluatedItems", "unevaluatedProperties",
	}
	// The value is an object whose values are schemas.
	subschemaMapKeywords = []string{"$defs", "definitions", "dependencies", "dependentSchemas", "patternProperties"}
)

// paramBindings returns the header bindings that inputSchema declares,
// sorted by path. It returns an error when an annotation breaks a rule of
// the specification: it sits on the root or outside "properties", it is on
// a property whose type is not string, integer or boolean, its value is not
// an HTTP token, or two annotations name the same header in any case. A
// client must not use an event type whose schema fails these rules.
func paramBindings(inputSchema any) ([]paramBinding, error) {
	if inputSchema == nil {
		return nil, nil
	}
	data, err := json.Marshal(inputSchema)
	if err != nil {
		return nil, fmt.Errorf("encoding the input schema: %w", err)
	}
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("decoding the input schema: %w", err)
	}
	m, ok := root.(map[string]any)
	if !ok {
		// A boolean schema carries no annotations.
		return nil, nil
	}
	if _, ok := m[headerAnnotation]; ok {
		return nil, errors.New("x-mcp-header is on the schema root")
	}
	w := &bindingWalk{seen: make(map[string]struct{})}
	if err := w.walk(m, nil, true); err != nil {
		return nil, err
	}
	slices.SortFunc(w.out, func(a, b paramBinding) int { return slices.Compare(a.path, b.path) })
	return w.out, nil
}

// bindingWalk collects the bindings of one input schema.
type bindingWalk struct {
	out []paramBinding
	// seen holds the header names found so far, in lower case.
	seen map[string]struct{}
}

// walk visits schema, found at path. reachable reports whether schema is the
// root or a property reached from it through "properties" alone.
func (w *bindingWalk) walk(schema map[string]any, path []string, reachable bool) error {
	if header, ok := schema[headerAnnotation]; ok && len(path) > 0 {
		if !reachable {
			return fmt.Errorf("x-mcp-header at %q is not on a property reached through \"properties\" alone", strings.Join(path, "."))
		}
		if err := w.add(schema, path, header); err != nil {
			return err
		}
	}
	props, _ := schema["properties"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(props)) {
		if sub, ok := props[name].(map[string]any); ok {
			if err := w.walk(sub, append(slices.Clip(path), name), reachable); err != nil {
				return err
			}
		}
	}
	for _, kw := range subschemaKeywords {
		switch v := schema[kw].(type) {
		case map[string]any:
			if err := w.walk(v, append(slices.Clip(path), kw), false); err != nil {
				return err
			}
		case []any:
			for i, sub := range v {
				if m, ok := sub.(map[string]any); ok {
					if err := w.walk(m, append(slices.Clip(path), kw, strconv.Itoa(i)), false); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, kw := range subschemaMapKeywords {
		subs, _ := schema[kw].(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(subs)) {
			if m, ok := subs[name].(map[string]any); ok {
				if err := w.walk(m, append(slices.Clip(path), kw, name), false); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// add checks the annotation header on the property schema at path and
// records its binding.
func (w *bindingWalk) add(schema map[string]any, path []string, header any) error {
	at := strings.Join(path, ".")
	switch t, _ := schema["type"].(string); t {
	case "string", "integer", "boolean":
	default:
		// The type came from the server: print it as JSON, which escapes
		// control characters.
		typ, _ := json.Marshal(schema["type"])
		return fmt.Errorf("x-mcp-header at %q is on a property of type %s, not string, integer or boolean", at, typ)
	}
	name, ok := header.(string)
	if !ok || name == "" {
		return fmt.Errorf("x-mcp-header at %q is not a non-empty string", at)
	}
	if i := strings.IndexFunc(name, func(c rune) bool { return !isTokenChar(c) }); i >= 0 {
		return fmt.Errorf("x-mcp-header %q at %q has a character that a header name cannot hold", name, at)
	}
	lower := strings.ToLower(name)
	if _, dup := w.seen[lower]; dup {
		return fmt.Errorf("x-mcp-header %q at %q names a header another property already uses", name, at)
	}
	w.seen[lower] = struct{}{}
	w.out = append(w.out, paramBinding{path: path, header: name})
	return nil
}

// isTokenChar reports whether c may appear in an HTTP field name (tchar in
// RFC 9110, section 5.6.2).
func isTokenChar(c rune) bool {
	switch {
	case c >= '0' && c <= '9', c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z':
		return true
	}
	return strings.ContainsRune("!#$%&'*+-.^_`|~", c)
}

// sameBindings reports whether a and b produce the same headers from the
// same arguments. Header names compare in any case.
func sameBindings(a, b []paramBinding) bool {
	byHeader := func(bs []paramBinding) map[string][]string {
		m := make(map[string][]string, len(bs))
		for _, binding := range bs {
			m[strings.ToLower(binding.header)] = binding.path
		}
		return m
	}
	return maps.EqualFunc(byHeader(a), byHeader(b), slices.Equal)
}

// paramHeaders returns the Mcp-Param-* headers that args carry under
// bindings, keyed by full header name. An argument that is absent or null
// gets no header. It returns an error when an argument holds a value a
// header cannot carry: anything but a string, a boolean, or an integer
// within 2^53 - 1 of zero.
func paramHeaders(bindings []paramBinding, args map[string]any) (map[string]string, error) {
	if len(bindings) == 0 {
		return nil, nil
	}
	// Read the arguments as they go on the wire, so that each header holds
	// what the server reads in the body.
	data, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("encoding the arguments: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decoding the arguments: %w", err)
	}
	headers := make(map[string]string, len(bindings))
	for _, b := range bindings {
		v, ok := lookupArgument(raw, b.path)
		if !ok || string(v) == "null" {
			continue
		}
		s, err := headerValue(v)
		if err != nil {
			return nil, fmt.Errorf("argument %q for header %s%s: %w", strings.Join(b.path, "."), paramHeaderPrefix, b.header, err)
		}
		headers[paramHeaderPrefix+b.header] = encodeHeaderValue(s)
	}
	return headers, nil
}

// lookupArgument returns the value at path in args, and whether it is there.
// A value on the path that is not an object ends the lookup.
func lookupArgument(args map[string]json.RawMessage, path []string) (json.RawMessage, bool) {
	obj := args
	for i, name := range path {
		v, ok := obj[name]
		if !ok {
			return nil, false
		}
		if i == len(path)-1 {
			return v, true
		}
		obj = nil
		if err := json.Unmarshal(v, &obj); err != nil {
			return nil, false
		}
	}
	return nil, false
}

// headerValue returns the text of the JSON value v for a header: a string as
// is, a boolean as true or false, an integer in decimal.
func headerValue(v json.RawMessage) (string, error) {
	if len(v) == 0 {
		return "", errors.New("the value is empty")
	}
	switch v[0] {
	case '"':
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return "", err
		}
		return s, nil
	case 't', 'f':
		return string(v), nil
	case '{', '[':
		return "", errors.New("the value is not a string, integer or boolean")
	}
	// JSON can also write an integer as 5.0 or 5e2, and the server compares
	// values, not spellings.
	n, err := strconv.ParseFloat(string(v), 64)
	if err != nil || n != math.Trunc(n) || math.Abs(n) > maxSafeInteger {
		return "", fmt.Errorf("the number %s is not an integer within 2^53 - 1 of zero", v)
	}
	return strconv.FormatInt(int64(n), 10), nil
}
