/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func TestLoadWorktreeDataset(t *testing.T) {
	dir := t.TempDir()
	// Two case directories (each with a golden file) and two non-cases that
	// must be skipped: a plain file, and a directory without a golden.
	for _, name := range []string{"case-a", "case-b"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "golden.yaml"), []byte("v: "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "not-a-case"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "loose.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	type golden struct {
		V string `yaml:"v"`
	}
	ds, err := LoadWorktreeDataset(WorktreeDatasetConfig[string, golden]{
		Dir: dir,
		ParseCase: func(name, caseDir string) (*string, *golden, error) {
			data, err := os.ReadFile(filepath.Join(caseDir, "golden.yaml"))
			if err != nil {
				return nil, nil, nil // skip non-cases
			}
			g := golden{V: string(data)}
			n := name
			return &n, &g, nil
		},
	})
	if err != nil {
		t.Fatalf("LoadWorktreeDataset: %v", err)
	}

	if len(ds.Cases) != 2 {
		t.Fatalf("got %d cases, want 2 (non-cases must be skipped)", len(ds.Cases))
	}
	names := []string{ds.Cases[0].Name, ds.Cases[1].Name}
	sort.Strings(names)
	if names[0] != "case-a" || names[1] != "case-b" {
		t.Errorf("case names = %v, want [case-a case-b]", names)
	}

	// Distinct Input pointers (TraceStore keys must not collide).
	if ds.Cases[0].Input == ds.Cases[1].Input {
		t.Error("cases share an Input pointer; TraceStore lookups would collide")
	}

	// Root registry round-trips and is empty before any SetRoot.
	if got := ds.Root("case-a"); got != "" {
		t.Errorf("Root before SetRoot = %q, want empty", got)
	}
	ds.SetRoot("case-a", "/tmp/wt-a")
	if got := ds.Root("case-a"); got != "/tmp/wt-a" {
		t.Errorf("Root after SetRoot = %q, want /tmp/wt-a", got)
	}
}

func TestLoadWorktreeDatasetMissingDir(t *testing.T) {
	_, err := LoadWorktreeDataset(WorktreeDatasetConfig[string, struct{}]{
		Dir:       filepath.Join(t.TempDir(), "does-not-exist"),
		ParseCase: func(string, string) (*string, *struct{}, error) { return nil, nil, nil },
	})
	if err == nil {
		t.Error("LoadWorktreeDataset on missing dir: want error, got nil")
	}
}

// CaseIdentity gives the same digest for the same parts, and a different
// digest when a part changes, when a part is added, or when bytes move from
// one part to the next.
func TestCaseIdentity(t *testing.T) {
	t.Parallel()

	base := CaseIdentity([]byte("case"), []byte("input"), []byte("golden"))
	if got := CaseIdentity([]byte("case"), []byte("input"), []byte("golden")); got != base {
		t.Errorf("same parts: got = %q, want = %q", got, base)
	}

	variants := map[string]string{
		"input changed":   CaseIdentity([]byte("case"), []byte("input2"), []byte("golden")),
		"golden missing":  CaseIdentity([]byte("case"), []byte("input")),
		"golden empty":    CaseIdentity([]byte("case"), []byte("input"), []byte("")),
		"boundary moved":  CaseIdentity([]byte("case"), []byte("inputg"), []byte("olden")),
		"parts reordered": CaseIdentity([]byte("case"), []byte("golden"), []byte("input")),
	}
	seen := map[string]string{base: "base"}
	for name, got := range variants {
		if other, ok := seen[got]; ok {
			t.Errorf("%s has the same identity as %s: %q", name, other, got)
		}
		seen[got] = name
	}
}
