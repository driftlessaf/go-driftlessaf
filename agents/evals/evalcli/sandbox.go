/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package evalcli

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
)

// SandboxConfig configures [NewSandboxCallbacks], the shared builder for the
// in-memory [callbacks.WorktreeCallbacks] an eval CLI backs its agent's file
// tools with. One builder covers both a read-only sandbox and a
// read/write-overlay sandbox.
type SandboxConfig struct {
	// Root is the directory model-supplied paths are resolved against
	// (typically <testdata>/files). Required.
	Root string

	// SymlinkAwareBase, when set, roots os.OpenRoot at this wider ancestor
	// directory so symlinks inside Root whose targets resolve within the base
	// (but outside Root) are followed. Model-supplied paths are still confined
	// to the base. Empty confines reads strictly to Root.
	SymlinkAwareBase string

	// EnableWriteOverlay, when true, adds WriteFile/EditFile callbacks that
	// capture writes in an in-memory overlay; ReadFile then serves overlaid
	// content before falling back to disk. SearchCodebase always reads disk.
	EnableWriteOverlay bool

	// OnMutation observes each successful overlay write with the content it
	// replaced. Eval harnesses use this to inspect the complete final diff,
	// including files created outside their expected-change list.
	// Observers run in mutation order while holding the overlay lock and must
	// not call back into the sandbox.
	OnMutation func(SandboxMutation)
}

// SandboxMutation describes one successful write to the in-memory overlay.
type SandboxMutation struct {
	Path         string
	Before       string
	After        string
	BeforeExists bool
}

// NewSandboxCallbacks builds the [callbacks.WorktreeCallbacks] described by cfg.
// Reads, directory listings, and searches are confined to the sandbox via
// [os.OpenRoot] (see the package's ReadFileUnder* helpers), rejecting any
// model-supplied path that escapes through ".." or a symlink leaving the root.
func NewSandboxCallbacks(cfg SandboxConfig) (callbacks.WorktreeCallbacks, error) {
	if cfg.Root == "" {
		return callbacks.WorktreeCallbacks{}, fmt.Errorf("sandbox: Root is required")
	}

	// readDisk / readDir honour the symlink-aware base when configured.
	readDisk := func(path string) ([]byte, error) {
		if cfg.SymlinkAwareBase != "" {
			return ReadFileUnderBase(cfg.SymlinkAwareBase, cfg.Root, path)
		}
		return ReadFileUnder(cfg.Root, path)
	}
	readDir := func(path string) ([]fs.DirEntry, error) {
		if cfg.SymlinkAwareBase != "" {
			return ReadDirUnderBase(cfg.SymlinkAwareBase, cfg.Root, path)
		}
		return ReadDirUnder(cfg.Root, path)
	}

	var (
		mu      sync.Mutex
		overlay map[string]string // nil unless EnableWriteOverlay
	)
	if cfg.EnableWriteOverlay {
		overlay = make(map[string]string)
	}
	readOverlay := func(path string) (string, bool) {
		if overlay == nil {
			return "", false
		}
		mu.Lock()
		defer mu.Unlock()
		c, ok := overlay[path]
		return c, ok
	}

	cb := callbacks.WorktreeCallbacks{
		ReadFile: func(_ context.Context, path string, offset int64, limit int) (callbacks.ReadResult, error) {
			if content, ok := readOverlay(path); ok {
				return sliceRead(content, offset, limit), nil
			}
			content, err := readDisk(path)
			if err != nil {
				return callbacks.ReadResult{}, fmt.Errorf("read file %q: %w", path, err)
			}
			return sliceRead(string(content), offset, limit), nil
		},
		ListDirectory: func(_ context.Context, path, _ string, _, _ int) (callbacks.ListResult, error) {
			entries, err := readDir(path)
			if err != nil {
				return callbacks.ListResult{}, fmt.Errorf("list directory %q: %w", path, err)
			}
			result := make([]callbacks.DirEntry, 0, len(entries))
			for _, e := range entries {
				info, err := e.Info()
				if err != nil {
					continue
				}
				entryType := "file"
				if e.IsDir() {
					entryType = "directory"
				}
				result = append(result, callbacks.DirEntry{Name: e.Name(), Size: info.Size(), Mode: info.Mode(), Type: entryType})
			}
			return callbacks.ListResult{Entries: result}, nil
		},
		SearchCodebase: func(_ context.Context, path, pattern, filter string, offset, limit int) (callbacks.SearchResult, error) {
			if offset < 0 {
				return callbacks.SearchResult{}, fmt.Errorf("offset must be >= 0, got %d", offset)
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				return callbacks.SearchResult{}, fmt.Errorf("invalid pattern: %w", err)
			}
			var (
				fsys    fs.FS
				prefix  string // dir-relative-to-base in symlink-aware mode, "" otherwise
				closeFS func() error
			)
			if cfg.SymlinkAwareBase != "" {
				fsys, prefix, closeFS, err = RootFSBase(cfg.SymlinkAwareBase, cfg.Root)
			} else {
				fsys, closeFS, err = RootFS(cfg.Root)
			}
			if err != nil {
				return callbacks.SearchResult{}, fmt.Errorf("search codebase: %w", err)
			}
			defer closeFS() //nolint:errcheck

			start := prefix
			if path != "" {
				start = filepath.Join(prefix, path)
			}
			if start == "" {
				start = "."
			}

			var matches []callbacks.Match
			err = fs.WalkDir(fsys, start, func(fpath string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					if fpath != start && strings.HasPrefix(d.Name(), ".") {
						return fs.SkipDir
					}
					return nil
				}
				if filter != "" {
					matched, matchErr := filepath.Match(filter, d.Name())
					if matchErr != nil || !matched {
						return nil
					}
				}
				// Asymmetry with ReadFile/ListDirectory: this is a plain disk
				// walk, so a symlinked *directory* surfaces as a non-dir entry
				// the walk does not descend into — fs.ReadFile below returns
				// EISDIR for it and we skip. Content living behind a directory
				// symlink is therefore invisible to search even though ReadFile
				// (via the *Base helpers) can follow it. This matches the
				// historical hand-built behaviour; no current fixture relies on
				// searching symlinked content.
				content, err := fs.ReadFile(fsys, fpath)
				if err != nil {
					return nil
				}
				for _, loc := range re.FindAllIndex(content, -1) {
					// Report paths relative to Root: strip the base prefix in
					// symlink-aware mode, where the walk root is base-relative.
					reportPath := fpath
					if prefix != "" {
						if rel, relErr := filepath.Rel(prefix, fpath); relErr == nil {
							reportPath = rel
						}
					}
					matches = append(matches, callbacks.Match{Path: reportPath, Offset: int64(loc[0]), Length: loc[1] - loc[0]})
				}
				return nil
			})
			if err != nil {
				return callbacks.SearchResult{}, fmt.Errorf("search codebase: %w", err)
			}
			if offset >= len(matches) {
				return callbacks.SearchResult{}, nil
			}
			matches = matches[offset:]
			if limit > 0 && limit < len(matches) {
				return callbacks.SearchResult{Matches: matches[:limit], NextOffset: new(offset + limit), HasMore: true}, nil
			}
			return callbacks.SearchResult{Matches: matches}, nil
		},
	}

	if cfg.EnableWriteOverlay {
		cb.WriteFile = func(_ context.Context, path, content string, _ os.FileMode) error {
			mu.Lock()
			defer mu.Unlock()
			var (
				before       string
				beforeExists bool
			)
			if cfg.OnMutation != nil {
				before, beforeExists = overlay[path]
				if !beforeExists {
					if data, err := readDisk(path); err == nil {
						before = string(data)
						beforeExists = true
					}
				}
			}
			overlay[path] = content
			if cfg.OnMutation != nil {
				cfg.OnMutation(SandboxMutation{Path: path, Before: before, After: content, BeforeExists: beforeExists})
			}
			return nil
		}
		cb.EditFile = func(_ context.Context, path, oldS, newS string, replaceAll bool) (callbacks.EditResult, error) {
			mu.Lock()
			defer mu.Unlock()
			content, ok := overlay[path]
			if !ok {
				data, err := readDisk(path)
				if err != nil {
					return callbacks.EditResult{}, fmt.Errorf("edit file %q: %w", path, err)
				}
				content = string(data)
			}
			var (
				after string
				count int
			)
			if replaceAll {
				count = strings.Count(content, oldS)
				if count == 0 {
					return callbacks.EditResult{}, fmt.Errorf("old string not found in %q", path)
				}
				after = strings.ReplaceAll(content, oldS, newS)
			} else {
				count = strings.Count(content, oldS)
				if count != 1 {
					return callbacks.EditResult{}, fmt.Errorf("old string appears %d times in %q (need 1)", count, path)
				}
				after = strings.Replace(content, oldS, newS, 1)
			}
			overlay[path] = after
			if cfg.OnMutation != nil {
				cfg.OnMutation(SandboxMutation{Path: path, Before: content, After: after, BeforeExists: true})
			}
			return callbacks.EditResult{Replacements: count}, nil
		}
	}

	return cb, nil
}

// sliceRead applies a ReadFile offset/limit window to content.
func sliceRead(s string, offset int64, limit int) callbacks.ReadResult {
	if offset > 0 {
		if int(offset) >= len(s) {
			return callbacks.ReadResult{Content: ""}
		}
		s = s[offset:]
	}
	if limit >= 0 && limit < len(s) {
		s = s[:limit]
	}
	return callbacks.ReadResult{Content: s}
}
