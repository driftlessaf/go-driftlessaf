/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package prpolicy

import (
	"slices"
	"testing"
)

func TestMergeDeniedPaths(t *testing.T) {
	floor := []string{"docs/", "CODEOWNERS"}
	configured := []string{"docs/", "team/protected/", "team/protected/"}
	paths := MergeDeniedPaths(floor, configured)
	if got := slices.Index(paths, "team/protected/"); got < 0 || got != len(paths)-1 {
		t.Fatalf("configured path index = %d, want last entry", got)
	}
	if got := len(paths); got != len(floor)+1 {
		t.Errorf("path count = %d, want %d", got, len(floor)+1)
	}
	paths[0] = "mutated/"
	if slices.Contains(floor, "mutated/") || configured[0] != "docs/" {
		t.Fatal("result aliases the shared floor or caller configuration")
	}
}

func TestFirstDeniedPath(t *testing.T) {
	for _, tc := range []struct {
		name  string
		file  ChangedFile
		entry string
		want  bool
	}{
		{name: "directory prefix", file: ChangedFile{Path: "library/policy/paths.go"}, entry: "library/", want: true},
		{name: "protect old path on rename", file: ChangedFile{Path: "ordinary.go", PreviousPath: "docs/protected.md"}, entry: "docs/", want: true},
		{name: "protect new path on rename", file: ChangedFile{Path: "docs/protected.md", PreviousPath: "ordinary.go"}, entry: "docs/", want: true},
		{name: "directory boundary", file: ChangedFile{Path: "docs-archive/old.md"}, entry: "docs/"},
		{name: "nested ownership filename", file: ChangedFile{Path: "some/team/CODEOWNERS"}, entry: "CODEOWNERS", want: true},
		{name: "module path is exact", file: ChangedFile{Path: "another/go.mod"}, entry: "tools/go.mod"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, got := FirstDeniedPath([]ChangedFile{tc.file}, []string{tc.entry})
			if got != tc.want {
				t.Errorf("FirstDeniedPath() found = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeniedEntryMatches(t *testing.T) {
	tests := []struct {
		name  string
		path  string
		entry string
		want  bool
	}{{
		name: "prefix entry matches under the directory",
		path: ".github/workflows/build.yaml", entry: ".github/", want: true,
	}, {
		name: "prefix entry does not match a sibling",
		path: "app/service/main.go", entry: ".github/", want: false,
	}, {
		// Module-file entries match exactly, rather than every go.mod in the tree.
		name: "exact entry matches the configured module file",
		path: "tools/go.mod", entry: "tools/go.mod", want: true,
	}, {
		name: "exact entry does not match another module's go.mod",
		path: "app/service/go.mod", entry: "tools/go.mod", want: false,
	}, {
		// A prefix entry must not match a path that merely starts with the
		// same characters outside the directory boundary.
		name: "prefix entry does not match a lookalike directory",
		path: "docs-archive/old.md", entry: "docs/", want: false,
	}, {
		name: "basename entry matches at the root",
		path: "CODEOWNERS", entry: "CODEOWNERS", want: true,
	}, {
		name: "basename entry matches deep in the tree",
		path: "app/service/CODEOWNERS", entry: "CODEOWNERS", want: true,
	}, {
		name: "basename entry does not match a superstring",
		path: "app/service/CODEOWNERS.bak", entry: "CODEOWNERS", want: false,
	}, {
		name: "exact entry matches only that path",
		path: "config/service/main.yaml", entry: "config/service/main.yaml", want: true,
	}, {
		name: "exact entry does not match a sibling",
		path: "config/service/other.yaml", entry: "config/service/main.yaml", want: false,
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchesDeniedPath(tt.path, tt.entry); got != tt.want {
				t.Errorf("matchesDeniedPath(%q, %q): got = %v, want = %v", tt.path, tt.entry, got, tt.want)
			}
		})
	}
}
