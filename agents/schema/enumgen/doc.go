/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package enumgen generates the JSONSchemaExtend method of a string enum type
// from the type's constants. The method lists the constants' values in the
// schema's enum, and records the comment on each constant under the
// schema.EnumDescriptionsKey extension. schema.Generator moves the extension
// into the schema's description, which models read.
//
// Run it through the enumgen command from a go:generate directive beside the
// type, and keep the generated file current with a test that compares it with
// [Generate]'s output.
package enumgen
