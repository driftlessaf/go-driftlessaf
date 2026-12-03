/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package promptbuildertest

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"chainguard.dev/driftlessaf/agents/model"
	"chainguard.dev/driftlessaf/agents/promptbuilder"
)

// goldenRoot is fixed, rather than chosen by the caller, so that one
// codeowners entry per agent can gate every resolved-prompt golden.
const goldenRoot = "testdata/resolved-prompts"

// variantsFile lists each served model's Variant beside its golden. Goldens
// hold only the built prompt, so they stay comparable to the bytes a prompt
// built before it adopted overlays.
const variantsFile = "VARIANTS"

// Golden writes, when update is true, or else compares the built system
// prompt of each served model with testdata/resolved-prompts/<name>/<id>.md,
// where id is the model's canonical id. It also writes or compares a VARIANTS
// file there, with one "<id> <variant>" line per model.
//
// The prompt is built with no request bindings, twice per model, and the
// test fails if the two builds differ. An untrusted-content fence draws a
// fresh nonce on every build, so a fence in a system prompt always fails.
// Goldens hold the built bytes exactly.
func Golden(t *testing.T, name string, p promptbuilder.Resolver, servedModels []string, update bool) {
	t.Helper()
	golden(t, name, p, nil, servedModels, update)
}

// RequestGolden is Golden for a request prompt: req binds the resolved
// prompt's placeholders before each build.
//
// Each build replaces the nonce in every untrusted-content fence marker,
// wherever it sits in a line, with the fixed token NONCE, and the test fails
// if the two builds still differ. Goldens hold the normalized bytes.
func RequestGolden(t *testing.T, name string, p promptbuilder.Resolver, req promptbuilder.Bindable, servedModels []string, update bool) {
	t.Helper()
	requestGolden(t, name, p, req, servedModels, update)
}

// NoDeadOverlays fails for each overlay of p that wins its slot for none of
// servedModels, including one that more specific overlays shadow on every
// served model.
func NoDeadOverlays(t *testing.T, p *promptbuilder.ByModel, servedModels []string) {
	t.Helper()
	noDeadOverlays(t, p, servedModels)
}

// SafetyLines fails when any of lines is not a whole line of a served model's
// built prompt. req binds the resolved prompt's placeholders before the build;
// pass nil for a system prompt.
func SafetyLines(t *testing.T, p promptbuilder.Resolver, req promptbuilder.Bindable, servedModels []string, lines ...string) {
	t.Helper()
	safetyLines(t, p, req, servedModels, lines...)
}

// The exported helpers take *testing.T, as callers have it; these take
// testing.TB so that tests can observe failures through a fake.

func requestGolden(tb testing.TB, name string, p promptbuilder.Resolver, req promptbuilder.Bindable, servedModels []string, update bool) {
	tb.Helper()
	if req == nil {
		tb.Fatalf("RequestGolden %q: req is nil; use Golden for a system prompt", name)
	}
	golden(tb, name, p, req, servedModels, update)
}

// golden builds system prompts when req is nil, and request prompts otherwise.
func golden(tb testing.TB, name string, p promptbuilder.Resolver, req promptbuilder.Bindable, servedModels []string, update bool) {
	tb.Helper()
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		tb.Fatalf("golden name %q must be one path element; goldens live under %s/<name>/", name, goldenRoot)
	}
	if err := checkServedModels(servedModels); err != nil {
		tb.Fatalf("golden %q: %v", name, err)
	}
	dir := filepath.Join(goldenRoot, name)

	want := make(map[string]string, len(servedModels)+1)
	variants := make([]string, 0, len(servedModels))
	for _, m := range servedModels {
		id := model.CanonicalID(m)
		built, v, err := buildTwice(p, req, m)
		if err != nil {
			tb.Fatalf("golden %q, model %q: %v", name, m, err)
		}
		want[id+".md"] = built
		variants = append(variants, strings.TrimSpace(id+" "+string(v)))
	}
	slices.Sort(variants)
	want[variantsFile] = strings.Join(variants, "\n") + "\n"

	if update {
		// Rewrite the whole directory, so a golden for a model no longer
		// served does not outlive it.
		if err := os.RemoveAll(dir); err != nil {
			tb.Fatalf("removing %s: %v", dir, err)
		}
		for file, content := range want {
			path := filepath.Join(dir, filepath.FromSlash(file))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				tb.Fatalf("creating %s: %v", filepath.Dir(path), err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				tb.Fatalf("writing %s: %v", path, err)
			}
		}
		return
	}

	for _, file := range slices.Sorted(maps.Keys(want)) {
		path := filepath.Join(dir, filepath.FromSlash(file))
		got, err := os.ReadFile(path)
		if err != nil {
			tb.Errorf("reading %s: %v; rerun the test with -update to write it", path, err)
			continue
		}
		if diff := cmp.Diff(want[file], string(got)); diff != "" {
			tb.Errorf("%s is stale; rerun the test with -update and review the diff (-resolved, +golden):\n%s", path, diff)
		}
	}
	extra, err := extraFiles(dir, want)
	if err != nil {
		tb.Fatalf("listing %s: %v", dir, err)
	}
	for _, file := range extra {
		tb.Errorf("%s matches no served model; rerun the test with -update to remove it", filepath.Join(dir, file))
	}
}

// checkServedModels checks that servedModels is non-empty and that each id has
// its own canonical id, which names its golden.
func checkServedModels(servedModels []string) error {
	if len(servedModels) == 0 {
		return errors.New("no served models")
	}
	spelling := make(map[string]string, len(servedModels))
	for _, m := range servedModels {
		id := model.CanonicalID(m)
		if id == "" || !filepath.IsLocal(filepath.FromSlash(id+".md")) {
			return fmt.Errorf("served model %q has canonical id %q, which cannot name a golden file", m, id)
		}
		if prev, dup := spelling[id]; dup {
			return fmt.Errorf("served models %q and %q share the canonical id %q; list each model once", prev, m, id)
		}
		spelling[id] = m
	}
	return nil
}

// buildTwice resolves, binds and builds the prompt for logicalModel twice,
// and returns the build if the two agree. With a request, each build has its
// fence nonces normalized before the comparison.
func buildTwice(p promptbuilder.Resolver, req promptbuilder.Bindable, logicalModel string) (string, promptbuilder.Variant, error) {
	first, v, err := build(p, req, logicalModel)
	if err != nil {
		return "", "", err
	}
	second, _, err := build(p, req, logicalModel)
	if err != nil {
		return "", "", err
	}
	if req != nil {
		first, second = promptbuilder.NormalizeFenceNonces(first), promptbuilder.NormalizeFenceNonces(second)
	}
	if first != second {
		reason := "a system prompt must build the same bytes every time; an untrusted-content fence, whose nonce changes per build, belongs in the request prompt"
		if req != nil {
			reason = "the request prompt differs by more than its fence nonces"
		}
		return "", "", fmt.Errorf("two builds differ: %s (-first, +second):\n%s", reason, cmp.Diff(first, second))
	}
	return first, v, nil
}

func build(p promptbuilder.Resolver, req promptbuilder.Bindable, logicalModel string) (string, promptbuilder.Variant, error) {
	resolved, v, err := p.Resolve(logicalModel)
	if err != nil {
		return "", "", fmt.Errorf("resolving: %w", err)
	}
	if req != nil {
		if resolved, err = req.Bind(resolved); err != nil {
			return "", "", fmt.Errorf("binding the request: %w", err)
		}
	}
	built, err := resolved.Build()
	if err != nil {
		return "", "", fmt.Errorf("building: %w", err)
	}
	return built, v, nil
}

// extraFiles returns the files under dir, as slash-separated paths relative
// to it, that want does not name. A missing dir has none.
func extraFiles(dir string, want map[string]string) ([]string, error) {
	var extra []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == dir {
			return fs.SkipAll
		}
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if _, ok := want[filepath.ToSlash(rel)]; !ok {
			extra = append(extra, filepath.ToSlash(rel))
		}
		return nil
	})
	return extra, err
}

func noDeadOverlays(tb testing.TB, p *promptbuilder.ByModel, servedModels []string) {
	tb.Helper()
	if p == nil {
		tb.Fatalf("NoDeadOverlays: p is nil")
	}
	if len(servedModels) == 0 {
		tb.Fatalf("NoDeadOverlays: no served models")
	}
	won := map[string]struct{}{}
	for _, m := range servedModels {
		_, v, err := p.Resolve(m)
		if err != nil {
			tb.Fatalf("resolving %q: %v", m, err)
		}
		// Slot names are identifiers, so the split is exact unless a selector
		// value contains ";", which no model id does.
		for pair := range strings.SplitSeq(string(v), ";") {
			won[pair] = struct{}{}
		}
	}
	for _, k := range p.Overlays() {
		if _, ok := won[k.Slot+"="+k.Selector.String()]; !ok {
			tb.Errorf("the overlay for slot %q at %s wins for none of the served models %q", k.Slot, k.Selector, servedModels)
		}
	}
}

func safetyLines(tb testing.TB, p promptbuilder.Resolver, req promptbuilder.Bindable, servedModels []string, lines ...string) {
	tb.Helper()
	if len(lines) == 0 {
		tb.Fatalf("SafetyLines: no lines declared")
	}
	for _, line := range lines {
		if line == "" || strings.ContainsAny(line, "\r\n") {
			tb.Fatalf("SafetyLines: %q is not one non-empty line", line)
		}
	}
	if len(servedModels) == 0 {
		tb.Fatalf("SafetyLines: no served models")
	}
	for _, m := range servedModels {
		built, v, err := build(p, req, m)
		if err != nil {
			tb.Fatalf("model %q: %v", m, err)
		}
		have := make(map[string]struct{})
		for l := range strings.SplitSeq(built, "\n") {
			have[l] = struct{}{}
		}
		for _, line := range lines {
			if _, ok := have[line]; !ok {
				tb.Errorf("model %q (variant %q): safety line %q is missing from the built prompt", m, v, line)
			}
		}
	}
}
