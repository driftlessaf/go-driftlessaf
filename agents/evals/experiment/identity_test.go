/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment_test

import (
	"io/fs"
	"maps"
	"strings"
	"testing"
	"testing/fstest"

	"chainguard.dev/driftlessaf/agents/evals/experiment"
)

// fixtureFS is one case's fixtures plus an unrelated file the case does not
// read.
func fixtureFS() fstest.MapFS {
	return fstest.MapFS{
		"case.input.yaml":       {Data: []byte("input: a\n")},
		"case.golden.yaml":      {Data: []byte("golden: b\n")},
		"files/case/main.go":    {Data: []byte("package main\n")},
		"files/case/lib/lib.go": {Data: []byte("package lib\n")},
		"files/case/link":       {Data: []byte("main.go"), Mode: fs.ModeSymlink},
		"files/other/x.go":      {Data: []byte("package other\n")},
	}
}

var casePaths = []string{"case.input.yaml", "case.golden.yaml", "files/case"}

func TestFixtureIdentityTracksEveryNamedFile(t *testing.T) {
	base, err := experiment.FixtureIdentity(fixtureFS(), casePaths...)
	if err != nil {
		t.Fatalf("FixtureIdentity: unexpected error %v", err)
	}

	for _, tt := range []struct {
		name string
		edit func(fstest.MapFS)
		// wantSame is true when the edit is outside the named paths.
		wantSame bool
	}{
		{
			name:     "no edit",
			edit:     func(fstest.MapFS) {},
			wantSame: true,
		},
		{
			name:     "file outside the named paths changes",
			edit:     func(m fstest.MapFS) { m["files/other/x.go"] = &fstest.MapFile{Data: []byte("package changed\n")} },
			wantSame: true,
		},
		{
			name: "named file content changes",
			edit: func(m fstest.MapFS) { m["case.golden.yaml"] = &fstest.MapFile{Data: []byte("golden: c\n")} },
		},
		{
			name: "file inside a named directory changes",
			edit: func(m fstest.MapFS) { m["files/case/lib/lib.go"] = &fstest.MapFile{Data: []byte("package lib2\n")} },
		},
		{
			name: "file added to a named directory",
			edit: func(m fstest.MapFS) { m["files/case/extra.go"] = &fstest.MapFile{Data: []byte("package main\n")} },
		},
		{
			name: "file removed from a named directory",
			edit: func(m fstest.MapFS) { delete(m, "files/case/lib/lib.go") },
		},
		{
			name: "file renamed with the same content",
			edit: func(m fstest.MapFS) {
				m["files/case/renamed.go"] = m["files/case/main.go"]
				delete(m, "files/case/main.go")
			},
		},
		{
			name: "symbolic link retargeted",
			edit: func(m fstest.MapFS) {
				m["files/case/link"] = &fstest.MapFile{Data: []byte("lib/lib.go"), Mode: fs.ModeSymlink}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := maps.Clone(fixtureFS())
			tt.edit(m)

			got, err := experiment.FixtureIdentity(m, casePaths...)
			if err != nil {
				t.Fatalf("FixtureIdentity: unexpected error %v", err)
			}
			if same := got == base; same != tt.wantSame {
				t.Errorf("identity unchanged: got = %t, want = %t (base %s, got %s)", same, tt.wantSame, base, got)
			}
		})
	}
}

func TestFixtureIdentityErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		paths   []string
		wantErr string
	}{
		{name: "no paths", paths: nil, wantErr: "no fixture paths"},
		{name: "missing file", paths: []string{"case.input.yaml", "missing.yaml"}, wantErr: `"missing.yaml"`},
		{name: "path leaving the file system", paths: []string{"../case.input.yaml"}, wantErr: `"../case.input.yaml"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := experiment.FixtureIdentity(fixtureFS(), tt.paths...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("FixtureIdentity error: got = %v, want it to contain %q", err, tt.wantErr)
			}
			if got != "" {
				t.Errorf("FixtureIdentity identity on error: got = %q, want empty", got)
			}
		})
	}
}

func TestFixtureIdentityPathOrderMatters(t *testing.T) {
	// The caller fixes the order: the same files in another order are another
	// identity, so a suite must list its paths the same way every run.
	a, err := experiment.FixtureIdentity(fixtureFS(), "case.input.yaml", "case.golden.yaml")
	if err != nil {
		t.Fatalf("FixtureIdentity: unexpected error %v", err)
	}
	b, err := experiment.FixtureIdentity(fixtureFS(), "case.golden.yaml", "case.input.yaml")
	if err != nil {
		t.Fatalf("FixtureIdentity: unexpected error %v", err)
	}
	if a == b {
		t.Errorf("identities for reordered paths: got equal %s, want different", a)
	}
}

func TestIdentifyCases(t *testing.T) {
	fsys := fstest.MapFS{
		"alpha.golden.yaml": {Data: []byte("summary: alpha\n")},
		"files/alpha/a.go":  {Data: []byte("package alpha\n")},
		"beta.golden.yaml":  {Data: []byte("summary: beta\n")},
		"files/beta/b.go":   {Data: []byte("package beta\n")},
		"gamma.golden.yaml": {Data: []byte("summary: gamma\n")},
	}
	paths := func(name string) []string {
		return []string{name + ".golden.yaml", "files/" + name}
	}
	newCases := func(names ...string) []experiment.Case[*string, string] {
		cases := make([]experiment.Case[*string, string], 0, len(names))
		for _, n := range names {
			cases = append(cases, experiment.Case[*string, string]{Name: n, Input: new(n)})
		}
		return cases
	}

	t.Run("every case gets its own identity", func(t *testing.T) {
		cases := newCases("alpha", "beta")
		if err := experiment.IdentifyCases(fsys, cases, paths); err != nil {
			t.Fatalf("IdentifyCases: unexpected error %v", err)
		}
		for _, c := range cases {
			want, err := experiment.FixtureIdentity(fsys, paths(c.Name)...)
			if err != nil {
				t.Fatalf("FixtureIdentity(%q): unexpected error %v", c.Name, err)
			}
			if c.Identity != want {
				t.Errorf("case %q identity: got = %q, want = %q", c.Name, c.Identity, want)
			}
		}
		if cases[0].Identity == cases[1].Identity {
			t.Errorf("identities: got equal %q for different fixtures, want different", cases[0].Identity)
		}
	})

	t.Run("a case missing a fixture fails", func(t *testing.T) {
		// gamma has no files/gamma head.
		cases := newCases("alpha", "gamma", "beta")
		err := experiment.IdentifyCases(fsys, cases, paths)
		if err == nil || !strings.Contains(err.Error(), `"gamma"`) {
			t.Fatalf("IdentifyCases error: got = %v, want it to name case %q", err, "gamma")
		}
		if cases[1].Identity != "" || cases[2].Identity != "" {
			t.Errorf("identities after the failing case: got %q and %q, want both empty", cases[1].Identity, cases[2].Identity)
		}
	})
}
