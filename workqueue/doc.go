/*
Copyright 2024 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Generate the proto definitions
//go:generate protoc -I . --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative workqueue.proto

// Package workqueue contains an interface for a simple key
// workqueue abstraction.
//
// # Metrics
//
// The GCS implementation exports the following Prometheus metrics:
//
//   - workqueue_in_progress_keys: The number of keys currently being processed
//   - workqueue_queued_keys: The number of keys currently in the backlog
//   - workqueue_queued_keys_by_priority_class: workqueue_queued_keys split by priority class (priority/100, e.g. "5xx")
//   - workqueue_queued_keys_lower_bound: The queued object count refreshed on every capacity-aware pass; exact with an open slot and bounded while at capacity
//   - workqueue_notbefore_keys: The number of keys waiting on a 'not before' time (last complete value while at capacity)
//   - workqueue_max_attempts: The maximum number of attempts for any queued or in-progress task (last complete value while at capacity)
//   - workqueue_process_latency_seconds: The duration taken to process a key
//   - workqueue_wait_latency_seconds: The duration the key waited to start
//   - workqueue_added_keys: The total number of queue requests
//   - workqueue_deduped_keys: The total number of keys that were deduped
//   - workqueue_attempts_at_completion: The number of attempts for successfully completed tasks
//   - workqueue_dead_lettered_keys: The number of keys currently in the dead letter queue
//   - workqueue_capacity_aware_enumeration_errors_total: Failed bounded dead-letter or queued-depth reads while dispatch was at capacity
//   - workqueue_completions_total: The number of final outcomes reached by keys, by status (success or dead-lettered). A key counts more than once when another attempt takes it over while it finishes
//   - workqueue_time_to_completion_seconds: The time from first queue to final outcome (success or dead-letter). The metric captures the full lifecycle duration including all retry attempts and backoff delays.
//
// All metrics include service_name and revision_name labels. Additional labels vary by metric.
package workqueue
