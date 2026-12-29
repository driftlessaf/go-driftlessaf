/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package changemanager

import (
	"context"
	"fmt"
	"strconv"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"github.com/google/go-github/v88/github"
)

// CheckProvider handles the CI check findings of one CI system: where their
// logs come from and how their checks are rerun. See WithCheckProviders.
type CheckProvider interface {
	// Match reports whether the provider owns the finding.
	Match(f callbacks.Finding) bool

	// Logs fetches the finding's log. gh, owner, and repo are the session's
	// client and repository.
	Logs(ctx context.Context, gh *github.Client, owner, repo string, f callbacks.Finding) (string, error)

	// Rerun reruns the finding's check.
	Rerun(ctx context.Context, gh *github.Client, owner, repo string, f callbacks.Finding) error
}

// CheckAppIdentityProvider opts a provider into a REST lookup of the owning
// App before matching candidate findings. Collection does not request App
// identity over GraphQL: an inaccessible App can fail the entire query.
type CheckAppIdentityProvider interface {
	CheckProvider
	NeedsCheckAppIdentity(f callbacks.Finding) bool
}

// WithCheckProviders adds providers for CI check findings. They are tried in
// order, before the built-in GitHub Actions provider, and the first match
// handles the finding. A finding no provider matches serves its Details as
// its log and is rerun by re-requesting its check run.
func WithCheckProviders[T any](providers ...CheckProvider) Option[T] {
	return func(cm *CM[T]) {
		cm.checkProviders = append(cm.checkProviders, providers...)
	}
}

// matchCheckProvider returns the first of providers that matches f, or
// checkRun when none does.
func matchCheckProvider(providers []CheckProvider, f callbacks.Finding) CheckProvider {
	for _, p := range providers {
		if p.Match(f) {
			return p
		}
	}
	return checkRun{}
}

func resolveCheckProvider(ctx context.Context, gh *github.Client, owner, repo string, providers []CheckProvider, f callbacks.Finding) (CheckProvider, callbacks.Finding, error) {
	lookedUp := f.CheckAppID != 0
	for _, p := range providers {
		if identity, ok := p.(CheckAppIdentityProvider); ok && !lookedUp && identity.NeedsCheckAppIdentity(f) {
			id, err := strconv.ParseInt(f.Identifier, 10, 64)
			if err != nil {
				return nil, f, fmt.Errorf("parse check run ID from identifier %q: %w", f.Identifier, err)
			}
			run, _, err := gh.Checks.GetCheckRun(ctx, owner, repo, id)
			if err != nil {
				return nil, f, fmt.Errorf("look up owning App of check run %d: %w", id, err)
			}
			f.CheckAppID = run.GetApp().GetID()
			lookedUp = true
		}
		if p.Match(f) {
			return p, f, nil
		}
	}
	return checkRun{}, f, nil
}

// checkRun handles a check run no provider matches, using only what GitHub
// holds for any check: its logs are the finding's Details, and a rerun
// re-requests the check run, as the GitHub UI "Re-run" button does for
// non-Actions checks.
type checkRun struct{}

var _ CheckProvider = (*checkRun)(nil)

// Match implements CheckProvider.
func (checkRun) Match(callbacks.Finding) bool { return true }

// Logs implements CheckProvider.
func (checkRun) Logs(_ context.Context, _ *github.Client, _, _ string, f callbacks.Finding) (string, error) {
	return f.Details, nil
}

// Rerun implements CheckProvider.
func (checkRun) Rerun(ctx context.Context, gh *github.Client, owner, repo string, f callbacks.Finding) error {
	return ReRequestCheckRun(ctx, gh, owner, repo, f)
}

// ReRequestCheckRun re-requests the check run named by a CI check finding's
// Identifier, which sends check_run.rerequested to the App that created it.
// It is how the change manager reruns a check no provider matches, for
// providers whose checks are rerun the same way.
func ReRequestCheckRun(ctx context.Context, gh *github.Client, owner, repo string, f callbacks.Finding) error {
	checkRunID, err := strconv.ParseInt(f.Identifier, 10, 64)
	if err != nil {
		return fmt.Errorf("parse check run ID from identifier %q: %w", f.Identifier, err)
	}
	if _, err := gh.Checks.ReRequestCheckRun(ctx, owner, repo, checkRunID); err != nil {
		return fmt.Errorf("re-request check run %d: %w", checkRunID, err)
	}
	return nil
}
