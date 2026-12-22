/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package mcpeventsreconciler follows the events of a Model Context Protocol
// (MCP) server from a workqueue. It polls the server through
// [chainguard.dev/driftlessaf/agents/toolcall/mcpevents] and calls a
// [Handler] with what it finds.
//
// One workqueue key is one [Subscription]. Each reconcile polls the server,
// calls the handler, saves the cursor and asks to be requeued. The workqueue
// provides the rest: one worker for a key, retries, and the dead-letter queue.
//
// # Events are hints
//
// The events extension allows duplicates, late events and gaps. A handler
// should use an event to decide what to look at, and then read the real state,
// for example with one of the server's tools. [Batch.Resync] tells it that
// events may be missing, so that it reads the state without waiting for one.
//
// The reconciler saves the cursor after the handler succeeds. A handler that
// fails, or a process that stops before the save, gets the same events again.
// A handler must therefore be safe to run twice.
//
// # Untrusted data
//
// Events come from the server. Treat their data as a tool result: do not put
// it in a prompt as it is, and do not take a decision about access from it.
//
// Subscriptions come from the program's configuration. A key only names one,
// so that enqueuing a key cannot choose what to subscribe to.
//
// # Waiting
//
// Between polls, the reconciler waits as long as the server asks, but at least
// 30 seconds, which [WithPollFloor] changes, and at most
// [workqueue.MaximumRequeueFloor]. The workqueue's dispatcher adds its own
// delay. While the server has more events ready, one reconcile reads up to 10
// pages.
//
// # Errors
//
// A subscription never ends in silence. When the server ends it, the key goes
// to the dead-letter queue at once: the caller is forbidden, the event type is
// gone or not supported, or the arguments are not valid. When the server
// reports that the event type's schema changed, the reconciler starts over
// from now, once, and sets Resync.
//
// Every other error is returned to the workqueue, which retries with a growing
// delay and moves the key to the dead-letter queue when its attempts run out.
// The cursor does not move, so a later success reads what the server still
// keeps.
//
// # Starting and recovering
//
// Enqueue [Reconciler.Keys] when the program is deployed, and again every few
// hours. That starts new subscriptions and restarts those in the dead-letter
// queue. Do not enqueue them more often than a failing key needs to use up its
// attempts: an enqueue that cuts a retry delay short also resets the attempt
// count. Enqueuing a key leaves its entry in the dead-letter queue, which keeps
// an alert on that queue firing until the entry is retried from there or
// deleted.
//
// # State
//
// The state of a subscription is one object in a [Store], at most a few tens
// of kilobytes. It holds the cursor and hashes of the last 256 event IDs, which
// remove duplicates between polls. It holds no event data. The object of a
// removed subscription stays in the store.
//
// # Thread safety
//
// A [Reconciler] is safe for concurrent use. Its reconciles share one MCP
// session. It opens another when that one is no longer usable.
package mcpeventsreconciler
