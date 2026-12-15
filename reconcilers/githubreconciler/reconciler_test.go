/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package githubreconciler

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-github/v88/github"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"golang.org/x/oauth2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/testing/protocmp"

	"chainguard.dev/driftlessaf/workqueue"
)

// mockTokenSourceFunc returns a mock token source
func mockTokenSourceFunc(_ context.Context, org, repo string) (oauth2.TokenSource, error) {
	return &mockTokenSource{token: fmt.Sprintf("token-%s-%s", org, repo)}, nil
}

// errorTokenSourceFunc returns an error
func errorTokenSourceFunc(_ context.Context, org, repo string) (oauth2.TokenSource, error) {
	return nil, fmt.Errorf("mock token source error for %s/%s", org, repo)
}

func TestNewReconciler(t *testing.T) {
	cc := NewClientCache(mockTokenSourceFunc)

	// Test with default options
	r := NewReconciler(cc)
	if r.clientCache != cc {
		t.Error("Expected client cache to be set")
	}

	// Test with reconciler function
	var reconcileCalled bool
	var calledResourceType ResourceType
	reconcileFunc := func(_ context.Context, res *Resource, _ *github.Client) error {
		reconcileCalled = true
		calledResourceType = res.Type
		return nil
	}

	r3 := NewReconciler(cc, WithReconciler(reconcileFunc))
	if r3.reconcileFunc == nil {
		t.Error("Expected reconciler to be set")
	}

	// Test that the function is actually the one we provided
	ctx := t.Context()
	testIssueResource := &Resource{Owner: "test", Repo: "test", Number: 1, Type: ResourceTypeIssue}
	testPRResource := &Resource{Owner: "test", Repo: "test", Number: 2, Type: ResourceTypePullRequest}

	r3.reconcileFunc(ctx, testIssueResource, nil)
	if !reconcileCalled {
		t.Error("Expected reconcile function to be called")
	}
	if calledResourceType != ResourceTypeIssue {
		t.Errorf("Expected resource type to be issue, got %s", calledResourceType)
	}

	reconcileCalled = false
	r3.reconcileFunc(ctx, testPRResource, nil)
	if !reconcileCalled {
		t.Error("Expected reconcile function to be called")
	}
	if calledResourceType != ResourceTypePullRequest {
		t.Errorf("Expected resource type to be pull_request, got %s", calledResourceType)
	}
}

func TestReconciler_Reconcile(t *testing.T) {
	tests := []struct {
		name            string
		url             string
		setupReconciler func(*Reconciler)
		tokenError      bool
		wantErr         bool
		wantErrContains string
		wantIssueCalled bool
		wantPRCalled    bool
	}{
		{
			name: "reconcile issue successfully",
			url:  "https://github.com/owner/repo/issues/123",
			setupReconciler: func(r *Reconciler) {
				r.reconcileFunc = func(_ context.Context, res *Resource, _ *github.Client) error {
					if res.Owner != "owner" || res.Repo != "repo" || res.Number != 123 || res.Type != ResourceTypeIssue {
						return fmt.Errorf("unexpected resource: %+v", res)
					}
					return nil
				}
			},
			wantIssueCalled: true,
		},
		{
			name: "reconcile PR successfully",
			url:  "https://github.com/owner/repo/pull/456",
			setupReconciler: func(r *Reconciler) {
				r.reconcileFunc = func(_ context.Context, res *Resource, _ *github.Client) error {
					if res.Owner != "owner" || res.Repo != "repo" || res.Number != 456 || res.Type != ResourceTypePullRequest {
						return fmt.Errorf("unexpected resource: %+v", res)
					}
					return nil
				}
			},
			wantPRCalled: true,
		},
		{
			name:            "invalid URL",
			url:             "not-a-url",
			setupReconciler: func(_ *Reconciler) {},
			wantErr:         true,
			wantErrContains: "parsing URL",
		},
		{
			name:            "no reconciler configured",
			url:             "https://github.com/owner/repo/issues/123",
			setupReconciler: func(_ *Reconciler) {},
			wantErr:         true,
			wantErrContains: "no reconciler configured",
		},
		{
			name: "reconciler returns error",
			url:  "https://github.com/owner/repo/issues/123",
			setupReconciler: func(r *Reconciler) {
				r.reconcileFunc = func(_ context.Context, _ *Resource, _ *github.Client) error {
					return errors.New("reconciler error")
				}
			},
			wantErr:         true,
			wantErrContains: "reconciler error",
			wantIssueCalled: true,
		},
		{
			name:            "client cache error",
			url:             "https://github.com/owner/repo/issues/123",
			tokenError:      true,
			setupReconciler: func(_ *Reconciler) {},
			wantErr:         true,
			wantErrContains: "getting GitHub client",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			// Setup client cache
			var cc *ClientCache
			if tt.tokenError {
				cc = NewClientCache(errorTokenSourceFunc)
			} else {
				cc = NewClientCache(mockTokenSourceFunc)
			}

			// Track calls
			issueCalled := false
			prCalled := false

			r := NewReconciler(cc)

			// Apply test-specific setup
			tt.setupReconciler(r)

			// Wrap function to track calls
			if r.reconcileFunc != nil {
				origFunc := r.reconcileFunc
				r.reconcileFunc = func(_ context.Context, res *Resource, gh *github.Client) error {
					switch res.Type {
					case ResourceTypeIssue:
						issueCalled = true
					case ResourceTypePullRequest:
						prCalled = true
					}
					return origFunc(ctx, res, gh)
				}
			}

			err := r.Reconcile(ctx, tt.url)

			if (err != nil) != tt.wantErr {
				t.Errorf("Reconcile() error = %v, wantErr %v", err, tt.wantErr)
			}

			if err != nil && tt.wantErrContains != "" && !errors.Is(err, errors.New(tt.wantErrContains)) {
				if !contains(err.Error(), tt.wantErrContains) {
					t.Errorf("Reconcile() error = %v, want error containing %v", err, tt.wantErrContains)
				}
			}

			if issueCalled != tt.wantIssueCalled {
				t.Errorf("issue reconciler called = %v, want %v", issueCalled, tt.wantIssueCalled)
			}

			if prCalled != tt.wantPRCalled {
				t.Errorf("PR reconciler called = %v, want %v", prCalled, tt.wantPRCalled)
			}
		})
	}
}

// Helper function to check if string contains substring
func contains(s, substr string) bool {
	return strings.Contains(s, substr)
}

func TestReconciler_RateLimitHandling(t *testing.T) {
	tests := []struct {
		name             string
		reconcilerError  error
		wantRequeue      bool
		wantRequeueAfter time.Duration
		wantErrContains  string
	}{{
		name:             "gRPC ResourceExhausted error triggers requeue",
		reconcilerError:  status.Error(codes.ResourceExhausted, "resource exhausted"),
		wantRequeue:      true,
		wantRequeueAfter: 2 * time.Minute,
	}, {
		name:             "wrapped gRPC ResourceExhausted error triggers requeue",
		reconcilerError:  fmt.Errorf("failed to call API: %w", status.Error(codes.ResourceExhausted, "quota exceeded")),
		wantRequeue:      true,
		wantRequeueAfter: 2 * time.Minute,
	}, {
		name:             "GitHub RateLimitError triggers requeue",
		reconcilerError:  &github.RateLimitError{Rate: github.Rate{Reset: github.Timestamp{Time: time.Now().Add(5 * time.Minute)}}},
		wantRequeue:      true,
		wantRequeueAfter: 5 * time.Minute,
	}, {
		name:             "GitHub AbuseRateLimitError with RetryAfter triggers requeue",
		reconcilerError:  &github.AbuseRateLimitError{RetryAfter: new(2 * time.Minute)},
		wantRequeue:      true,
		wantRequeueAfter: 2 * time.Minute,
	}, {
		name:             "GitHub AbuseRateLimitError without RetryAfter uses default",
		reconcilerError:  &github.AbuseRateLimitError{},
		wantRequeue:      true,
		wantRequeueAfter: time.Minute,
	}, {
		name:            "non-rate-limit error does not trigger requeue",
		reconcilerError: errors.New("regular error"),
		wantRequeue:     false,
		wantErrContains: "regular error",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cc := NewClientCache(mockTokenSourceFunc)

			r := NewReconciler(cc, WithReconciler(func(_ context.Context, _ *Resource, _ *github.Client) error {
				return tt.reconcilerError
			}))

			err := r.Reconcile(ctx, "https://github.com/owner/repo/issues/123")

			if tt.wantRequeue {
				delay, ok := workqueue.GetRequeueDelay(err)
				if !ok {
					t.Errorf("Expected requeue error, got = %v", err)
				}
				// Jitter adds 0% to +100% to the base delay
				minDelay := tt.wantRequeueAfter
				maxDelay := tt.wantRequeueAfter + (tt.wantRequeueAfter)
				if delay < minDelay || delay > maxDelay {
					t.Errorf("Requeue delay = %v, want between %v and %v", delay, minDelay, maxDelay)
				}
			} else {
				if err == nil {
					t.Error("Expected error, got nil")
				}
				if _, ok := workqueue.GetRequeueDelay(err); ok {
					t.Errorf("Did not expect requeue error, got = %v", err)
				}
				if tt.wantErrContains != "" && !contains(err.Error(), tt.wantErrContains) {
					t.Errorf("Error = %v, want error containing %v", err, tt.wantErrContains)
				}
			}
		})
	}
}

func TestRequeueRateLimit(t *testing.T) {
	t.Parallel()
	errOther := errors.New(rand.Text())
	retryAfter := 7 * time.Minute

	for _, tc := range []struct {
		name string
		err  error
		// minDelay and maxDelay bound the requeue delay, which is jittered
		// by up to its base again. passthrough means RequeueRateLimit
		// returns err itself rather than a requeue.
		minDelay, maxDelay time.Duration
		passthrough        bool
	}{{
		name:        "nil",
		passthrough: true,
	}, {
		name:        "other error",
		err:         fmt.Errorf("creating PR: %w", errOther),
		passthrough: true,
	}, {
		name:        "gRPC ResourceExhausted",
		err:         status.Error(codes.ResourceExhausted, "quota exceeded"),
		passthrough: true,
	}, {
		name: "primary rate limit",
		err: fmt.Errorf("creating PR: %w", &github.RateLimitError{
			Rate: github.Rate{Reset: github.Timestamp{Time: time.Now().Add(time.Hour)}},
		}),
		// time.Until runs after the reset is set, so the base is a little
		// under an hour.
		minDelay: 59 * time.Minute,
		maxDelay: 2 * time.Hour,
	}, {
		name: "primary rate limit already reset",
		err: &github.RateLimitError{
			Rate: github.Rate{Reset: github.Timestamp{Time: time.Now().Add(-time.Hour)}},
		},
		minDelay: minRateLimitRequeue,
		maxDelay: minRateLimitRequeue,
	}, {
		name:     "secondary rate limit with zero retry-after",
		err:      &github.AbuseRateLimitError{RetryAfter: new(time.Duration(0))},
		minDelay: minRateLimitRequeue,
		maxDelay: minRateLimitRequeue,
	}, {
		name:     "secondary rate limit with retry-after",
		err:      fmt.Errorf("adding labels: %w", &github.AbuseRateLimitError{RetryAfter: &retryAfter}),
		minDelay: retryAfter,
		maxDelay: 2 * retryAfter,
	}, {
		name:     "secondary rate limit without retry-after",
		err:      &github.AbuseRateLimitError{},
		minDelay: abuseRetryAfter,
		maxDelay: 2 * abuseRetryAfter,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := RequeueRateLimit(t.Context(), tc.err)
			if tc.passthrough {
				if got != tc.err { //nolint:errorlint // the same error, unwrapped
					t.Errorf("RequeueRateLimit: got = %v, want = %v", got, tc.err)
				}
				return
			}
			delay, ok := workqueue.GetRequeueDelay(got)
			if !ok {
				t.Fatalf("RequeueRateLimit: got = %v, want a requeue", got)
			}
			if delay < tc.minDelay || delay > tc.maxDelay {
				t.Errorf("requeue delay: got = %v, want in [%v, %v]", delay, tc.minDelay, tc.maxDelay)
			}
		})
	}
}

// A rate limit that has already lifted still reaches the dispatcher as a
// requeue. ProcessResponse carries whole seconds, and the dispatcher completes
// a key whose RequeueAfterSeconds is 0, so a sub-second delay would drop it.
func TestReconciler_Process_RateLimitAlreadyReset(t *testing.T) {
	t.Parallel()
	r := NewReconciler(NewClientCache(mockTokenSourceFunc), WithReconciler(func(context.Context, *Resource, *github.Client) error {
		return &github.RateLimitError{Rate: github.Rate{Reset: github.Timestamp{Time: time.Now().Add(-time.Minute)}}}
	}))

	resp, err := r.Process(t.Context(), &workqueue.ProcessRequest{Key: "https://github.com/owner/repo/issues/123"})
	if err != nil {
		t.Fatalf("Process: got error %v", err)
	}
	if got := resp.GetRequeueAfterSeconds(); got <= 0 {
		t.Errorf("RequeueAfterSeconds: got = %d, want > 0", got)
	}
}

func TestReconciler_Process_RequeueFloor(t *testing.T) {
	ctx := context.Background()
	cc := NewClientCache(mockTokenSourceFunc)

	// A reconciler that asks for a floored requeue should produce a ProcessResponse
	// carrying both the delay and RequeueFloor, so the dispatcher requeues with a
	// floor (RequeueNotBefore) rather than an undercuttable delay.
	r := NewReconciler(cc, WithReconciler(func(_ context.Context, _ *Resource, _ *github.Client) error {
		return workqueue.RequeueNotBefore(90 * time.Second)
	}))

	resp, err := r.Process(ctx, &workqueue.ProcessRequest{Key: "https://github.com/owner/repo/issues/123"})
	if err != nil {
		t.Fatalf("Process returned error: %v", err)
	}
	if resp.GetRequeueAfterSeconds() != 90 {
		t.Errorf("RequeueAfterSeconds = %d, want 90", resp.GetRequeueAfterSeconds())
	}
	if !resp.GetRequeueFloor() {
		t.Error("RequeueFloor = false, want true for RequeueNotBefore")
	}
}

// TestReconciler_Process_SubSecondRequeue checks that a requeue under a
// second reaches the wire as one second. Zero RequeueAfterSeconds tells the
// dispatcher the key is done, so truncating would drop the key until its
// next resync.
func TestReconciler_Process_SubSecondRequeue(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want *workqueue.ProcessResponse
	}{{
		name: "requeue after",
		err:  workqueue.RequeueAfter(500 * time.Millisecond),
		want: &workqueue.ProcessResponse{RequeueAfterSeconds: 1},
	}, {
		name: "requeue not before",
		err:  workqueue.RequeueNotBefore(500 * time.Millisecond),
		want: &workqueue.ProcessResponse{RequeueAfterSeconds: 1, RequeueFloor: true},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewReconciler(NewClientCache(mockTokenSourceFunc), WithReconciler(func(context.Context, *Resource, *github.Client) error {
				return tt.err
			}))

			resp, err := r.Process(t.Context(), &workqueue.ProcessRequest{Key: "https://github.com/owner/repo/issues/123"})
			if err != nil {
				t.Fatalf("Process: %v", err)
			}
			if diff := cmp.Diff(tt.want, resp, protocmp.Transform()); diff != "" {
				t.Errorf("response (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestReconciler_Process_Attempt proves Process hands the reconcile function
// the dispatch attempt from the ProcessRequest. Over gRPC that is the only way
// the attempt reaches it, and without it a reconciler never sees its last
// attempt.
func TestReconciler_Process_Attempt(t *testing.T) {
	tests := []struct {
		name   string
		req    *workqueue.ProcessRequest
		want   workqueue.Attempt
		wantOK bool
	}{{
		name:   "the last of a bounded run",
		req:    &workqueue.ProcessRequest{Attempts: 5, MaxAttempts: 5},
		want:   workqueue.Attempt{Number: 5, Max: 5},
		wantOK: true,
	}, {
		name:   "unbounded retries",
		req:    &workqueue.ProcessRequest{Attempts: 3},
		want:   workqueue.Attempt{Number: 3},
		wantOK: true,
	}, {
		name: "the dispatcher reports no attempt",
		req:  &workqueue.ProcessRequest{},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				got   workqueue.Attempt
				gotOK bool
			)
			r := NewReconciler(NewClientCache(mockTokenSourceFunc), WithReconciler(func(ctx context.Context, _ *Resource, _ *github.Client) error {
				got, gotOK = workqueue.AttemptFromContext(ctx)
				return nil
			}))
			tt.req.Key = "https://github.com/owner/repo/issues/123"
			if _, err := r.Process(t.Context(), tt.req); err != nil {
				t.Fatalf("Process: got err = %v, want nil", err)
			}
			if gotOK != tt.wantOK || got != tt.want {
				t.Errorf("AttemptFromContext: got = %+v, %t, want = %+v, %t", got, gotOK, tt.want, tt.wantOK)
			}
		})
	}
}

// TestReconciler_Process_Installation proves a reconciler built
// WithReconcilerInstallationKeys hands the installation a key names to the
// resource filter, which runs before any GitHub call, and to the reconcile
// function, with the URL the key without it; and that one without the
// option leaves the key whole and names no installation.
func TestReconciler_Process_Installation(t *testing.T) {
	const plain = "https://github.com/owner/repo/issues/123"
	key := InstallationKey(plain, Installation{AppID: 12, ID: 34})
	for _, tc := range []struct {
		name     string
		opts     []Option
		wantURL  string
		wantInst Installation
	}{
		{name: "installation keys", opts: []Option{WithReconcilerInstallationKeys()}, wantURL: plain, wantInst: Installation{AppID: 12, ID: 34}},
		{name: "default", wantURL: key},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var filtered, reconciled Resource
			r := NewReconciler(NewClientCache(mockTokenSourceFunc), append(tc.opts,
				WithReconcilerResourceFilter(func(_ context.Context, res *Resource) (bool, error) {
					filtered = *res
					return true, nil
				}),
				WithReconciler(func(_ context.Context, res *Resource, _ *github.Client) error {
					reconciled = *res
					return nil
				}))...)
			if _, err := r.Process(t.Context(), &workqueue.ProcessRequest{Key: key}); err != nil {
				t.Fatalf("Process: got err = %v, want nil", err)
			}
			for _, got := range []Resource{filtered, reconciled} {
				if got.URL != tc.wantURL || got.Installation != tc.wantInst {
					t.Errorf("resource: got URL = %q, installation = %+v, want %q, %+v", got.URL, got.Installation, tc.wantURL, tc.wantInst)
				}
			}
		})
	}
}

// TestReconciler_Process_QueuedKeysKeepInstallation proves a reconciler
// built WithReconcilerInstallationKeys names its key's installation in the
// keys a reconcile queues for the same owner, and only those.
func TestReconciler_Process_QueuedKeysKeepInstallation(t *testing.T) {
	inst := Installation{AppID: 12, ID: 34}
	queued := []string{
		"https://github.com/owner/repo/issues/123",
		"https://github.com/OWNER/other/pull/9?rerun=abc",
		"https://github.com/someone-else/repo/issues/1",
		InstallationKey("https://github.com/owner/repo/pull/2", Installation{AppID: 12, ID: 99}),
		"not a url",
	}
	reconcile := WithReconciler(func(context.Context, *Resource, *github.Client) error {
		keys := make([]workqueue.QueueKey, 0, len(queued))
		for _, k := range queued {
			keys = append(keys, workqueue.QueueKey{Key: k})
		}
		return workqueue.QueueKeys(keys...)
	})
	for _, tc := range []struct {
		name string
		opts []Option
		key  string
		want []string
	}{{
		name: "installation keys",
		opts: []Option{WithReconcilerInstallationKeys(), reconcile},
		key:  InstallationKey("https://github.com/owner/repo/issues/123", inst),
		want: []string{
			InstallationKey("https://github.com/owner/repo/issues/123", inst),
			InstallationKey("https://github.com/OWNER/other/pull/9?rerun=abc", inst),
			"https://github.com/someone-else/repo/issues/1",
			InstallationKey("https://github.com/owner/repo/pull/2", Installation{AppID: 12, ID: 99}),
			"not a url",
		},
	}, {
		name: "plain key",
		opts: []Option{WithReconcilerInstallationKeys(), reconcile},
		key:  "https://github.com/owner/repo/issues/123",
		want: queued,
	}, {
		name: "default",
		opts: []Option{reconcile},
		key:  InstallationKey("https://github.com/owner/repo/issues/123", inst),
		want: queued,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewReconciler(NewClientCache(mockTokenSourceFunc), tc.opts...)
			resp, err := r.Process(t.Context(), &workqueue.ProcessRequest{Key: tc.key})
			if err != nil {
				t.Fatalf("Process: got err = %v, want nil", err)
			}
			got := make([]string, 0, len(resp.GetQueueKeys()))
			for _, qk := range resp.GetQueueKeys() {
				got = append(got, qk.GetKey())
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("queued keys (-want +got):\n%s", diff)
			}
		})
	}
}

// TestReconciler_ResourceFilterDrops proves a resource the filter rejects is
// dropped before a GitHub client is fetched.
func TestReconciler_ResourceFilterDrops(t *testing.T) {
	called := false
	r := NewReconciler(NewClientCache(func(context.Context, string, string) (oauth2.TokenSource, error) {
		t.Fatal("token source requested for a filtered resource")
		return nil, nil
	}),
		WithReconcilerResourceFilter(func(context.Context, *Resource) (bool, error) { return false, nil }),
		WithReconciler(func(context.Context, *Resource, *github.Client) error {
			called = true
			return nil
		}))
	if err := r.Reconcile(t.Context(), "https://github.com/owner/repo/issues/123"); err != nil {
		t.Fatalf("Reconcile: got err = %v, want nil", err)
	}
	if called {
		t.Error("reconcile function called for a filtered resource")
	}
}

// TestReconciler_ResourceFilterAfterOwnerFilter: an owner the owner filter
// drops never reaches the resource filter.
func TestReconciler_ResourceFilterAfterOwnerFilter(t *testing.T) {
	r := NewReconciler(NewClientCache(func(context.Context, string, string) (oauth2.TokenSource, error) {
		t.Fatal("token source requested for a filtered owner")
		return nil, nil
	}),
		WithReconcilerOwnerFilter(func(context.Context, string) (bool, error) { return false, nil }),
		WithReconcilerResourceFilter(func(context.Context, *Resource) (bool, error) {
			t.Fatal("resource filter called for an owner the owner filter dropped")
			return false, nil
		}),
		WithReconciler(func(context.Context, *Resource, *github.Client) error {
			t.Fatal("reconcile function called for a filtered owner")
			return nil
		}))
	if err := r.Reconcile(t.Context(), "https://github.com/owner/repo/issues/123"); err != nil {
		t.Fatalf("Reconcile: got err = %v, want nil", err)
	}
}

// TestReconciler_ResourceFilterErrorRetries: a resource filter that cannot
// answer fails the attempt, so the key is retried rather than dropped, and
// the reconcile function does not run.
func TestReconciler_ResourceFilterErrorRetries(t *testing.T) {
	errFilter := errors.New("entitlement read failed")
	r := NewReconciler(NewClientCache(func(context.Context, string, string) (oauth2.TokenSource, error) {
		t.Fatal("token source requested when the filter failed")
		return nil, nil
	}),
		WithReconcilerResourceFilter(func(context.Context, *Resource) (bool, error) { return false, errFilter }),
		WithReconciler(func(context.Context, *Resource, *github.Client) error {
			t.Fatal("reconcile function called when the filter failed")
			return nil
		}))
	_, err := r.Process(t.Context(), &workqueue.ProcessRequest{Key: "https://github.com/owner/repo/issues/123"})
	if !errors.Is(err, errFilter) {
		t.Fatalf("Process: got err = %v, want one wrapping %v", err, errFilter)
	}
	if workqueue.GetNonRetriableDetails(err) != nil {
		t.Errorf("Process: got a non-retriable error %v, want a retried one", err)
	}
}

// TestReschedules proves Reschedules agrees with what Process answers: an
// error it reschedules comes back as a requeue or keys to queue, so the
// dispatcher does not count it as a failed attempt.
func TestReschedules(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{{
		name: "nil",
	}, {
		name: "a plain failure",
		err:  errors.New("push failed"),
	}, {
		name: "non-retriable",
		err:  workqueue.NonRetriableError(errors.New("bad request"), "bad request"),
	}, {
		name: "a requeue",
		err:  fmt.Errorf("upsert PR: %w", workqueue.RequeueAfter(time.Minute)),
		want: true,
	}, {
		name: "a requeue under an infrastructure marker",
		err:  workqueue.InfrastructureError(workqueue.RequeueAfter(time.Minute), errors.New("model overloaded")),
		want: true,
	}, {
		name: "keys to queue",
		err:  workqueue.QueueKeys(workqueue.QueueKey{Key: "https://github.com/owner/repo/issues/1"}),
		want: true,
	}, {
		name: "gRPC ResourceExhausted",
		err:  fmt.Errorf("calling model: %w", status.Error(codes.ResourceExhausted, "quota exceeded")),
		want: true,
	}, {
		name: "a GitHub abuse rate limit",
		err:  &github.AbuseRateLimitError{Response: &http.Response{Request: &http.Request{Method: http.MethodGet, URL: &url.URL{}}}, Message: "slow down"},
		want: true,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Reschedules(tt.err); got != tt.want {
				t.Errorf("Reschedules: got = %t, want = %t", got, tt.want)
			}
			r := NewReconciler(NewClientCache(mockTokenSourceFunc), WithReconciler(func(context.Context, *Resource, *github.Client) error {
				return tt.err
			}))
			resp, _ := r.Process(t.Context(), &workqueue.ProcessRequest{Key: "https://github.com/owner/repo/issues/123"})
			if rescheduled := resp.GetRequeueAfterSeconds() > 0 || len(resp.GetQueueKeys()) > 0; rescheduled != tt.want {
				t.Errorf("Process rescheduled: got = %t, want = %t (response %v)", rescheduled, tt.want, resp)
			}
		})
	}
}

func TestReconciler_Process_UnparseableKey(t *testing.T) {
	tests := []struct {
		name string
		key  string
	}{{
		name: "dataplane URI",
		key:  "dataplane://chainguard-dev/mono/main/bots/vpa-bot",
	}, {
		name: "not a URL",
		key:  "not-a-url",
	}, {
		name: "GitHub URL with an unknown resource type",
		key:  "https://github.com/owner/repo/wiki/Home",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			r := NewReconciler(NewClientCache(mockTokenSourceFunc), WithReconciler(func(_ context.Context, _ *Resource, _ *github.Client) error {
				called = true
				return nil
			}))

			before := testutil.ToFloat64(mUnparseableKeys)

			// A nil error with an empty response completes the key: the
			// dispatcher neither retries it nor dead-letters it.
			resp, err := r.Process(t.Context(), &workqueue.ProcessRequest{Key: tt.key})
			if err != nil {
				t.Fatalf("Process: got err = %v, want nil", err)
			}
			if diff := cmp.Diff(&workqueue.ProcessResponse{}, resp, protocmp.Transform()); diff != "" {
				t.Errorf("Process response (-want, +got):\n%s", diff)
			}
			if called {
				t.Error("reconciler func was called for a key that does not parse")
			}
			if got := testutil.ToFloat64(mUnparseableKeys) - before; got != 1 {
				t.Errorf("github_reconciler_unparseable_keys_total increase: got = %v, want = 1", got)
			}
		})
	}
}
