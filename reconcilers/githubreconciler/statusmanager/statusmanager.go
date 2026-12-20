/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package statusmanager

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"sync"

	"cloud.google.com/go/compute/metadata"
	"github.com/chainguard-dev/clog"
	"github.com/google/go-github/v88/github"

	"chainguard.dev/driftlessaf/internal/cloudrun"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	internaltemplate "chainguard.dev/driftlessaf/reconcilers/githubreconciler/internal/template"
)

// Status represents the overall status of reconciliation
type Status[T any] struct {
	// ObservedGeneration is the last commit SHA that was fully processed
	ObservedGeneration string `json:"observedGeneration"`

	// Status represents the current status of the check run
	// Can be: "queued", "in_progress", or "completed"
	Status string `json:"status"`

	// Conclusion represents the conclusion when status is "completed"
	// Can be: "action_required", "cancelled", "failure", "neutral",
	// "success", "skipped", "stale", or "timed_out"
	Conclusion string `json:"conclusion,omitempty"`

	// Details contains reconciler-specific state data
	Details T `json:"details"`
}

// StatusManager manages reconciliation status via GitHub Check Runs
type StatusManager[T any] struct {
	identity          string
	externalID        string
	externalIDMatcher func(string) bool
	projectID         string
	serviceName       string
	isJob             bool
	readOnly          bool
	detailsURLFunc    DetailsURLFunc
	publisherAppID    int64
	skipUnchanged     bool
	templateExecutor  *internaltemplate.Template[Status[T]]
}

// DetailsURLFunc builds the "Details" link attached to a reconciler's check run
// for the given resource and SHA. Returning an empty string omits the link,
// which is appropriate for externally-facing bots whose operators' logs (e.g.
// the default Cloud Logging query) are not accessible to the repositories the
// bot runs against.
type DetailsURLFunc func(res *githubreconciler.Resource, sha string) string

// Option configures a StatusManager.
type Option func(*config)

type config struct {
	externalID        string
	externalIDMatcher func(string) bool
	detailsURL        DetailsURLFunc
	publisherAppID    int64
	skipUnchanged     bool
}

// WithExternalID sets app-owned metadata on the initial check creation and subsequent updates.
func WithExternalID(value string) Option {
	return func(c *config) { c.externalID = value }
}

// WithExternalIDMatcher restricts observed checks to those whose external_id matches.
// The caller interprets its own metadata format; nil leaves lookup unchanged.
func WithExternalIDMatcher(matches func(string) bool) Option {
	return func(c *config) { c.externalIDMatcher = matches }
}

// WithDetailsURL overrides how the check run "Details" link is built. By default
// the link points at the reconciler's Cloud Logging query in the GCP console.
func WithDetailsURL(fn DetailsURLFunc) Option {
	return func(c *config) { c.detailsURL = fn }
}

// WithoutDetailsURL omits the check run "Details" link entirely. Use this for
// externally-facing reconcilers, since the default Cloud Logging link is not
// accessible to external repositories.
func WithoutDetailsURL() Option {
	return WithDetailsURL(func(*githubreconciler.Resource, string) string { return "" })
}

// WithPublisherAppID scopes ObservedState and ObservedStateAtSHA to check
// runs published by the given GitHub App ID, ignoring a same-named run from
// a different App. Without it, two reconciler instances publishing under
// the same check name against the same repo read back each other's runs as
// their own, and the second silently skips its own evaluation.
//
// Instances sharing one App identity (e.g. the same org-scoped Octo STS app)
// aren't distinguishable this way; that needs a distinct check name instead.
func WithPublisherAppID(appID int64) Option {
	return func(c *config) { c.publisherAppID = appID }
}

// WithSkipUnchangedUpdates stops SetActualState from writing a check run that
// would be left exactly as it already is. The session compares the update it
// is about to send against what ObservedState read back in the same session —
// name, status, conclusion, details URL, output title and summary — and when
// every one of them matches, it returns without calling GitHub. The output
// text is compared too when the update sends one (see TextProvider).
//
// This exists because a reconciler that polls a long-running job re-derives
// the same state on every wake-up: the run has not changed phase, so the title
// and the embedded status are byte-identical to the ones already on the check
// run, and the update spends a write from the App installation's hourly budget
// to store what is already stored. A poll every five minutes over a run's
// lifetime is most of a reconciler's check-run traffic.
//
// It is off by default, and deliberately conservative when on:
//
//   - Only the UPDATE path is ever skipped. With no check run observed in this
//     session there is nothing to compare against, so the create proceeds.
//   - An update carrying annotations is never skipped. GitHub appends
//     annotations rather than replacing them, and a check run's listing does
//     not carry their content — only a count — so equal counts do not mean
//     equal annotations. Reconcilers that publish annotations keep today's
//     behaviour exactly.
//
// A skipped write leaves GitHub's state untouched by construction, so the
// session's view of it stays accurate for any later write in the same session.
func WithSkipUnchangedUpdates() Option {
	return func(c *config) { c.skipUnchanged = true }
}

// NewStatusManager creates a new status manager with the given identity
func NewStatusManager[T any](ctx context.Context, identity string, opts ...Option) (*StatusManager[T], error) {
	return newStatusManager[T](ctx, identity, false, opts...)
}

// NewReadOnlyStatusManager creates a new read-only status manager with the given identity.
// A read-only status manager will fail any operations that attempt to mutate GitHub state.
func NewReadOnlyStatusManager[T any](ctx context.Context, identity string, opts ...Option) (*StatusManager[T], error) {
	return newStatusManager[T](ctx, identity, true, opts...)
}

func newStatusManager[T any](ctx context.Context, identity string, readOnly bool, opts ...Option) (*StatusManager[T], error) {
	// Get project ID from metadata
	projectID, err := metadata.ProjectIDWithContext(ctx)
	if err != nil {
		clog.InfoContextf(ctx, "Unable to detect project-id: %v", err)
	}

	// Resolve the running resource's identity once at startup. Prefers the
	// Cloud Run service variables and falls back to the job variables.
	serviceName := cloudrun.ServiceName()
	if serviceName == "" {
		clog.InfoContext(ctx, "Unable to detect reconciler service: neither K_SERVICE nor CLOUD_RUN_JOB is set")
	}

	templateExecutor, err := internaltemplate.New[Status[T]](identity, "-status", "status")
	if err != nil {
		return nil, fmt.Errorf("creating template executor: %w", err)
	}

	cfg := &config{}
	for _, opt := range opts {
		opt(cfg)
	}

	return &StatusManager[T]{
		identity:          identity,
		externalID:        cfg.externalID,
		externalIDMatcher: cfg.externalIDMatcher,
		projectID:         projectID,
		serviceName:       serviceName,
		isJob:             cloudrun.IsJob(),
		readOnly:          readOnly,
		detailsURLFunc:    cfg.detailsURL,
		publisherAppID:    cfg.publisherAppID,
		skipUnchanged:     cfg.skipUnchanged,
		templateExecutor:  templateExecutor,
	}, nil
}

// Session represents a reconciliation session for a specific resource
type Session[T any] struct {
	manager  *StatusManager[T]
	client   *github.Client
	resource *githubreconciler.Resource
	sha      string
	readOnly bool

	mu         sync.Mutex
	checkRunID *int64        // Set when we find an existing check run
	live       *checkRunFace // What the check run currently shows; see WithSkipUnchangedUpdates
}

// checkRunFace is the part of a check run an update sets: everything
// SetActualState puts in the request, and nothing else. Two equal values mean
// an update would leave GitHub exactly as it found it.
//
// Comparable on purpose — every field is a string, so equality is `==` and
// cannot silently miss a field the way a hand-written comparison drifts into
// doing when a new field is added to the request.
type checkRunFace struct {
	externalID string
	name       string
	status     string
	conclusion string
	detailsURL string
	title      string
	summary    string
	text       string
}

// getLive returns what the check run is known to show, or nil when this
// session has neither read nor written it.
func (s *Session[T]) getLive() *checkRunFace {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live
}

// setLive records what the check run shows, after a read or a write.
func (s *Session[T]) setLive(face checkRunFace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.live = &face
}

// NewSession creates a new reconciliation session for a GitHub resource and SHA.
// The resource provides owner, repo, and URL (used as key for log filtering).
// The SHA is the commit to attach check runs to.
func (sm *StatusManager[T]) NewSession(client *github.Client, res *githubreconciler.Resource, sha string) *Session[T] {
	return &Session[T]{
		manager:  sm,
		client:   client,
		resource: res,
		sha:      sha,
		readOnly: sm.readOnly,
	}
}

// getCheckRunID returns the stored check run ID if set
func (s *Session[T]) getCheckRunID() *int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkRunID
}

// setCheckRunID stores a check run ID for future updates
func (s *Session[T]) setCheckRunID(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkRunID = &id
}

// buildDetailsURL builds the check run "Details" link for this resource and SHA.
// When a custom DetailsURLFunc is configured it is used (and may return "" to
// omit the link); otherwise it defaults to the reconciler's Cloud Logging query.
func (s *Session[T]) buildDetailsURL() string {
	if s.manager.detailsURLFunc != nil {
		return s.manager.detailsURLFunc(s.resource, s.sha)
	}

	// Build the Cloud Logging URL with both key and SHA filters. The query
	// filters for:
	// - Cloud Run logs for this resource (revision for services, job for jobs)
	// - The resource key (PR URL) in jsonPayload.key
	// - The SHA in jsonPayload.sha
	resourceType, nameLabel := "cloud_run_revision", "service_name"
	if s.manager.isJob {
		resourceType, nameLabel = "cloud_run_job", "job_name"
	}
	query := fmt.Sprintf(`resource.type=%q
resource.labels.%s=%q
jsonPayload.key=%q
jsonPayload.sha=%q`,
		resourceType,
		nameLabel,
		s.manager.serviceName,
		s.resource.URL,
		s.sha,
	)

	encodedQuery := url.QueryEscape(query)

	return fmt.Sprintf(
		"https://console.cloud.google.com/logs/query;query=%s;storageScope=project;summaryFields=:false:32:beginning;duration=P2D?project=%s",
		encodedQuery,
		s.manager.projectID,
	)
}

// findCheckRun re-checks the App ID client-side even though it's also passed
// server-side to ListCheckRunsForRef: a run this reconciler doesn't own must
// never be mistaken for its own observed state (see WithPublisherAppID).
func findCheckRun(ctx context.Context, client *github.Client, owner, repo, sha, name string, publisherAppID int64, matchesExternalID func(string) bool) (*github.CheckRun, error) {
	opts := &github.ListCheckRunsOptions{CheckName: new(name)}
	if publisherAppID != 0 {
		opts.AppID = new(publisherAppID)
	}
	checkRuns, _, err := client.Checks.ListCheckRunsForRef(ctx, owner, repo, sha, opts)
	if err != nil {
		return nil, fmt.Errorf("listing check runs: %w", err)
	}

	for _, run := range checkRuns.CheckRuns {
		if run.GetName() != name {
			continue
		}
		if publisherAppID != 0 && run.GetApp().GetID() != publisherAppID {
			continue
		}
		if matchesExternalID != nil && !matchesExternalID(run.GetExternalID()) {
			continue
		}
		return run, nil
	}

	return nil, nil
}

// ObservedState retrieves the last observed state for the current SHA
func (s *Session[T]) ObservedState(ctx context.Context) (*Status[T], error) {
	name, err := checkRunName(s.manager.identity, s.resource)
	if err != nil {
		return nil, err
	}

	run, err := findCheckRun(ctx, s.client, s.resource.Owner, s.resource.Repo, s.sha, name, s.manager.publisherAppID, s.manager.externalIDMatcher)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, nil // No status found
	}

	// Record the check run ID for potential updates
	s.setCheckRunID(run.GetID())

	// Record what the run currently shows, so a later SetActualState can tell
	// whether it would change anything (see WithSkipUnchangedUpdates). This is
	// free: the listing above already carried every one of these fields.
	s.setLive(checkRunFace{
		name:       run.GetName(),
		externalID: run.GetExternalID(),
		status:     run.GetStatus(),
		conclusion: run.GetConclusion(),
		detailsURL: run.GetDetailsURL(),
		title:      run.GetOutput().GetTitle(),
		summary:    run.GetOutput().GetSummary(),
		text:       run.GetOutput().GetText(),
	})

	// Extract status from output
	return s.manager.extractStatusFromOutput(run.Output)
}

// CheckRunStatus returns the status and conclusion last read or written by this
// session, or empty strings if neither has happened. It makes no API call.
// GitHub can complete a run without updating the state embedded in its summary.
func (s *Session[T]) CheckRunStatus() (status, conclusion string) {
	if live := s.getLive(); live != nil {
		return live.status, live.conclusion
	}
	return "", ""
}

// ObservedStateAtSHA retrieves the status for a specific commit SHA without creating a session.
// This is useful for gathering historical status across multiple commits.
func (sm *StatusManager[T]) ObservedStateAtSHA(
	ctx context.Context,
	client *github.Client,
	res *githubreconciler.Resource,
	sha string,
) (*Status[T], error) {
	name, err := checkRunName(sm.identity, res)
	if err != nil {
		return nil, err
	}

	run, err := findCheckRun(ctx, client, res.Owner, res.Repo, sha, name, sm.publisherAppID, sm.externalIDMatcher)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, nil
	}

	return sm.extractStatusFromOutput(run.Output)
}

// SetActualState updates the state for the current SHA
func (s *Session[T]) SetActualState(ctx context.Context, title string, status *Status[T]) error {
	if s.readOnly {
		return errors.New("cannot set actual state: status manager is read-only")
	}

	name, err := checkRunName(s.manager.identity, s.resource)
	if err != nil {
		return err
	}

	// Ensure ObservedGeneration is set to current SHA
	status.ObservedGeneration = s.sha

	// Build markdown output with embedded JSON
	output, err := s.manager.buildCheckRunOutput(status)
	if err != nil {
		return fmt.Errorf("building output: %w", err)
	}

	// Build the details URL for logs. An empty URL (e.g. an externally-facing
	// bot that opted out) is omitted rather than sent as a blank link.
	detailsURL := s.buildDetailsURL()
	var detailsURLPtr *string
	if detailsURL != "" {
		detailsURLPtr = &detailsURL
	}

	var externalID *string
	if s.manager.externalID != "" {
		externalID = new(s.manager.externalID)
	}

	// Only pass Conclusion if it's not empty
	var conclusionPtr *string
	if status.Conclusion != "" {
		conclusionPtr = &status.Conclusion
	}

	// Build CheckRunOutput with optional annotations
	checkOutput := &github.CheckRunOutput{
		Title:   new(title),
		Summary: new(output),
	}

	// Check if Details implements Annotated interface
	if annotated, ok := detailsAs[Annotated](status.Details); ok {
		annotations := annotated.Annotations()
		if len(annotations) > 0 {
			checkOutput.Annotations = annotations
			checkOutput.AnnotationsCount = new(len(annotations))
		}
	}

	// Check if Details implements TextProvider interface
	var text string
	if provider, ok := detailsAs[TextProvider](status.Details); ok {
		text = provider.Text()
	}
	if text != "" {
		checkOutput.Text = &text
	}

	// Everything this request would set. Compared against what the check run
	// already shows to decide whether the request is worth making at all.
	desired := checkRunFace{
		name:       name,
		externalID: s.manager.externalID,
		status:     status.Status,
		conclusion: status.Conclusion,
		detailsURL: detailsURL,
		title:      title,
		summary:    output,
		text:       text,
	}

	if externalID == nil {
		if live := s.getLive(); live != nil {
			desired.externalID = live.externalID
		}
	}

	// Check if we have a check run ID from ObservedState
	if checkRunID := s.getCheckRunID(); checkRunID != nil {
		// A write that would change nothing is not worth a call against the
		// App installation's hourly budget. Opt-in, and never when the update
		// carries annotations — GitHub appends those and a listing reports
		// only their count, so equal counts would not mean equal annotations.
		// See WithSkipUnchangedUpdates.
		if s.manager.skipUnchanged && len(checkOutput.Annotations) == 0 {
			if live := s.getLive(); live != nil {
				// An update that sends no text is compared without the text.
				// The text that the session records after such an update
				// stays empty: GitHub does not document what the update does
				// to a check run's text, so a later update that sends a text
				// is never skipped because of a text that was read before.
				unchanged := desired
				if text == "" {
					unchanged.text = live.text
				}

				if *live == unchanged {
					mCheckRunWrites.WithLabelValues("unchanged").Inc()
					clog.DebugContext(ctx, "check run already shows this state; skipping the update",
						"check_run_id", *checkRunID, "sha", s.sha)
					return nil
				}
			}
		}

		// Update existing check run
		_, _, err = s.client.Checks.UpdateCheckRun(ctx, s.resource.Owner, s.resource.Repo, *checkRunID, github.UpdateCheckRunOptions{
			Name:       name,
			ExternalID: externalID,
			Status:     &status.Status,
			Conclusion: conclusionPtr,
			DetailsURL: detailsURLPtr,
			Output:     checkOutput,
		})

		if err != nil {
			return fmt.Errorf("updating check run: %w", err)
		}

		// The check run now shows what was just written, so a later write in
		// this session compares against the truth rather than a stale read.
		s.setLive(desired)
		mCheckRunWrites.WithLabelValues("updated").Inc()

		return nil
	}

	// Create new check run
	checkRun, _, err := s.client.Checks.CreateCheckRun(ctx, s.resource.Owner, s.resource.Repo, github.CreateCheckRunOptions{
		Name:       name,
		ExternalID: externalID,
		HeadSHA:    s.sha,
		Status:     &status.Status,
		Conclusion: conclusionPtr,
		DetailsURL: detailsURLPtr,
		Output:     checkOutput,
	})

	if err != nil {
		return fmt.Errorf("creating check run: %w", err)
	}

	// Store the ID for future updates
	s.setCheckRunID(checkRun.GetID())
	s.setLive(desired)
	mCheckRunWrites.WithLabelValues("created").Inc()

	return nil
}

// ResetForRerun resets a check so its owning reconciler reprocesses the
// resource. It honors a user's "Re-run" click in the GitHub UI (a
// check_run.rerequested webhook).
//
// It creates a fresh check run rather than updating the existing one. A
// completed check run's conclusion is sticky: GitHub will not let an update move
// it back to a non-terminal state, so an in-place update leaves the prior
// red/green state showing. A new check run with the same name and head SHA
// supersedes the old one — GitHub surfaces the latest run per name — resetting
// the displayed state to a pending (queued) state. ListCheckRunsForRef likewise
// defaults to the latest run per name, so the owning reconciler observes this one.
//
// The new run carries a summary with no embedded status marker, so the
// reconciler's next ObservedState reports no observed state (see
// extractStatusFromOutput) and it does the work again, overwriting this
// placeholder.
//
// client must be authenticated as the GitHub App that owns the check.
func ResetForRerun(ctx context.Context, client *github.Client, owner, repo, name, headSHA string) error {
	if _, _, err := client.Checks.CreateCheckRun(ctx, owner, repo, github.CreateCheckRunOptions{
		Name:    name,
		HeadSHA: headSHA,
		Status:  new("queued"),
		Output: &github.CheckRunOutput{
			Title:   new("Re-run requested"),
			Summary: new("Re-run requested; awaiting reprocessing."),
		},
	}); err != nil {
		return fmt.Errorf("creating check run for re-run: %w", err)
	}
	return nil
}

// markdownProvider is an interface for types that can provide markdown representation
type markdownProvider interface {
	Markdown() string
}

// Annotated is an interface for types that can provide GitHub check run annotations
type Annotated interface {
	Annotations() []*github.CheckRunAnnotation
}

// TextProvider is an interface for details types that provide the text of the
// check run's output, which GitHub shows below the summary. SetActualState
// sends a text that is not empty, and sends no text field otherwise. GitHub's
// documentation does not say what an update without a text does to the text
// that a check run already has.
//
// GitHub rejects a text of more than 65535 characters, and SetActualState
// does not shorten it. The text is not part of the embedded state, so a
// field that it is built from needs the JSON tag "-" to stay out of the
// summary.
//
// SetActualState asserts the interface on the details value. A Text method
// with a pointer receiver is therefore not found when the details type
// parameter is the struct type. Text is not called on details that are a nil
// pointer.
type TextProvider interface {
	Text() string
}

// detailsAs returns details as the optional interface H, which is one of
// markdownProvider, Annotated and TextProvider.
//
// It returns nothing for details that are a nil pointer, whichever type
// declares the methods of H, so a Status whose pointer details are not set
// yet is written without that output. A method of the struct type, and a
// method that is promoted from an embedded field, cannot be called on a nil
// pointer. A method of the pointer type could accept one, and the type's
// method set does not show whether it does.
func detailsAs[H any](details any) (H, bool) {
	hook, ok := details.(H)
	if !ok {
		return hook, false
	}

	if v := reflect.ValueOf(details); v.Kind() == reflect.Pointer && v.IsNil() {
		var none H
		return none, false
	}

	return hook, true
}

// checkRunName returns the check run name for the given identity and resource.
// For pull requests, returns the identity as-is.
// For paths, returns "{identity} ({path})" to distinguish different paths.
// Returns an error if the resource type is not supported by StatusManager.
func checkRunName(identity string, res *githubreconciler.Resource) (string, error) {
	switch res.Type {
	case githubreconciler.ResourceTypePullRequest:
		return identity, nil
	case githubreconciler.ResourceTypePath:
		return fmt.Sprintf("%s (%s)", identity, res.Path), nil
	case githubreconciler.ResourceTypeIssue:
		return "", errors.New("issues are not supported by StatusManager")
	default:
		return "", fmt.Errorf("unrecognized resource type: %s", res.Type)
	}
}

// buildCheckRunOutput builds the markdown output with embedded status data
func (sm *StatusManager[T]) buildCheckRunOutput(status *Status[T]) (string, error) {
	var markdown string

	// Check if Details implements Markdown() method
	if provider, ok := detailsAs[markdownProvider](status.Details); ok {
		// Use the custom markdown representation
		markdown = provider.Markdown()
	}
	// If no Markdown() method or empty output, no visible content

	// Embed status data using the template executor
	return sm.templateExecutor.Embed(markdown, status)
}

// ExtractFromSummary decodes the embedded status from a check run summary the
// caller already holds, without making an API call to fetch the check run.
// Consumers that read another reconciler's embedded state (e.g. an approver
// inspecting a review bot's check summary) should use this shared decoder rather
// than hand-rolling the marker regex: it applies the authoritative last-marker
// parse for this manager's identity, so a forged marker planted earlier in the
// attacker-influenced visible body cannot win over the producer's genuine
// appended marker.
//
// A summary that carries no parseable marker for this identity yields
// (nil, nil), mirroring extractStatusFromOutput's "no observed state" contract.
// A marker whose payload is present but malformed returns an error, so callers
// can distinguish "no status embedded" from "a status was embedded but is
// corrupt".
func (sm *StatusManager[T]) ExtractFromSummary(summary string) (*Status[T], error) {
	return decodeSummary(sm.templateExecutor, summary)
}

// DecodeSummary reads a producer's embedded status without environment discovery
// or GitHub I/O. The last marker is authoritative; corrupt state is an error.
func DecodeSummary[T any](identity, summary string) (*Status[T], error) {
	decoder, err := internaltemplate.New[Status[T]](identity, "-status", "status")
	if err != nil {
		return nil, err
	}
	return decodeSummary(decoder, summary)
}

func decodeSummary[T any](decoder *internaltemplate.Template[Status[T]], summary string) (*Status[T], error) {
	status, err := decoder.Extract(summary)
	if err != nil {
		// A present-but-corrupt marker surfaces the error; a summary with no
		// marker at all is "no status embedded" (nil, nil). Matched on the
		// template package's sentinel via errors.Is, not the error string, so a
		// reworded message cannot silently reclassify corrupt state as absent.
		if errors.Is(err, internaltemplate.ErrUnmarshalData) {
			return nil, err
		}
		return nil, nil //nolint:nilerr // no parseable marker means "no observed state"
	}
	return status, nil
}

// extractStatusFromOutput extracts the embedded status from a check run's output.
// A nil output, or one whose summary carries no parseable embedded status — e.g.
// cleared by a re-run reset, or otherwise corrupt — yields a nil status, which
// the reconciler treats as no observed state and reprocesses. This keeps stored
// status self-healing. The error result is retained for symmetry with the
// Observed* callers; extraction failures are deliberately reported as "no
// observed state" rather than surfaced.
//
// This deliberately differs from ExtractFromSummary, which surfaces a
// corrupt-marker error (ErrUnmarshalData) instead of swallowing it: the two
// decoders are not interchangeable on a corrupt summary (this one returns "no
// state", that one returns an error). The self-heal contract is why the
// reconciler's own read path swallows; a cross-identity reader wants to know
// the state was present but unreadable.
//
//nolint:unparam // see above: error is always nil by design
func (sm *StatusManager[T]) extractStatusFromOutput(output *github.CheckRunOutput) (*Status[T], error) {
	if output == nil || output.Summary == nil {
		return nil, nil
	}
	status, err := sm.templateExecutor.Extract(*output.Summary)
	if err != nil {
		return nil, nil //nolint:nilerr // no parseable status means "no observed state"
	}
	return status, nil
}
