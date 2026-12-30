/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package metapathreconciler

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/go-github/v88/github"
)

// missingRequiredChecks observes registration, not success. Failed checks stay
// repair findings, while action-required checks remain human holds. Read errors
// abort recovery rather than treating an incomplete view as missing CI.
func missingRequiredChecks(ctx context.Context, gh *github.Client, owner, repo, base, sha string, observeAllHolds bool) ([]string, bool, error) {
	branch, _, err := gh.Repositories.GetBranch(ctx, owner, repo, base, 0)
	if err != nil {
		return nil, false, fmt.Errorf("read branch metadata: %w", err)
	}
	classic := branch.GetProtection().GetRequiredStatusChecks()
	required := slices.Clone(classic.GetChecks())
	if len(required) == 0 {
		for _, name := range classic.GetContexts() {
			required = append(required, &github.RequiredStatusCheck{Context: name})
		}
	}
	for page := 1; ; {
		rules, resp, err := gh.Repositories.ListRulesForBranch(ctx, owner, repo, base, &github.ListOptions{Page: page, PerPage: 100})
		if err != nil {
			return nil, false, fmt.Errorf("read branch rules: %w", err)
		}
		for _, rule := range rules.RequiredStatusChecks {
			for _, check := range rule.Parameters.RequiredStatusChecks {
				required = append(required, &github.RequiredStatusCheck{Context: check.GetContext(), AppID: check.IntegrationID})
			}
		}
		if resp.NextPage == 0 {
			break
		}
		page = resp.NextPage
	}
	if len(required) == 0 && !observeAllHolds {
		return nil, false, nil
	}
	var runs []*github.CheckRun
	var held bool
	for page := 1; ; {
		checks, resp, err := gh.Checks.ListCheckRunsForRef(ctx, owner, repo, sha, &github.ListCheckRunsOptions{Page: page, PerPage: 100, Filter: new("latest")})
		if err != nil {
			return nil, false, fmt.Errorf("read check runs: %w", err)
		}
		runs = append(runs, checks.CheckRuns...)
		if resp.NextPage == 0 {
			break
		}
		page = resp.NextPage
	}
	for _, run := range runs {
		held = held || run.GetConclusion() == "action_required" || run.GetStatus() != "completed"
	}
	// Comparison recovery also observes holds on optional checks and legacy statuses.
	required = slices.DeleteFunc(required, func(check *github.RequiredStatusCheck) bool {
		return slices.ContainsFunc(runs, func(run *github.CheckRun) bool {
			return run.GetName() == check.Context && (check.GetAppID() <= 0 || run.GetApp().GetID() == check.GetAppID())
		})
	})
	if len(required) == 0 && !observeAllHolds {
		return nil, held, nil
	}
	seenStatuses := map[string]struct{}{}
	for page := 1; ; {
		batch, resp, err := gh.Repositories.ListStatuses(ctx, owner, repo, sha, &github.ListOptions{Page: page, PerPage: 100})
		if err != nil {
			return nil, false, fmt.Errorf("read commit statuses: %w", err)
		}
		for _, status := range batch {
			if _, seen := seenStatuses[status.GetContext()]; !seen {
				held = held || status.GetState() == "pending"
				seenStatuses[status.GetContext()] = struct{}{}
			}
		}
		if resp.NextPage == 0 {
			break
		}
		page = resp.NextPage
	}
	var missing []string
	for _, check := range required {
		// Legacy statuses carry no App ID. Their presence is sufficient to
		// avoid a speculative branch refresh; the landing gate verifies CI.
		_, present := seenStatuses[check.Context]
		if !present && !slices.Contains(missing, check.Context) {
			missing = append(missing, check.Context)
		}
	}
	slices.Sort(missing)
	return missing, held, nil
}
