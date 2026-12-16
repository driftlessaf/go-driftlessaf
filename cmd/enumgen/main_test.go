/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"errors"
	"go/scanner"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"chainguard.dev/driftlessaf/agents/schema/enumgen"
	"github.com/google/go-cmp/cmp"
)

func TestRun(t *testing.T) {
	// position is the part of a parse error's position that the test pins.
	type position struct {
		File string
		Line int
	}

	tests := []struct {
		name     string
		dir      string
		typeName string
		noOutput bool
		check    func(t *testing.T, err error)
	}{{
		name:     "missing -type",
		dir:      "testdata/colour",
		typeName: "",
		check: func(t *testing.T, err error) {
			got, ok := errors.AsType[*missingFlagError](err)
			if !ok {
				t.Fatalf("run: got error %v, want a *missingFlagError", err)
			}
			if diff := cmp.Diff(&missingFlagError{Flag: "type"}, got); diff != "" {
				t.Errorf("missingFlagError (-want +got):\n%s", diff)
			}
		},
	}, {
		name:     "missing -output",
		dir:      "testdata/colour",
		typeName: "Colour",
		noOutput: true,
		check: func(t *testing.T, err error) {
			got, ok := errors.AsType[*missingFlagError](err)
			if !ok {
				t.Fatalf("run: got error %v, want a *missingFlagError", err)
			}
			if diff := cmp.Diff(&missingFlagError{Flag: "output"}, got); diff != "" {
				t.Errorf("missingFlagError (-want +got):\n%s", diff)
			}
		},
	}, {
		name:     "unknown type",
		dir:      "testdata/colour",
		typeName: "Missing",
		check: func(t *testing.T, err error) {
			got, ok := errors.AsType[*enumgen.NoConstantsError](err)
			if !ok {
				t.Fatalf("run: got error %v, want a *enumgen.NoConstantsError", err)
			}
			if diff := cmp.Diff(&enumgen.NoConstantsError{Type: "Missing", Dir: "testdata/colour"}, got); diff != "" {
				t.Errorf("NoConstantsError (-want +got):\n%s", diff)
			}
		},
	}, {
		name:     "unreadable package",
		dir:      "testdata/broken",
		typeName: "Mode",
		check: func(t *testing.T, err error) {
			got, ok := errors.AsType[scanner.ErrorList](err)
			if !ok || len(got) == 0 {
				t.Fatalf("run: got error %v, want a scanner.ErrorList", err)
			}
			gotPos := position{File: filepath.Base(got[0].Pos.Filename), Line: got[0].Pos.Line}
			if diff := cmp.Diff(position{File: "broken.go", Line: 6}, gotPos); diff != "" {
				t.Errorf("parse error position (-want +got):\n%s", diff)
			}
		},
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "schema.go")
			flagOutput := output
			if tc.noOutput {
				flagOutput = ""
			}

			tc.check(t, run(tc.dir, tc.typeName, flagOutput))

			if _, err := os.Stat(output); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("output file: got stat error %v, want none written", err)
			}
		})
	}
}

// writtenFile is what the test observes of a file that run wrote.
type writtenFile struct {
	Contents string
	Mode     fs.FileMode
}

// TestRunWritesGeneratedFile checks the generated source and that the file
// gets the same mode as any other new file under the test's umask.
func TestRunWritesGeneratedFile(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "colour_schema.go")
	if err := run("testdata/colour", "Colour", output); err != nil {
		t.Fatalf("run: %v", err)
	}

	src, err := enumgen.Generate("testdata/colour", "Colour")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	want := writtenFile{Contents: string(src), Mode: createdMode(t, dir)}

	contents, err := os.ReadFile(output)
	if err != nil {
		t.Fatalf("reading output: %v", err)
	}
	info, err := os.Stat(output)
	if err != nil {
		t.Fatalf("stat output: %v", err)
	}
	got := writtenFile{Contents: string(contents), Mode: info.Mode().Perm()}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("output file (-want +got):\n%s", diff)
	}
}

// createdMode returns the permissions that os.Create gives a new file in dir.
func createdMode(t *testing.T, dir string) fs.FileMode {
	t.Helper()

	f, err := os.Create(filepath.Join(dir, "reference"))
	if err != nil {
		t.Fatalf("creating the reference file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("closing the reference file: %v", err)
	}

	info, err := os.Stat(f.Name())
	if err != nil {
		t.Fatalf("stat the reference file: %v", err)
	}
	return info.Mode().Perm()
}
