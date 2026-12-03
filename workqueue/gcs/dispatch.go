/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package gcs

// DispatchPassPrefix reserves durable dispatch-pass markers outside queued,
// in-progress and dead-letter work keys. Queue capture/replay must refuse an
// inventory with any remaining marker. Markers do not expire as queue leases.
const DispatchPassPrefix = "dispatch-passes/"
