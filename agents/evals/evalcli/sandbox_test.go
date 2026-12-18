/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	"github.com/google/go-cmp/cmp"
)

// writeFiles materialises name->content under dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Run identical queries against the real callback and the eval sandbox. Pin
// concrete matches too: agreement between two empty results is not fidelity.
func TestSandboxSearchContract(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "files")
	writeFiles(t, root, map[string]string{
		"a.go": "alpha beta alpha", "b.txt": "beta", "sub/c.go": "α beta",
		".git/hidden.go": "alpha", "sub/.cache/hidden.go": "beta",
	})
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	real := callbacks.LocalWorktree(r)
	for _, base := range []string{"", filepath.Dir(root)} {
		cb, err := NewSandboxCallbacks(SandboxConfig{Root: root, SymlinkAwareBase: base})
		if err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct {
			name, path, pattern, filter string
			offset, limit               int
			want                        callbacks.SearchResult
			wantErr                     bool
		}{
			{name: "regex and all occurrences", path: ".", pattern: "alpha|beta", filter: "*.go", want: callbacks.SearchResult{Matches: []callbacks.Match{
				{Path: "a.go", Offset: 0, Length: 5}, {Path: "a.go", Offset: 6, Length: 4},
				{Path: "a.go", Offset: 11, Length: 5}, {Path: "sub/c.go", Offset: 3, Length: 4},
			}}},
			{name: "first page", path: ".", pattern: "alpha|beta", offset: 1, limit: 2, want: callbacks.SearchResult{Matches: []callbacks.Match{
				{Path: "a.go", Offset: 6, Length: 4}, {Path: "a.go", Offset: 11, Length: 5},
			}, NextOffset: new(3), HasMore: true}},
			{name: "last page", path: ".", pattern: "alpha|beta", offset: 3, limit: 2, want: callbacks.SearchResult{Matches: []callbacks.Match{
				{Path: "b.txt", Offset: 0, Length: 4}, {Path: "sub/c.go", Offset: 3, Length: 4},
			}}},
			{name: "subdirectory", path: "sub", pattern: "b.ta", want: callbacks.SearchResult{Matches: []callbacks.Match{{Path: "sub/c.go", Offset: 3, Length: 4}}}},
			{name: "past end", path: ".", pattern: "alpha", offset: 100},
			{name: "no match", path: ".", pattern: "missing"},
			{name: "invalid filter", path: ".", pattern: "alpha", filter: "["},
			{name: "invalid regex", path: ".", pattern: "[", wantErr: true},
			{name: "negative offset", path: ".", pattern: "alpha", offset: -1, wantErr: true},
		} {
			t.Run(filepath.Base(base)+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				for name, impl := range map[string]callbacks.WorktreeCallbacks{"real": real, "sandbox": cb} {
					got, err := impl.SearchCodebase(t.Context(), tt.path, tt.pattern, tt.filter, tt.offset, tt.limit)
					if (err != nil) != tt.wantErr {
						t.Fatalf("%s error = %v, want error %v", name, err, tt.wantErr)
					}
					if diff := cmp.Diff(tt.want, got); diff != "" {
						t.Errorf("%s search (-want +got):\n%s", name, diff)
					}
				}
			})
		}
		if _, err := cb.SearchCodebase(t.Context(), "../../outside", "alpha", "", 0, 0); err == nil {
			t.Error("search outside confinement root: want error")
		}
	}
}

func TestNewSandboxCallbacksRequiresRoot(t *testing.T) {
	if _, err := NewSandboxCallbacks(SandboxConfig{}); err == nil {
		t.Error("NewSandboxCallbacks with empty Root: want error, got nil")
	}
}

func TestSandboxReadOnly(t *testing.T) {
	root := filepath.Join(t.TempDir(), "files")
	writeFiles(t, root, map[string]string{
		"hello.txt":     "hello world",
		"sub/match.txt": "find ME here",
	})

	cb, err := NewSandboxCallbacks(SandboxConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	// Full read.
	rr, err := cb.ReadFile(ctx, "hello.txt", 0, -1)
	if err != nil || rr.Content != "hello world" {
		t.Errorf("ReadFile full = %q, %v; want %q", rr.Content, err, "hello world")
	}
	// Offset + limit window.
	rr, err = cb.ReadFile(ctx, "hello.txt", 6, 3)
	if err != nil || rr.Content != "wor" {
		t.Errorf("ReadFile window = %q, %v; want %q", rr.Content, err, "wor")
	}

	// ListDirectory.
	lr, err := cb.ListDirectory(ctx, "", "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(lr.Entries) != 2 {
		t.Errorf("ListDirectory root: got %d entries, want 2", len(lr.Entries))
	}

	// SearchCodebase finds the pattern and reports a Root-relative path.
	sr, err := cb.SearchCodebase(ctx, "", "ME", "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(sr.Matches) != 1 || sr.Matches[0].Path != filepath.Join("sub", "match.txt") {
		t.Errorf("SearchCodebase matches = %+v; want one match at sub/match.txt", sr.Matches)
	}

	// Read-only: write/edit callbacks are absent.
	if cb.WriteFile != nil || cb.EditFile != nil {
		t.Error("read-only sandbox should not install WriteFile/EditFile callbacks")
	}

	// Traversal is rejected.
	if _, err := cb.ReadFile(ctx, "../escape", 0, -1); err == nil {
		t.Error("ReadFile(../escape): want error, got nil")
	}
}

func TestSandboxWriteOverlay(t *testing.T) {
	root := filepath.Join(t.TempDir(), "files")
	writeFiles(t, root, map[string]string{
		"a.txt": "one two two three",
	})

	cb, err := NewSandboxCallbacks(SandboxConfig{Root: root, EnableWriteOverlay: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	// WriteFile is captured in the overlay and served by ReadFile.
	if err := cb.WriteFile(ctx, "new.txt", "fresh", 0o644); err != nil {
		t.Fatal(err)
	}
	if rr, err := cb.ReadFile(ctx, "new.txt", 0, -1); err != nil || rr.Content != "fresh" {
		t.Errorf("ReadFile(new.txt) = %q, %v; want %q", rr.Content, err, "fresh")
	}

	// EditFile single occurrence: reads through to disk for the base content.
	if _, err := cb.EditFile(ctx, "a.txt", "one", "ONE", false); err != nil {
		t.Fatalf("EditFile single: %v", err)
	}
	if rr, _ := cb.ReadFile(ctx, "a.txt", 0, -1); rr.Content != "ONE two two three" {
		t.Errorf("after single edit = %q, want %q", rr.Content, "ONE two two three")
	}

	// EditFile single must fail when the old string is not unique.
	if _, err := cb.EditFile(ctx, "a.txt", "two", "X", false); err == nil {
		t.Error("EditFile non-unique single: want error, got nil")
	}

	// replaceAll replaces every occurrence.
	res, err := cb.EditFile(ctx, "a.txt", "two", "2", true)
	if err != nil || res.Replacements != 2 {
		t.Errorf("EditFile replaceAll = %d, %v; want 2 replacements", res.Replacements, err)
	}
	if rr, _ := cb.ReadFile(ctx, "a.txt", 0, -1); rr.Content != "ONE 2 2 three" {
		t.Errorf("after replaceAll = %q, want %q", rr.Content, "ONE 2 2 three")
	}

	// SearchCodebase reads disk only — overlay writes are not searchable.
	sr, err := cb.SearchCodebase(ctx, "", "fresh", "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(sr.Matches) != 0 {
		t.Errorf("SearchCodebase should not see overlay-only content, got %+v", sr.Matches)
	}
}

func TestSandboxMutationObserver(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	var mutations []SandboxMutation
	cb, err := NewSandboxCallbacks(SandboxConfig{
		Root:               root,
		EnableWriteOverlay: true,
		OnMutation: func(m SandboxMutation) {
			mutations = append(mutations, m)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cb.WriteFile(t.Context(), "created.txt", "created", 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cb.EditFile(t.Context(), "existing.txt", "before", "after", false); err != nil {
		t.Fatal(err)
	}
	if _, err := cb.EditFile(t.Context(), "missing.txt", "before", "after", false); err == nil {
		t.Fatal("EditFile missing file: want error")
	}
	if _, err := cb.EditFile(t.Context(), "existing.txt", "absent", "after", true); err == nil {
		t.Fatal("EditFile absent match: want error")
	}
	if len(mutations) != 2 {
		t.Fatalf("got %d mutations, want 2", len(mutations))
	}
	if got := mutations[0]; got.Path != "created.txt" || got.BeforeExists || got.After != "created" {
		t.Errorf("created mutation = %+v", got)
	}
	if got := mutations[1]; got.Path != "existing.txt" || !got.BeforeExists || got.Before != "before" || got.After != "after" {
		t.Errorf("edited mutation = %+v", got)
	}
	if _, err := cb.EditFile(t.Context(), "existing.txt", "after", "final", false); err != nil {
		t.Fatal(err)
	}
	if len(mutations) != 3 || mutations[2].Before != "after" || mutations[2].After != "final" {
		t.Errorf("mutations after failed edits = %+v", mutations)
	}
}

func TestSandboxMutationObserverPreservesConcurrentOrder(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"write", "edit"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeFiles(t, root, map[string]string{"existing.txt": "A"})
			entered := make(chan struct{})
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			t.Cleanup(unblock)
			var mutations []SandboxMutation
			cb, err := NewSandboxCallbacks(SandboxConfig{
				Root:               root,
				EnableWriteOverlay: true,
				OnMutation: func(m SandboxMutation) {
					if m.After == "B" {
						close(entered)
						<-release
					}
					mutations = append(mutations, m)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			mutate := func(before, after string) error {
				if operation == "write" {
					return cb.WriteFile(t.Context(), "existing.txt", after, 0o644)
				}
				_, err := cb.EditFile(t.Context(), "existing.txt", before, after, false)
				return err
			}
			first := make(chan error, 1)
			go func() { first <- mutate("A", "B") }()
			<-entered
			started := make(chan struct{})
			second := make(chan error, 1)
			go func() {
				close(started)
				second <- mutate("B", "C")
			}()
			<-started
			select {
			case err := <-second:
				if err != nil {
					t.Fatal(err)
				}
				t.Error("second mutation completed before the first observer returned")
				unblock()
			case <-time.After(100 * time.Millisecond):
				unblock()
				if err := <-second; err != nil {
					t.Fatal(err)
				}
			}
			if err := <-first; err != nil {
				t.Fatal(err)
			}
			want := []SandboxMutation{
				{Path: "existing.txt", Before: "A", After: "B", BeforeExists: true},
				{Path: "existing.txt", Before: "B", After: "C", BeforeExists: true},
			}
			if diff := cmp.Diff(want, mutations); diff != "" {
				t.Errorf("mutations (-want +got):\n%s", diff)
			}
			read, err := cb.ReadFile(t.Context(), "existing.txt", 0, -1)
			if err != nil || read.Content != "C" {
				t.Errorf("ReadFile after concurrent mutations = %q, %v; want C", read.Content, err)
			}
		})
	}
}

// TestSandboxSymlinkAwareBase wires NewSandboxCallbacks through the *Base path
// helpers (the read/write-overlay sandbox). It exercises every callback in
// symlink-aware mode — ReadFile across a symlink, plus ListDirectory and
// SearchCodebase, whose RootFSBase/ReadDirUnderBase paths carry the
// prefix/filepath.Rel math that reports hits relative to Root, not base.
func TestSandboxSymlinkAwareBase(t *testing.T) {
	base := filepath.Join(t.TempDir(), "base")
	sibling := filepath.Join(base, "sibling")
	filesDir := filepath.Join(base, "agent", "testdata", "files")
	for _, d := range []string{sibling, filesDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sibling, "real.txt"), []byte("SIBLING"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A regular file nested under Root (not behind a symlink), so the search
	// disk-walk reaches it and we can pin the Root-relative path reporting.
	writeFiles(t, filesDir, map[string]string{"pkg/needle.txt": "look for NEEDLE here"})
	// files/link -> ../../../sibling (a directory symlink leaving Root).
	if err := os.Symlink("../../../sibling", filepath.Join(filesDir, "link")); err != nil {
		t.Fatal(err)
	}

	cb, err := NewSandboxCallbacks(SandboxConfig{Root: filesDir, SymlinkAwareBase: base})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	// ReadFile follows the symlink out of Root but within base.
	rr, err := cb.ReadFile(ctx, "link/real.txt", 0, -1)
	if err != nil || rr.Content != "SIBLING" {
		t.Errorf("ReadFile(link/real.txt) = %q, %v; want %q", rr.Content, err, "SIBLING")
	}

	// ListDirectory (base mode, via ReadDirUnderBase) lists Root's entries —
	// both the regular dir and the symlink — and the symlinked directory's
	// contents.
	lr, err := cb.ListDirectory(ctx, "", "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]struct{}{}
	for _, e := range lr.Entries {
		names[e.Name] = struct{}{}
	}
	if _, ok := names["link"]; !ok {
		t.Errorf("ListDirectory(root) = %v; want it to include the symlink %q", lr.Entries, "link")
	}
	if _, ok := names["pkg"]; !ok {
		t.Errorf("ListDirectory(root) = %v; want it to include %q", lr.Entries, "pkg")
	}
	if lr, err := cb.ListDirectory(ctx, "link", "", 0, 0); err != nil || len(lr.Entries) == 0 {
		t.Errorf("ListDirectory(link) = %v, %v; want the symlinked dir's entries", lr.Entries, err)
	}

	// SearchCodebase reports the hit relative to Root ("pkg/needle.txt"), not
	// relative to base ("agent/testdata/files/pkg/needle.txt").
	sr, err := cb.SearchCodebase(ctx, "", "NEEDLE", "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join("pkg", "needle.txt")
	if len(sr.Matches) != 1 || sr.Matches[0].Path != want {
		t.Errorf("SearchCodebase matches = %+v; want one match at %q (Root-relative)", sr.Matches, want)
	}
}
