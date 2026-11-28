/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package agenttrace

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"chainguard.dev/driftlessaf/agents/note"
	"github.com/google/go-cmp/cmp"
)

// A recorded note's Ref and coordinates survive the JSON the recorders emit,
// and the coordinates resolve back to the stored note through note.Store.Get.
func TestRecordNoteRoundTrip(t *testing.T) {
	ctx := t.Context()
	store := note.NewMem()
	n := note.Note{Key: "harden:" + randomString(), Run: 3, Name: "harden/fix_plan", Author: randomString()}
	body := "fix plan body " + randomString()
	if err := store.Put(ctx, n, strings.NewReader(body)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
	trace := tracer.NewTrace(ctx, randomString())
	if err := trace.RecordNote(n); err != nil {
		t.Fatalf("RecordNote: %v", err)
	}

	raw, err := json.Marshal(trace)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(raw), body) {
		t.Errorf("marshaled trace carries the note body: %s", raw)
	}
	var got struct {
		Notes []NoteRef `json:"notes"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	want := []NoteRef{{
		Ref: note.Ref(n.Key, n.Run, n.Name, n.Author),
		Key: n.Key, Run: n.Run, Name: n.Name, Author: n.Author,
	}}
	if diff := cmp.Diff(want, got.Notes); diff != "" {
		t.Fatalf("notes (-want, +got):\n%s", diff)
	}

	ref := got.Notes[0]
	if gotRef := note.Ref(ref.Key, ref.Run, ref.Name, ref.Author); gotRef != ref.Ref {
		t.Errorf("Ref from coordinates: got = %q, want = %q", gotRef, ref.Ref)
	}
	_, rc, err := store.Get(ctx, ref.Key, ref.Run, ref.Name, ref.Author)
	if err != nil {
		t.Fatalf("Get by recorded coordinates: %v", err)
	}
	defer rc.Close()
	gotBody, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(gotBody) != body {
		t.Errorf("resolved body: got = %q, want = %q", gotBody, body)
	}
}

func TestRecordNoteRejects(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		note      note.Note
		finish    func(*Trace[string])
		wantError string
	}{{
		name:      "missing key",
		note:      note.Note{Run: 1, Name: "review/critique"},
		wantError: "Key is required",
	}, {
		name:      "run zero",
		note:      note.Note{Key: "k", Name: "review/critique"},
		wantError: "Run must be >= 1",
	}, {
		name:      "key not UTF-8",
		note:      note.Note{Key: "k\xff", Run: 1, Name: "review/critique"},
		wantError: "Key is not valid UTF-8",
	}, {
		name:      "name not UTF-8",
		note:      note.Note{Key: "k", Run: 1, Name: "review/\xff"},
		wantError: "Name is not valid UTF-8",
	}, {
		name:      "author not UTF-8",
		note:      note.Note{Key: "k", Run: 1, Name: "review/critique", Author: "a\xff"},
		wantError: "Author is not valid UTF-8",
	}, {
		name:      "after complete",
		note:      note.Note{Key: "k", Run: 1, Name: "review/critique"},
		finish:    func(tr *Trace[string]) { tr.complete("done", nil) },
		wantError: "trace has finished",
	}, {
		name:      "after suspend",
		note:      note.Note{Key: "k", Run: 1, Name: "review/critique"},
		finish:    func(tr *Trace[string]) { tr.Suspend("awaiting answer") },
		wantError: "trace has finished",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
			trace := tracer.NewTrace(t.Context(), randomString())
			if tc.finish != nil {
				tc.finish(trace)
			}
			err := trace.RecordNote(tc.note)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("RecordNote: got = %v, want containing %q", err, tc.wantError)
			}
			if len(trace.Notes) != 0 {
				t.Errorf("Notes: got = %v, want none", trace.Notes)
			}
		})
	}
}

// A trace that records no notes marshals without a notes key, so existing rows
// and consumers see the same document they did before the field existed.
func TestRecordNoteAbsentKeepsShape(t *testing.T) {
	tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
	trace := tracer.NewTrace(t.Context(), randomString())
	trace.complete("ok", nil)
	if got := marshalRoundTrip(t, trace); got["notes"] != nil {
		t.Errorf("notes: got = %v, want absent", got["notes"])
	}
}

func TestRecordNoteConcurrent(t *testing.T) {
	tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
	trace := tracer.NewTrace(t.Context(), randomString())

	const writers = 16
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			if err := trace.RecordNote(note.Note{Key: "k", Run: 1, Name: "step", Author: string(rune('a' + i))}); err != nil {
				t.Errorf("RecordNote: %v", err)
			}
			_ = trace.String()
		})
	}
	wg.Wait()
	trace.complete("ok", nil)

	if got := len(trace.Notes); got != writers {
		t.Errorf("Notes: got = %d, want = %d", got, writers)
	}
}

// RecordNote stamps a span event on the root span carrying the Ref and
// coordinates, so OTel backends link the trace to the note without the body.
func TestRecordNoteSpanEvent(t *testing.T) {
	sr := setupRecorder(t)
	n := note.Note{Key: "harden:" + randomString(), Run: 2, Name: "review/critique", Author: randomString()}

	trace, done := StartTrace[string](t.Context(), randomString())
	if err := trace.RecordNote(n); err != nil {
		t.Fatalf("RecordNote: %v", err)
	}
	done("ok", nil)

	ended := sr.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans: got = %d, want = 1", len(ended))
	}
	events := ended[0].Events()
	if len(events) != 1 || events[0].Name != noteEventName {
		t.Fatalf("span events: got = %v, want one %q", events, noteEventName)
	}
	got := make(map[string]string, len(events[0].Attributes))
	for _, kv := range events[0].Attributes {
		got[string(kv.Key)] = kv.Value.String()
	}
	want := map[string]string{
		"driftlessaf.note.ref":    note.Ref(n.Key, n.Run, n.Name, n.Author),
		"driftlessaf.note.key":    n.Key,
		"driftlessaf.note.run":    "2",
		"driftlessaf.note.name":   n.Name,
		"driftlessaf.note.author": n.Author,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("event attributes (-want, +got):\n%s", diff)
	}
}

// Store.Put overwrites, so recording the same coordinates twice keeps one Notes
// entry and one span event, while a different note still appends.
func TestRecordNoteRepeatIsNoop(t *testing.T) {
	sr := setupRecorder(t)
	n := note.Note{Key: "harden:" + randomString(), Run: 1, Name: "review/critique", Author: randomString()}
	other := note.Note{Key: n.Key, Run: 2, Name: n.Name, Author: n.Author}

	trace, done := StartTrace[string](t.Context(), randomString())
	for _, rec := range []note.Note{n, n, other} {
		if err := trace.RecordNote(rec); err != nil {
			t.Fatalf("RecordNote: %v", err)
		}
	}
	done("ok", nil)

	want := []string{note.Ref(n.Key, n.Run, n.Name, n.Author), note.Ref(other.Key, other.Run, other.Name, other.Author)}
	gotNotes := make([]string, 0, len(trace.Notes))
	for _, r := range trace.Notes {
		gotNotes = append(gotNotes, r.Ref)
	}
	if diff := cmp.Diff(want, gotNotes); diff != "" {
		t.Errorf("Notes refs (-want, +got):\n%s", diff)
	}

	ended := sr.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans: got = %d, want = 1", len(ended))
	}
	gotEvents := make([]string, 0, len(ended[0].Events()))
	for _, ev := range ended[0].Events() {
		for _, kv := range ev.Attributes {
			if kv.Key == "driftlessaf.note.ref" {
				gotEvents = append(gotEvents, kv.Value.AsString())
			}
		}
	}
	if diff := cmp.Diff(want, gotEvents); diff != "" {
		t.Errorf("span event refs (-want, +got):\n%s", diff)
	}
}

// String renders each recorded note with its coordinates %q-quoted.
func TestRecordNoteString(t *testing.T) {
	tracer := &mockTracer[string]{traces: &[]*Trace[string]{}}
	trace := tracer.NewTrace(t.Context(), randomString())
	// The quote and newline only render escaped under %q.
	n := note.Note{Key: randomString(), Run: 4, Name: "plan\n" + randomString(), Author: `a"` + randomString()}
	if err := trace.RecordNote(n); err != nil {
		t.Fatalf("RecordNote: %v", err)
	}

	got := trace.String()
	want := fmt.Sprintf("\nNotes (1):\n  %s (key %q, run %d, name %q, author %q)\n", note.Ref(n.Key, n.Run, n.Name, n.Author), n.Key, n.Run, n.Name, n.Author)
	if !strings.Contains(got, want) {
		t.Errorf("String() = %q, want it to contain %q", got, want)
	}
}
