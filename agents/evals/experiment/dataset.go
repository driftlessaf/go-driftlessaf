/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package experiment

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"sigs.k8s.io/yaml"
)

// LoadOpts configures [LoadYAMLDataset].
type LoadOpts struct {
	// InputSuffix is the trailing portion of input filenames (e.g.
	// ".changes.yaml"). Empty means use the default ".changes.yaml".
	InputSuffix string

	// GoldenSuffix is the trailing portion of golden filenames (e.g.
	// ".golden.yaml"). Empty means use the default ".golden.yaml". Cases
	// without a matching golden file are loaded with a nil Expected pointer.
	GoldenSuffix string
}

// LoadYAMLDataset reads <stem><InputSuffix> + optional <stem><GoldenSuffix>
// pairs from dir and returns typed pointer-keyed [Case] values. The cases
// have:
//
//   - Name     = the stem (the filename without InputSuffix)
//   - Input    = pointer to the unmarshalled InputSuffix file
//   - Expected = pointer to the unmarshalled GoldenSuffix file, or nil
//   - Metadata = {"name": stem}
//
// The cases have no Identity, because the loader cannot see every file a
// suite's Task reads. A suite that can identify its fixtures sets Identity
// itself.
//
// Pointer keys matter: the Input pointer is the key for [TraceStore] lookups,
// so the same Case must not be cloned between Task and Scorer invocations.
func LoadYAMLDataset[I, O any](dir string, opts LoadOpts) ([]Case[*I, *O], error) {
	if opts.InputSuffix == "" {
		opts.InputSuffix = ".changes.yaml"
	}
	if opts.GoldenSuffix == "" {
		opts.GoldenSuffix = ".golden.yaml"
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading testdata dir %q: %w", dir, err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("opening testdata dir %q: %w", dir, err)
	}
	defer root.Close()

	cases := make([]Case[*I, *O], 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, opts.InputSuffix) {
			continue
		}

		stem := strings.TrimSuffix(name, opts.InputSuffix)

		inputData, err := root.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("reading %q: %w", name, err)
		}

		var input I
		if err := yaml.Unmarshal(inputData, &input); err != nil {
			return nil, fmt.Errorf("parsing %q: %w", name, err)
		}

		c := Case[*I, *O]{
			Name:     stem,
			Input:    &input,
			Metadata: map[string]any{"name": stem},
		}

		goldenData, err := root.ReadFile(stem + opts.GoldenSuffix)
		if err == nil {
			var golden O
			if err := yaml.Unmarshal(goldenData, &golden); err != nil {
				return nil, fmt.Errorf("parsing %q: %w", stem+opts.GoldenSuffix, err)
			}
			c.Expected = &golden
		}

		cases = append(cases, c)
	}

	return cases, nil
}

// LoadGoldenOnlyDataset reads <stem><GoldenSuffix> files from dir (no input
// counterpart) and returns Cases keyed by the golden — useful for reviewer-
// style agents whose input is just the stem (a path under testdata/files/).
//
// The returned cases have Input == nil; callers typically swap it for a
// request value built from the case Name before invoking the Task.
func LoadGoldenOnlyDataset[O any](dir string, goldenSuffix string) ([]Case[*string, *O], error) {
	if goldenSuffix == "" {
		goldenSuffix = ".golden.yaml"
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading testdata dir %q: %w", dir, err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("opening testdata dir %q: %w", dir, err)
	}
	defer root.Close()

	cases := make([]Case[*string, *O], 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, goldenSuffix) {
			continue
		}

		stem := strings.TrimSuffix(name, goldenSuffix)

		goldenData, err := root.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("reading %q: %w", name, err)
		}

		var golden O
		if err := yaml.Unmarshal(goldenData, &golden); err != nil {
			return nil, fmt.Errorf("parsing %q: %w", name, err)
		}

		stemCopy := stem
		cases = append(cases, Case[*string, *O]{
			Name:     stem,
			Input:    &stemCopy,
			Expected: &golden,
			Metadata: map[string]any{"name": stem},
		})
	}

	return cases, nil
}

// WorktreeDatasetConfig configures [LoadWorktreeDataset].
type WorktreeDatasetConfig[I, O any] struct {
	// Dir is the testdata root. Each immediate subdirectory that ParseCase
	// accepts becomes one case.
	Dir string

	// ParseCase parses a single case directory into its typed Input and
	// Expected. name is the directory's base name; caseDir is its full path.
	// Agent-specific fixture parsing (issue.yaml, golden.yaml, want/, …) lives
	// here. Returning (nil, nil, nil) skips the directory — it is not a case.
	ParseCase func(name, caseDir string) (input *I, expected *O, err error)
}

// WorktreeDataset is the result of [LoadWorktreeDataset]: the typed cases plus a
// concurrency-safe registry mapping each case name to the live worktree root the
// agent edited. Worktree-style agents init a fresh git worktree per case inside
// the Task and record its root with [WorktreeDataset.SetRoot]; a
// judge-file-content scorer reads the agent's writes back with
// [WorktreeDataset.Root] after the run.
type WorktreeDataset[I, O any] struct {
	// Cases are the loaded cases, one per accepted directory.
	Cases []Case[*I, *O]

	mu    sync.Mutex
	roots map[string]string
}

// SetRoot records the live worktree root for the named case.
func (d *WorktreeDataset[I, O]) SetRoot(name, root string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.roots[name] = root
}

// Root returns the worktree root recorded for the named case, or "" if none was
// recorded (the case has not run yet, or did not init a worktree).
func (d *WorktreeDataset[I, O]) Root(name string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.roots[name]
}

// LoadWorktreeDataset walks cfg.Dir, treating each immediate subdirectory that
// cfg.ParseCase accepts as one case, and returns the cases plus a worktree-root
// registry. The framework owns the directory walk and root tracking; ParseCase
// owns the agent-specific fixture parsing. The Input pointer ParseCase returns
// is the [TraceStore] key — it must not be cloned between Task and Scorer.
func LoadWorktreeDataset[I, O any](cfg WorktreeDatasetConfig[I, O]) (*WorktreeDataset[I, O], error) {
	entries, err := os.ReadDir(cfg.Dir)
	if err != nil {
		return nil, fmt.Errorf("reading testdata dir %q: %w", cfg.Dir, err)
	}

	ds := &WorktreeDataset[I, O]{
		Cases: make([]Case[*I, *O], 0, len(entries)),
		roots: make(map[string]string),
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		input, expected, err := cfg.ParseCase(name, filepath.Join(cfg.Dir, name))
		if err != nil {
			return nil, fmt.Errorf("parse case %q: %w", name, err)
		}
		if input == nil && expected == nil {
			// Not a case directory (e.g. no golden file).
			continue
		}
		ds.Cases = append(ds.Cases, Case[*I, *O]{
			Name:     name,
			Input:    input,
			Expected: expected,
			Metadata: map[string]any{"name": name},
		})
	}

	return ds, nil
}
