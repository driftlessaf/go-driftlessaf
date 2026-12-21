/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpevents

import "time"

// ListPause is listPause, for the external tests.
const ListPause = listPause

// SetNow makes c read the time from now. Call it before c is used.
func SetNow(c *Client, now func() time.Time) { c.now = now }
