/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package githubreconciler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"chainguard.dev/driftlessaf/breaker"
	"chainguard.dev/driftlessaf/internal/jitter"
	"chainguard.dev/driftlessaf/reconcilers/transient"
	"chainguard.dev/driftlessaf/workqueue"
	"github.com/chainguard-dev/clog"
)

// ReconcilerFunc is the function signature for GitHub resource reconcilers.
// It receives the parsed resource information and appropriate GitHub client,
// and returns an error if reconciliation fails.
type ReconcilerFunc func(ctx context.Context, res *Resource, gh *github.Client) error

// Resource represents a parsed GitHub resource (issue, pull request, commit, or path).
type Resource struct {
	// Owner is the GitHub organization or user.
	Owner string

	// Repo is the repository name.
	Repo string

	// Number is the issue or pull request number.
	// Only set for ResourceTypeIssue and ResourceTypePullRequest.
	Number int

	// Type indicates the resource type.
	Type ResourceType

	// URL is the original URL that was parsed.
	URL string

	// Ref is the branch, tag, or commit SHA.
	// Only set for ResourceTypePath and ResourceTypeCommit.
	Ref string

	// Path is the file or directory path.
	// Only set for ResourceTypePath.
	Path string

	// Installation is the App installation the key's events were delivered
	// to, as an InstallationKey names it, when the reconciler is built
	// WithReconcilerInstallationKeys; URL is then the key without it. It is
	// zero when the key names none, as one from a resync does. It is a hint:
	// an owner that reinstalled the App since has a new installation, so
	// never mint a token from it.
	Installation Installation
}

// ResourceType represents the type of GitHub resource.
type ResourceType string

const (
	// ResourceTypeIssue represents a GitHub issue.
	ResourceTypeIssue ResourceType = "issue"

	// ResourceTypePullRequest represents a GitHub pull request.
	ResourceTypePullRequest ResourceType = "pull_request"

	// ResourceTypeCommit represents a commit in a repository.
	ResourceTypeCommit ResourceType = "commit"

	// ResourceTypePath represents a file or directory path in a repository.
	ResourceTypePath ResourceType = "path"

	// abuseRetryAfter is how long to wait on a GitHub secondary rate limit
	// that names no Retry-After.
	abuseRetryAfter = time.Minute

	// minRateLimitRequeue is the shortest rate-limit requeue. A reset that
	// has passed, or a Retry-After of 0, gives a delay of zero or less, which
	// workqueue.RequeueSeconds sends as 0, and the dispatcher completes a key
	// whose delay is 0 rather than requeueing it.
	minRateLimitRequeue = time.Second

	// grpcRateLimitRetryDuration is the base duration to wait before retrying
	// when a gRPC ResourceExhausted error is encountered.
	grpcRateLimitRetryDuration = 2 * time.Minute

	// Transient failures are requeued with jitter so keys that failed
	// together don't come back in lockstep.
	transientRequeueDelay  = 10 * time.Second
	transientRequeueJitter = 50 * time.Second
)

// String returns the string representation of the resource.
func (r *Resource) String() string {
	switch r.Type {
	case ResourceTypeIssue, ResourceTypePullRequest:
		return fmt.Sprintf("%s/%s#%d", r.Owner, r.Repo, r.Number)
	case ResourceTypeCommit:
		return fmt.Sprintf("%s/%s@%s", r.Owner, r.Repo, r.Ref)
	case ResourceTypePath:
		return fmt.Sprintf("%s/%s@%s:%s", r.Owner, r.Repo, r.Ref, r.Path)
	default:
		return fmt.Sprintf("%s/%s", r.Owner, r.Repo)
	}
}

// Reconciler manages the reconciliation of GitHub resources.
type Reconciler struct {
	workqueue.UnimplementedWorkqueueServiceServer

	// reconcileFunc is the reconciler for all resource types.
	reconcileFunc ReconcilerFunc

	// clientCache manages GitHub API clients per repository.
	clientCache *ClientCache

	// useOrgScopedCredentials indicates whether to use org-scoped instead of repo-scoped credentials.
	useOrgScopedCredentials bool

	// ownerFilter, when set, decides before any GitHub call whether a
	// resource's owner is handled at all.
	ownerFilter OwnerFilter

	// resourceFilter, when set, decides after ownerFilter and before any
	// GitHub call whether a resource is handled at all.
	resourceFilter ResourceFilter

	// installationKeys is WithReconcilerInstallationKeys.
	installationKeys bool
}

// ResourceFilter reports whether the reconciler handles res. It runs after
// any OwnerFilter, with the same contract: before a GitHub client is
// fetched, false drops the key as successfully processed, and an error
// fails the attempt so the key is retried. Unlike an OwnerFilter it sees the
// whole resource, including the Installation the key was queued with, so a
// filter can decide an owner from it without an installation lookup.
// res.Owner is as the key spells it; GitHub logins are case-insensitive.
type ResourceFilter func(ctx context.Context, res *Resource) (bool, error)

// OwnerFilter reports whether the reconciler handles resources owned by
// owner. It runs after the key is parsed and before a GitHub client is
// fetched, so an owner it rejects costs no installation lookup, token mint,
// or API call. Returning false drops the key as successfully processed;
// returning an error fails the attempt so the key is retried, which is how
// a filter that cannot decide fails closed.
//
// owner is the login lowercased. GitHub logins are case-insensitive and the
// client cache and installation lookup fold them, so every spelling of an
// owner reaches the same installation; the filter sees one spelling too, and
// should compare against lowercased logins.
type OwnerFilter func(ctx context.Context, owner string) (bool, error)

// Option configures a Reconciler.
type Option func(*Reconciler)

// WithReconciler sets the reconciler function for all resource types.
func WithReconciler(f ReconcilerFunc) Option {
	return func(r *Reconciler) {
		r.reconcileFunc = f
	}
}

// WithOrgScopedCredentials configures the reconciler to use org-scoped credentials
// instead of repo-scoped credentials. When enabled, the same GitHub client will be
// used for all repositories within an organization.
func WithOrgScopedCredentials() Option {
	return func(r *Reconciler) {
		r.useOrgScopedCredentials = true
	}
}

// WithReconcilerOwnerFilter sets a filter that runs before any GitHub call;
// see OwnerFilter. Main-based reconcilers use WithOwnerFilter.
func WithReconcilerOwnerFilter(f OwnerFilter) Option {
	return func(r *Reconciler) {
		r.ownerFilter = f
	}
}

// WithReconcilerResourceFilter sets a filter that runs before any GitHub
// call; see ResourceFilter. Main-based reconcilers use WithResourceFilter.
func WithReconcilerResourceFilter(f ResourceFilter) Option {
	return func(r *Reconciler) {
		r.resourceFilter = f
	}
}

// WithReconcilerInstallationKeys reads the installation an InstallationKey
// names into Resource.Installation, leaving Resource.URL the key without it,
// and names the same installation in each key a reconcile asks to queue
// (workqueue.QueueKeys) that names none and has the same owner, so a
// reconcile requeueing its own resource keeps the key it was queued under.
// Main-based reconcilers use WithInstallationKeys.
//
// Without it a key's fragment is left in Resource.URL, and the queued keys
// are passed on as they are.
func WithReconcilerInstallationKeys() Option {
	return func(r *Reconciler) {
		r.installationKeys = true
	}
}

// NewReconciler creates a new Reconciler with the given options.
func NewReconciler(cc *ClientCache, opts ...Option) *Reconciler {
	r := &Reconciler{
		clientCache: cc,
	}

	for _, opt := range opts {
		opt(r)
	}

	return r
}

// Reconcile processes the given resource URL.
func (r *Reconciler) Reconcile(ctx context.Context, url string) error {
	// Parse the URL to extract resource information
	key, inst := url, Installation{}
	if r.installationKeys {
		key, inst, _ = SplitInstallationKey(url)
	}
	resource, err := ParseURL(key)
	if err != nil {
		// Parsing is deterministic, so a retry fails the same way and only
		// ends in the dead-letter queue. A bot rolled back from another
		// reconciler finds that reconciler's keys in its queue; each is
		// dropped, and a resync enqueues its resource again.
		mUnparseableKeys.Inc()
		return workqueue.NonRetriableError(fmt.Errorf("parsing URL: %w", err), "not a GitHub resource URL")
	}
	resource.Installation = inst
	return r.reconcile(ctx, resource)
}

// reconcile processes resource, a parsed key.
func (r *Reconciler) reconcile(ctx context.Context, resource *Resource) error {
	if r.ownerFilter != nil {
		ok, err := r.ownerFilter(ctx, strings.ToLower(resource.Owner))
		if err != nil {
			return fmt.Errorf("filtering owner %q: %w", resource.Owner, err)
		}
		if !ok {
			clog.DebugContext(ctx, "Owner filtered out; dropping", "owner", resource.Owner)
			return nil
		}
	}
	if r.resourceFilter != nil {
		ok, err := r.resourceFilter(ctx, resource)
		if err != nil {
			return fmt.Errorf("filtering %s: %w", resource.URL, err)
		}
		if !ok {
			clog.DebugContext(ctx, "Resource filtered out; dropping", "owner", resource.Owner)
			return nil
		}
	}

	// Get the appropriate GitHub client
	// When using org-scoped credentials, pass .github as repo for Octo STS
	repo := resource.Repo
	if r.useOrgScopedCredentials {
		// Drop the repo component to make it org-scoped.
		repo = ""
	}
	client, err := r.clientCache.Get(ctx, resource.Owner, repo)
	if err != nil {
		return fmt.Errorf("getting GitHub client: %w", err)
	}

	if r.reconcileFunc == nil {
		return fmt.Errorf("no reconciler configured")
	}

	// Execute the reconciliation
	err = r.reconcileFunc(ctx, resource, client)
	if rq := requeueFor(err); rq != nil {
		clog.WarnContext(ctx, rq.msg, rq.attrs...)
		return rq.err
	}
	return err
}

// requeue is the requeue Reconcile answers an error with, and the message and
// attributes it logs that under.
type requeue struct {
	err   error
	msg   string
	attrs []any
}

// requeueFor returns how Reconcile requeues a reconcile function's err when
// err says to try again later, and nil when it does not.
func requeueFor(err error) *requeue {
	if err == nil {
		return nil
	}

	if rq := rateLimitRequeue(err); rq != nil {
		return rq
	}

	// Check if it's a gRPC ResourceExhausted error
	if status.Code(err) == codes.ResourceExhausted {
		// Resource exhausted - use a conservative retry delay
		delay := jitter.Add(grpcRateLimitRetryDuration)
		return &requeue{err: workqueue.RequeueAfter(delay), msg: "gRPC ResourceExhausted detected, requeueing after retry period", attrs: []any{"retry_after", delay, "error", err}}
	}

	// Check if it's a transient host failure from breaker.Transport; its
	// delay is already jittered, and the floor keeps re-enqueues from
	// undercutting it.
	if breakerErr, ok := errors.AsType[*breaker.Error](err); ok {
		return &requeue{err: workqueue.RequeueNotBefore(breakerErr.RetryAfter), msg: "Transient host failure, requeueing", attrs: []any{"retry_after", breakerErr.RetryAfter}}
	}

	// Check if it's a transient failure (e.g. a temporary registry error
	// or one marked by transient.Retry)
	if transient.Is(err) {
		return &requeue{err: workqueue.RequeueAfterWithJitter(transientRequeueDelay, transientRequeueJitter), msg: "Transient failure, requeueing with jitter", attrs: []any{"error", err}}
	}
	return nil
}

// RequeueRateLimit answers a GitHub rate limit in err with a workqueue
// requeue for when the limit lifts, and returns any other err, nil included,
// unchanged. It logs a warning when it requeues.
//
// A primary rate limit ([github.RateLimitError]) requeues at its reset time.
// A secondary rate limit ([github.AbuseRateLimitError]) requeues after its
// Retry-After, or after a minute when GitHub names none. Either delay gains
// up to as long again in jitter, so keys limited together do not all return
// at once, and is at least a second, so a reset that has passed still
// requeues.
//
// [Reconciler] already does this for the errors its reconcile function
// returns. RequeueRateLimit is for a reconciler served some other way that
// still calls GitHub, which would otherwise retry a rate-limited key with
// backoff and spend its attempts against a limit that has not lifted.
func RequeueRateLimit(ctx context.Context, err error) error {
	if rq := rateLimitRequeue(err); rq != nil {
		clog.WarnContext(ctx, rq.msg, rq.attrs...)
		return rq.err
	}
	return err
}

// rateLimitRequeue returns how to requeue a GitHub rate limit in err, and nil
// when err holds none.
func rateLimitRequeue(err error) *requeue {
	if rateLimitErr, ok := errors.AsType[*github.RateLimitError](err); ok {
		resetTime := rateLimitErr.Rate.Reset.Time
		delay := max(jitter.Add(time.Until(resetTime)), minRateLimitRequeue)
		return &requeue{err: workqueue.RequeueAfter(delay), msg: "Rate limited, requeueing after rate limit reset", attrs: []any{"reset_at", resetTime}}
	}

	if abuseRateLimitErr, ok := errors.AsType[*github.AbuseRateLimitError](err); ok {
		retryAfter := abuseRetryAfter
		if abuseRateLimitErr.RetryAfter != nil {
			retryAfter = *abuseRateLimitErr.RetryAfter
		}
		delay := max(jitter.Add(retryAfter), minRateLimitRequeue)
		return &requeue{err: workqueue.RequeueAfter(delay), msg: "Abuse rate limit detected, requeueing after retry period", attrs: []any{"retry_after", delay}}
	}
	return nil
}

// Reschedules reports whether Process answers err, returned by a reconcile
// function, by scheduling the key again (a requeue, or keys to queue) rather
// than by failing the attempt. A rescheduled key is not dead-lettered, even
// when the attempt is its last.
func Reschedules(err error) bool {
	if requeueFor(err) != nil {
		return true
	}
	if _, _, ok := workqueue.GetRequeueOptions(err); ok {
		return true
	}
	return len(workqueue.GetQueueKeys(err)) > 0
}

// queuedKey is the key to queue for queued, a key the reconcile of key asked
// to queue: with WithReconcilerInstallationKeys, queued naming the
// installation key names when it names none and has key's owner, and
// queued unchanged otherwise.
func (r *Reconciler) queuedKey(key, queued string) string {
	if !r.installationKeys {
		return queued
	}
	_, inst, ok := SplitInstallationKey(key)
	if !ok {
		return queued
	}
	from, err := ParseURL(key)
	if err != nil {
		return queued
	}
	to, err := ParseURL(queued)
	if err != nil || !strings.EqualFold(from.Owner, to.Owner) {
		return queued
	}
	return InstallationKey(queued, inst)
}

// Process implements the WorkqueueService.Process RPC.
func (r *Reconciler) Process(ctx context.Context, req *workqueue.ProcessRequest) (*workqueue.ProcessResponse, error) {
	clog.InfoContextf(ctx, "Processing GitHub resource: %s (priority: %d)", req.Key, req.Priority)

	// Carry the dispatch attempt to the reconciler (see workqueue.AttemptFromContext),
	// so it can tell when a failure is the key's last.
	if req.GetAttempts() > 0 {
		ctx = workqueue.WithAttempt(ctx, workqueue.Attempt{Number: int(req.GetAttempts()), Max: int(req.GetMaxAttempts())})
	}
	// Call the reconciler
	err := r.Reconcile(ctx, req.Key)
	if err != nil {
		// Check if we can extract a requeue delay from the error
		if delay, floor, ok := workqueue.GetRequeueOptions(err); ok {
			clog.InfoContextf(ctx, "Reconciliation requested requeue after %v (floor=%t) for key: %s", delay, floor, req.Key)
			return &workqueue.ProcessResponse{
				RequeueAfterSeconds: workqueue.RequeueSeconds(delay),
				RequeueFloor:        floor,
			}, nil
		}

		// Check if we have queue keys to enqueue
		if queueKeys := workqueue.GetQueueKeys(err); len(queueKeys) > 0 {
			clog.InfoContextf(ctx, "Reconciliation requested queuing %d keys for key: %s", len(queueKeys), req.Key)
			resp := &workqueue.ProcessResponse{
				QueueKeys: make([]*workqueue.QueueKeyRequest, 0, len(queueKeys)),
			}
			for _, qk := range queueKeys {
				resp.QueueKeys = append(resp.QueueKeys, &workqueue.QueueKeyRequest{
					Key:          r.queuedKey(req.Key, qk.Key),
					Priority:     qk.Priority,
					DelaySeconds: qk.DelaySeconds,
				})
			}
			return resp, nil
		}

		// Check if this is a non-retriable error
		if details := workqueue.GetNonRetriableDetails(err); details != nil {
			clog.WarnContextf(ctx, "Reconciliation failed with non-retriable error for key %s: %v (reason: %s)", req.Key, err, details.Message)
			// Return nil error to indicate successful processing (but don't retry)
			return &workqueue.ProcessResponse{}, nil
		}

		// Regular error - will be retried with exponential backoff
		clog.ErrorContextf(ctx, "Reconciliation failed for key %s: %v", req.Key, err)
		return nil, err
	}

	clog.InfoContextf(ctx, "Successfully reconciled GitHub resource: %s", req.Key)
	return &workqueue.ProcessResponse{}, nil
}
