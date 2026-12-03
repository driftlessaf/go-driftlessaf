/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package runtimecontrol reads and generation-protects schema-1 GCS runtime
// controls. Missing records are disabled; read and decoding failures are errors.
// Readers do not cache enabled state. Callers own authorization and gate scope.
package runtimecontrol
