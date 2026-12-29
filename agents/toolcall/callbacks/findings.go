/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package callbacks

import "context"

// FindingKind identifies the type of finding.
type FindingKind string

const (
	// FindingKindCICheck indicates a CI check failure.
	FindingKindCICheck FindingKind = "ciCheck"

	// FindingKindReview indicates a code review with feedback.
	FindingKindReview FindingKind = "review"
)

// Finding represents an issue that needs to be addressed.
// All details are populated at query time to avoid subsequent API calls.
type Finding struct {
	// Kind identifies the type of finding.
	Kind FindingKind `json:"kind" xml:"kind"`

	// Identifier is an opaque string that uniquely identifies this finding.
	Identifier string `json:"identifier" xml:"identifier"`

	// Name is a short human-readable label for the finding, suitable for
	// rendering by downstream consumers. For CI checks it is the check
	// run name (e.g. "Lint"). For review findings it is a path:line
	// locator or author handle. Empty when the construction site has no
	// natural label (callers should fall back to Identifier or render
	// "(unnamed)" — both are valid).
	Name string `json:"name,omitempty" xml:"name,omitempty"`

	// Details contains pre-fetched information about the finding.
	// For CI checks: name, status, conclusion, title, summary, text, detailsUrl
	Details string `json:"details" xml:"details"`

	// DetailsTruncated marks a display preview that cannot identify the full finding.
	DetailsTruncated bool `json:"-" xml:"-"`

	// DetailsURL is the URL to the finding's details page (e.g., GitHub Actions job URL).
	// Used by GetLogs to fetch logs for the finding.
	DetailsURL string `json:"details_url" xml:"details_url"`

	// ExternalID is a CI check's external_id: the identity the App that
	// created the check recorded on it, for check providers to recognize that
	// App's checks. No agent tool takes it, so it is not rendered.
	ExternalID string `json:"-" xml:"-"`

	// CheckAppID is the owning GitHub App's database ID, resolved on demand
	// for providers that distinguish checks with the same name. It is not
	// rendered to the agent. Zero means the owning App is unknown.
	CheckAppID int64 `json:"-" xml:"-"`
}

// FindingCallbacks provides callbacks for fetching finding details.
type FindingCallbacks struct {
	// Findings is the list of findings available in this context.
	// This allows extensions to access finding metadata (like DetailsURL)
	// without requiring a lookup callback.
	Findings []Finding

	// GetDetails retrieves detailed information about a finding.
	// Since details are pre-fetched in the GraphQL query, this just
	// looks up the finding by identifier and returns its Details field.
	GetDetails func(ctx context.Context, kind FindingKind, identifier string) (string, error)

	// GetLogs fetches logs for a finding (e.g., GitHub Actions job logs).
	// Returns the cleaned log content as a string.
	GetLogs func(ctx context.Context, kind FindingKind, identifier string) (string, error)

	// Resolve marks a review thread finding as resolved by calling the
	// GitHub resolveReviewThread mutation.
	Resolve func(ctx context.Context, identifier string) error

	// ResolveWithReply records a disposition and resolution as one operation.
	// Implementations validate both before recording either and retain their
	// publication safeguards, such as waiting for the fixing commit to push.
	ResolveWithReply func(ctx context.Context, identifier, body string) error

	// Reply answers review feedback, e.g. a short disposition before
	// resolving a thread or a refutation for the reviewer to reassess.
	// Implementations may also support linked replies to review bodies.
	// body is the reply text; the callback bounds its length.
	Reply func(ctx context.Context, identifier, body string) error

	// Retry triggers a retry of a failed finding (e.g., rerunning a flaky CI check).
	Retry func(ctx context.Context, kind FindingKind, identifier string) error
}

// HasGetDetails returns true if the GetDetails callback is available.
func (f FindingCallbacks) HasGetDetails() bool {
	return f.GetDetails != nil
}

// HasGetLogs returns true if the GetLogs callback is available.
func (f FindingCallbacks) HasGetLogs() bool {
	return f.GetLogs != nil
}

// HasResolve returns true if the Resolve callback is available.
func (f FindingCallbacks) HasResolve() bool {
	return f.Resolve != nil
}

// HasReply returns true if the Reply callback is available.
func (f FindingCallbacks) HasReply() bool {
	return f.Reply != nil
}

// HasRetry returns true if the Retry callback is available.
func (f FindingCallbacks) HasRetry() bool {
	return f.Retry != nil
}

// GetFinding looks up a finding by kind and identifier.
// Returns nil if not found.
func (f FindingCallbacks) GetFinding(kind FindingKind, identifier string) *Finding {
	for i := range f.Findings {
		if f.Findings[i].Kind == kind && f.Findings[i].Identifier == identifier {
			return &f.Findings[i]
		}
	}
	return nil
}
