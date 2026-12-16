/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package schema provides JSON schema generation utilities for AI agent tool
// definitions.
//
// Use NewGenerator or the package-level Reflect and ReflectType helpers to
// derive JSON schemas from Go types. The generator is pre-configured with
// defaults suitable for tool input schemas.
//
// An enum type can describe each of its values by setting the
// EnumDescriptionsKey extension in its JSONSchemaExtend method, as a
// []string in the order of the schema's Enum. The generator lists each
// described value in the description of every schema that uses the type,
// after any description from the field's tag, and removes the extension.
// Package enumgen generates such a method from the comments on the type's
// constants.
package schema
