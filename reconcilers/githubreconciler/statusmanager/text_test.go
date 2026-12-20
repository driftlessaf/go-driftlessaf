/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package statusmanager

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-github/v88/github"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
)

// ReportDetails has a report that is sent as the check run's text. The
// report is not part of the embedded state.
type ReportDetails struct {
	Message string `json:"message"`
	Report  string `json:"-"`
}

func (d ReportDetails) Text() string { return d.Report }

var _ TextProvider = ReportDetails{}

const textTitle = "Build finished"

// textSession returns a session of sm for the test's pull request, and the
// server that it writes to. The commit has the check run live, or none when
// live is nil.
func textSession[T any](t *testing.T, sm *StatusManager[T], live *github.CheckRun) (*Session[T], *skipServer) {
	t.Helper()

	srv := &skipServer{live: live}
	session := sm.NewSession(srv.start(t), &githubreconciler.Resource{
		Owner: skipOwner, Repo: skipRepo, Type: githubreconciler.ResourceTypePullRequest,
	}, skipSHA)

	if _, err := session.ObservedState(t.Context()); err != nil {
		t.Fatalf("ObservedState: %v", err)
	}

	return session, srv
}

// defaultSummary returns the summary that a write of status to the test's
// commit sends when the details add no Markdown: the embedded state alone.
func defaultSummary[T any](t *testing.T, sm *StatusManager[T], status Status[T]) string {
	t.Helper()

	status.ObservedGeneration = skipSHA

	summary, err := sm.templateExecutor.Embed("", &status)
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}

	return summary
}

// writeOnce writes details once, to a commit that has a check run when
// observed is set. It returns the output that reached GitHub and the default
// summary for details. The details types of TestSetActualStateSendsText have
// no Markdown method, so the default summary is the expected one.
func writeOnce[T any](observed bool, details T) func(*testing.T) ([]sentOutput, string) {
	return func(t *testing.T) ([]sentOutput, string) {
		t.Helper()

		sm := skipManager[T](t, false)

		var live *github.CheckRun
		if observed {
			live = liveRun(t, sm, "Build running", &Status[T]{Status: "in_progress", Details: details})
		}
		session, srv := textSession(t, sm, live)

		status := Status[T]{Status: "completed", Conclusion: "success", Details: details}
		summary := defaultSummary(t, sm, status)

		if err := session.SetActualState(t.Context(), textTitle, &status); err != nil {
			t.Fatalf("SetActualState: %v", err)
		}

		return srv.sentOutputs(), summary
	}
}

// TestSetActualStateSendsText checks the text of a create and of an update.
// A details type with a Text method has its text sent as the check run's
// text. A details type without the method, and a text that is empty, send a
// request with no text field.
func TestSetActualStateSendsText(t *testing.T) {
	const report = "pkg-a: built\npkg-b: failed"

	for _, tc := range []struct {
		name  string
		write func(*testing.T) ([]sentOutput, string)

		wantMethod string
		wantText   *string
	}{{
		name:       "a create sends the text",
		write:      writeOnce(false, ReportDetails{Message: "done", Report: report}),
		wantMethod: "POST",
		wantText:   new(report),
	}, {
		name:       "an update sends the text",
		write:      writeOnce(true, ReportDetails{Message: "done", Report: report}),
		wantMethod: "PATCH",
		wantText:   new(report),
	}, {
		name:       "a create with a pointer as the details sends the text of a method of the pointer type",
		write:      writeOnce(false, &NilSafeDetails{Report: report}),
		wantMethod: "POST",
		wantText:   new(report),
	}, {
		name:       "a create with an empty text has no text field",
		write:      writeOnce(false, ReportDetails{Message: "done"}),
		wantMethod: "POST",
	}, {
		name:       "an update with an empty text has no text field",
		write:      writeOnce(true, ReportDetails{Message: "done"}),
		wantMethod: "PATCH",
	}, {
		name:       "a create for a details type without the method has no text field",
		write:      writeOnce(false, TestDetails{Message: "done"}),
		wantMethod: "POST",
	}, {
		name:       "an update for a details type without the method has no text field",
		write:      writeOnce(true, TestDetails{Message: "done"}),
		wantMethod: "PATCH",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			got, summary := tc.write(t)

			want := []sentOutput{{
				Method:  tc.wantMethod,
				Title:   textTitle,
				Summary: summary,
				HasText: tc.wantText != nil,
				Text:    tc.wantText,
			}}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("outputs sent (-want +got):\n%s", diff)
			}
		})
	}
}

// NilSafeDetails has a Text method on its pointer type that accepts a nil
// pointer.
type NilSafeDetails struct {
	Report string `json:"-"`
}

func (d *NilSafeDetails) Text() string {
	if d == nil {
		return "no details yet"
	}

	return d.Report
}

// PromotedDetails embeds NilSafeDetails by value. Its pointer type has the
// Text method of *NilSafeDetails, and calling it on a nil *PromotedDetails
// reads the embedded field through the nil pointer.
type PromotedDetails struct {
	NilSafeDetails
}

// queued makes the first write of a check run with the details of type T. It
// returns the outputs that reached GitHub and the default summary for those
// details.
func queued[T any](details T) func(*testing.T) ([]sentOutput, string) {
	return func(t *testing.T) ([]sentOutput, string) {
		t.Helper()

		sm := skipManager[T](t, false)
		session, srv := textSession(t, sm, nil)

		status := Status[T]{Status: "queued", Details: details}
		summary := defaultSummary(t, sm, status)

		if err := session.SetActualState(t.Context(), "Queued", &status); err != nil {
			t.Fatalf("SetActualState: %v", err)
		}

		return srv.sentOutputs(), summary
	}
}

// TestSetActualStateWithNilPointerDetails makes the first write of a check
// run before the caller has any details, with a nil pointer as the details.
// Calling Text, Markdown or Annotations on a nil pointer can panic, whichever
// type declares the method, so the write calls none of them and sends the
// default summary, no annotations and no text field.
func TestSetActualStateWithNilPointerDetails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*testing.T) ([]sentOutput, string)
	}{{
		name:  "a Text method of the value type",
		write: queued[*ReportDetails](nil),
	}, {
		name:  "a Markdown method of the value type",
		write: queued[*TestDetailsWithMarkdown](nil),
	}, {
		name:  "an Annotations method of the value type",
		write: queued[*AnnotatedDetails](nil),
	}, {
		name:  "a Text method of the pointer type",
		write: queued[*NilSafeDetails](nil),
	}, {
		name:  "a Text method of an embedded field's pointer type",
		write: queued[*PromotedDetails](nil),
	}, {
		name:  "an interface as the details type, with a nil pointer in it",
		write: queued[TextProvider]((*ReportDetails)(nil)),
	}, {
		name:  "an interface as the details type, with no value in it",
		write: queued[TextProvider](nil),
	}} {
		t.Run(tc.name, func(t *testing.T) {
			got, summary := tc.write(t)

			want := []sentOutput{{
				Method:  "POST",
				Title:   "Queued",
				Summary: summary,
			}}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("outputs sent (-want +got):\n%s", diff)
			}
		})
	}
}

// TestSkipServerRecordsATextKey checks the fake that the tests above read
// their requests from. A request whose output has no text key and a request
// whose text is a JSON null are recorded differently, so a test that expects
// no text field fails for a null.
func TestSkipServerRecordsATextKey(t *testing.T) {
	srv := &skipServer{}
	client := srv.start(t)

	for _, output := range []map[string]any{
		{"title": "Queued", "summary": "waiting"},
		{"title": "Queued", "summary": "waiting", "text": nil},
		{"title": "Queued", "summary": "waiting", "text": "report"},
	} {
		req, err := client.NewRequest(t.Context(), "POST", fmt.Sprintf("repos/%s/%s/check-runs", skipOwner, skipRepo), map[string]any{"output": output})
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if _, err := client.Do(req, nil); err != nil {
			t.Fatalf("Do: %v", err)
		}
	}

	want := []sentOutput{
		{Method: "POST", Title: "Queued", Summary: "waiting"},
		{Method: "POST", Title: "Queued", Summary: "waiting", HasText: true},
		{Method: "POST", Title: "Queued", Summary: "waiting", HasText: true, Text: new("report")},
	}
	if diff := cmp.Diff(want, srv.sentOutputs()); diff != "" {
		t.Errorf("outputs recorded (-want +got):\n%s", diff)
	}
}

// writeOverText writes details over a check run that already shows the same
// title, status and summary with the text liveText, with
// WithSkipUnchangedUpdates on, and returns the texts of the updates that
// reached GitHub.
func writeOverText[T any](liveText string, details T) func(*testing.T) []*string {
	return func(t *testing.T) []*string {
		t.Helper()

		sm := skipManager[T](t, true)
		live := liveRun(t, sm, textTitle, &Status[T]{Status: "in_progress", Details: details})
		live.Output.Text = new(liveText)
		session, srv := textSession(t, sm, live)

		if err := session.SetActualState(t.Context(), textTitle, &Status[T]{Status: "in_progress", Details: details}); err != nil {
			t.Fatalf("SetActualState: %v", err)
		}

		var texts []*string
		for _, sent := range srv.sentOutputs() {
			texts = append(texts, sent.Text)
		}

		return texts
	}
}

// TestSkipUnchangedUpdatesComparesText checks which updates
// WithSkipUnchangedUpdates skips when only the text can differ. An update
// that changes the text is sent. An update that sends no text is skipped
// whatever text the check run shows, as it was before text was sent at all.
func TestSkipUnchangedUpdatesComparesText(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*testing.T) []*string
		want  []*string
	}{{
		name:  "the same text writes nothing",
		write: writeOverText("first report", ReportDetails{Message: "running", Report: "first report"}),
	}, {
		name:  "a changed text writes",
		write: writeOverText("first report", ReportDetails{Message: "running", Report: "second report"}),
		want:  []*string{new("second report")},
	}, {
		name:  "an empty text over a check run with a text writes nothing",
		write: writeOverText("first report", ReportDetails{Message: "running"}),
	}, {
		name:  "a details type without the method over a check run with a text writes nothing",
		write: writeOverText("another writer's text", TestDetails{Message: "running"}),
	}} {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, tc.write(t)); diff != "" {
				t.Errorf("texts of the updates sent (-want +got):\n%s", diff)
			}
		})
	}
}

// TestSkipUnchangedAfterAnUpdateWithoutText writes a text again after an
// update that sent none. GitHub's documentation does not say what such an
// update does to the text that a check run has, so the session does not
// assume that the check run still shows it, and it sends the text again.
func TestSkipUnchangedAfterAnUpdateWithoutText(t *testing.T) {
	const report = "first report"

	sm := skipManager[ReportDetails](t, true)
	running := func(report string) *Status[ReportDetails] {
		return &Status[ReportDetails]{Status: "in_progress", Details: ReportDetails{Message: "running", Report: report}}
	}

	live := liveRun(t, sm, "1/2 built", running(""))
	live.Output.Text = new(report)
	session, srv := textSession(t, sm, live)

	// The title moves and no text is sent.
	if err := session.SetActualState(t.Context(), "2/2 built", running("")); err != nil {
		t.Fatalf("SetActualState without a text: %v", err)
	}

	// The same title, with the text that the check run showed at first.
	if err := session.SetActualState(t.Context(), "2/2 built", running(report)); err != nil {
		t.Fatalf("SetActualState with the text: %v", err)
	}

	var got []*string
	for _, sent := range srv.sentOutputs() {
		got = append(got, sent.Text)
	}
	if diff := cmp.Diff([]*string{nil, new(report)}, got); diff != "" {
		t.Errorf("texts of the updates sent (-want +got):\n%s", diff)
	}
}
