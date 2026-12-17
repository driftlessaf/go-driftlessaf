# DriftlesAF workqueue

The DriftlesAF workqueue provides a GCS-backed state persistence with retry,
exponential backoff, and concurrency control.

The workqueue is used with the reconciler bots found in `/reconcilers` and the
agentic AI infrastructure tools found in `/agents`.

## Breaking change: dispatch-control APIs removed

The migration-only dispatch-control integration no longer exposes
`dispatcher.PassGate`, `dispatcher.WithPassGate`,
`workqueue.TrackMutationErrors`, `workqueue.ReportMutationError`, and
`gcs.DispatchPassPrefix`. Remove references to these APIs from callers.
Applications that need to pause claims must coordinate dispatcher execution
outside these APIs. Queues that did not enable the integration keep their
default dispatch behavior.
