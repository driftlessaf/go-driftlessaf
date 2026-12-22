/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import "time"

// ListPause is listPause, for the external tests.
const ListPause = listPause

// CopyEventTypes gives dst the event types that src last listed, so that a
// poll on dst sends no events/list first. Call it before dst is used.
func CopyEventTypes(dst, src *Client) { dst.bindings, dst.gen = src.bindings, src.gen }

// SetNow makes c read the time from now. Call it before c is used.
func SetNow(c *Client, now func() time.Time) { c.now = now }
