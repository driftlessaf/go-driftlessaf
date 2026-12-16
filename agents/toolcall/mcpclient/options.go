/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpclient

import "time"

const defaultToolTimeout = 30 * time.Second

// Option configures MCPTools behavior.
type Option[T any] func(*MCPTools[T])

// WithAuth sets the Authenticator used for HTTP requests to MCP servers.
// The authenticator is called on every request to a configured server, and
// only for that server's scheme, host and port, so it can add credentials
// based on the request URL.
func WithAuth[T any](auth Authenticator) Option[T] {
	return func(m *MCPTools[T]) { m.auth = auth }
}

// WithToolTimeout sets the maximum duration for a single MCP tool call.
// Defaults to 30 seconds if not specified.
func WithToolTimeout[T any](d time.Duration) Option[T] {
	return func(m *MCPTools[T]) { m.toolTimeout = d }
}
