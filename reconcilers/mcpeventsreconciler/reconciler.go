/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package mcpeventsreconciler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/mcpevents"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/chainguard-dev/clog"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultPollFloor        = 30 * time.Second
	defaultMaxSubscriptions = 100

	// maxPages and maxDrain bound one reconcile while the server has more
	// events ready. A reconcile that ran into the dispatcher's deadline would
	// count as a failure of a subscription that is only busy.
	maxPages = 10
	maxDrain = 30 * time.Second
)

// Subscription is one event type to follow, with its arguments.
type Subscription struct {
	// Key is the workqueue key that names the subscription. It is required,
	// and unique in a Reconciler and in its Store.
	Key string
	// Event is the name of the event type. It is required.
	Event string
	// Arguments are the arguments of the event type. Do not change them
	// after New. Changing them in the configuration starts the subscription
	// over from now.
	Arguments map[string]any
	// MaxAge, when positive, skips older events after a pause, such as an
	// outage. The handler then gets a Batch with Resync set.
	MaxAge time.Duration
	// MaxEvents, when positive, caps the events of one poll. Lower it when
	// the server's responses are larger than mcpevents accepts.
	MaxEvents int
}

// Batch is what one poll found.
type Batch struct {
	// Events are the new events, in the order the server sent them. Their
	// data is untrusted.
	Events []*mcpevents.Occurrence
	// Resync reports that events may be missing before this batch, so the
	// handler should read the state it cares about. It is set on the first
	// poll of a subscription, after its event type or arguments changed, and
	// when the server skipped events. Events may then be empty.
	Resync bool
}

// Handler acts on a Batch. The reconciler calls it only for a batch that has
// events or has Resync set.
//
// The reconciler saves its position when Handler returns nil. After an error,
// the workqueue retries and Handler gets the events again:
//
//   - [workqueue.RequeueAfter] and [workqueue.RequeueNotBefore] choose the
//     delay, of at least one second, and use up no attempt.
//   - [workqueue.DeadLetterError] ends the subscription until its key is
//     enqueued again. So does [workqueue.NonRetriableError], because dropping
//     the key would end it with only a log line.
//   - [workqueue.QueueKeys] is not supported, because it completes the key.
//     The reconciler treats it as a DeadLetterError. To start other work,
//     enqueue it with a workqueue client on that work's own queue.
//   - Any other error is retried with the workqueue's growing delay.
type Handler func(ctx context.Context, sub Subscription, batch Batch) error

// Reconciler follows the subscriptions of one MCP server.
type Reconciler struct {
	workqueue.UnimplementedWorkqueueServiceServer

	sessions *sessions
	store    Store
	handle   Handler
	subs     map[string]subscription

	pollFloor        time.Duration
	maxSubscriptions int

	// now is time.Now, except in tests.
	now func() time.Time
}

// subscription is a Subscription with its digest.
type subscription struct {
	Subscription
	digest string
}

// Option configures a [Reconciler].
type Option func(*Reconciler)

// WithPollFloor sets the shortest wait between two reconciles of a
// subscription, from one second to [workqueue.MaximumRequeueFloor]. The default
// is 30 seconds. Every wait costs a poll, a write to the workqueue and, when
// the cursor moved, a write to the Store.
func WithPollFloor(d time.Duration) Option {
	return func(r *Reconciler) { r.pollFloor = d }
}

// WithMaxSubscriptions sets how many subscriptions New accepts. The default is
// 100. Each one polls the server at every wait, so the server's load grows with
// their number.
func WithMaxSubscriptions(n int) Option {
	return func(r *Reconciler) { r.maxSubscriptions = n }
}

// New returns a Reconciler that calls handle with the events of subs.
//
// connect opens a session that an [mcpevents.Client] can use. mcpclient.Connect
// opens such sessions. A connect that does not use it must register the events
// methods with [mcpevents.AddMethods] and send the session's HTTP requests
// through [mcpevents.NewTransport], which sets the headers that polls need and
// limits the size of a response.
//
// New does not call connect: the first reconcile does. The Reconciler closes
// the sessions it opens.
func New(connect func(context.Context) (*mcp.ClientSession, error), store Store, handle Handler, subs []Subscription, opts ...Option) (*Reconciler, error) {
	if connect == nil || store == nil || handle == nil {
		return nil, errors.New("mcpeventsreconciler: connect, store and handle are required")
	}
	r := &Reconciler{
		sessions:         newSessions(connect),
		store:            store,
		handle:           handle,
		subs:             make(map[string]subscription, len(subs)),
		pollFloor:        defaultPollFloor,
		maxSubscriptions: defaultMaxSubscriptions,
		now:              time.Now,
	}
	for _, opt := range opts {
		opt(r)
	}
	if r.pollFloor < time.Second || r.pollFloor > workqueue.MaximumRequeueFloor {
		return nil, fmt.Errorf("mcpeventsreconciler: poll floor %v is not between 1s and %v", r.pollFloor, workqueue.MaximumRequeueFloor)
	}
	if len(subs) > r.maxSubscriptions {
		return nil, fmt.Errorf("mcpeventsreconciler: %d subscriptions, more than the limit of %d", len(subs), r.maxSubscriptions)
	}
	for i, sub := range subs {
		if sub.Key == "" || sub.Event == "" {
			return nil, fmt.Errorf("mcpeventsreconciler: subscription %d has no key or no event", i)
		}
		if sub.MaxAge < 0 || sub.MaxEvents < 0 {
			return nil, fmt.Errorf("mcpeventsreconciler: subscription %q has a negative limit", sub.Key)
		}
		if _, ok := r.subs[sub.Key]; ok {
			return nil, fmt.Errorf("mcpeventsreconciler: two subscriptions have the key %q", sub.Key)
		}
		d, err := digest(sub.Event, sub.Arguments)
		if err != nil {
			return nil, fmt.Errorf("mcpeventsreconciler: arguments of subscription %q: %w", sub.Key, err)
		}
		r.subs[sub.Key] = subscription{Subscription: sub, digest: d}
	}
	return r, nil
}

// Keys returns the keys of the subscriptions, sorted. Enqueue them to start the
// subscriptions.
func (r *Reconciler) Keys() []string {
	return slices.Sorted(maps.Keys(r.subs))
}

// Close closes the MCP session. Call it when no more reconciles will start.
func (r *Reconciler) Close() error {
	return r.sessions.close()
}

// Reconcile polls the subscription that key names. For a subscription it
// knows, it never returns nil: on success it returns a requeue error for the
// next poll. It returns nil for any other key, which completes it.
func (r *Reconciler) Reconcile(ctx context.Context, key string) error {
	sub, ok := r.subs[key]
	if !ok {
		clog.WarnContextf(ctx, "No subscription has the key %q, completing it", key)
		return nil
	}
	ctx, span := startSpan(ctx, sub.Event)
	defer span.End()
	wait, err := r.follow(ctx, sub, span)
	if err != nil {
		if _, _, ok := workqueue.GetRequeueOptions(err); !ok {
			span.fail(err)
		}
		if e, ok := errors.AsType[*endedError](err); ok {
			return workqueue.DeadLetterError(err, e.reason)
		}
		return err
	}
	return workqueue.RequeueNotBefore(wait)
}

// follow polls sub until the server has no more events, and returns the wait
// before the next poll.
func (r *Reconciler) follow(ctx context.Context, sub subscription, span *span) (time.Duration, error) {
	st, fresh, err := r.load(ctx, sub.Key, sub.digest)
	if err != nil {
		return 0, err
	}
	start := r.now()
	for page := 1; ; page++ {
		res, restarted, err := r.poll(ctx, sub, st.Cursor)
		if err != nil {
			return 0, err
		}
		if res.Cursor != nil && len(*res.Cursor) > maxCursorBytes {
			return 0, fmt.Errorf("the server sent a cursor of %d bytes, more than %d", len(*res.Cursor), maxCursorBytes)
		}
		if res.Cursor == nil && (fresh || st.Cursor != nil) {
			clog.WarnContextf(ctx, "Event type %q has no replay: subscription %q loses the events between two polls", sub.Event, sub.Key)
		}

		next := state{Subscription: sub.digest, Cursor: res.Cursor}
		batch := Batch{Resync: fresh || restarted || (res.Truncated && res.Cursor != nil)}
		batch.Events, next.Seen = unseen(res.Events, st.Seen)
		span.add(res, batch)
		if len(batch.Events) > 0 || batch.Resync {
			if err := handlerError(r.handle(ctx, sub.Subscription, batch)); err != nil {
				return 0, err
			}
		}
		// A quiet subscription costs no write.
		if fresh || !equal(st.state, next) {
			if st, err = r.save(ctx, sub.Key, st.gen, next); err != nil {
				return 0, err
			}
		}
		fresh = false

		if !res.HasMore {
			return r.wait(res), nil
		}
		if page == maxPages || r.now().Sub(start) >= maxDrain {
			clog.InfoContextf(ctx, "Subscription %q has more events after %d pages, reading them at the next poll", sub.Key, page)
			return r.wait(res), nil
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
}

// equal reports whether a and b, two states of one subscription, are the same.
func equal(a, b state) bool {
	if (a.Cursor == nil) != (b.Cursor == nil) || (a.Cursor != nil && *a.Cursor != *b.Cursor) {
		return false
	}
	return slices.Equal(a.Seen, b.Seen)
}

// wait returns the time until the next reconcile after res, with up to 10% of
// jitter so that subscriptions started together spread out.
func (r *Reconciler) wait(res *mcpevents.PollEventsResult) time.Duration {
	// Wait returns zero, without the floor, when HasMore is set.
	d := min(max(res.Wait(r.pollFloor), r.pollFloor), workqueue.MaximumRequeueFloor)
	return min(d+rand.N(d/10), workqueue.MaximumRequeueFloor) //nolint:gosec // G404: jitter, not security-sensitive
}

// handlerError maps an error from a Handler to one that does not complete the
// key.
func handlerError(err error) error {
	if err == nil {
		return nil
	}
	if len(workqueue.GetQueueKeys(err)) > 0 {
		return workqueue.DeadLetterError(errors.New("the handler returned workqueue.QueueKeys, which would end the subscription"), "handler returned QueueKeys")
	}
	if delay, floor, ok := workqueue.GetRequeueOptions(err); ok {
		// A delay of zero completes the key.
		if delay = max(delay, time.Second); floor {
			return workqueue.RequeueNotBefore(delay)
		}
		return workqueue.RequeueAfter(delay)
	}
	if workqueue.GetDeadLetterDetails(err) != nil {
		return err
	}
	if d := workqueue.GetNonRetriableDetails(err); d != nil {
		return workqueue.DeadLetterError(err, d.GetMessage())
	}
	return fmt.Errorf("handle events: %w", err)
}

// Process implements the WorkqueueService.Process RPC.
func (r *Reconciler) Process(ctx context.Context, req *workqueue.ProcessRequest) (*workqueue.ProcessResponse, error) {
	err := r.Reconcile(ctx, req.GetKey())
	if delay, floor, ok := workqueue.GetRequeueOptions(err); ok {
		return &workqueue.ProcessResponse{
			RequeueAfterSeconds: workqueue.RequeueSeconds(delay),
			RequeueFloor:        floor,
		}, nil
	}
	if err != nil {
		clog.ErrorContextf(ctx, "Following subscription %q failed: %v", req.GetKey(), err)
		return nil, err
	}
	return &workqueue.ProcessResponse{}, nil
}
