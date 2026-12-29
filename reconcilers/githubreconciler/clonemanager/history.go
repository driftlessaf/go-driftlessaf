/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package clonemanager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"chainguard.dev/driftlessaf/agents/toolcall/callbacks"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/diff"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// HistoryCallbacks creates callbacks.HistoryCallbacks bound to a git repository,
// showing changes between baseCommit and the current HEAD. If the base is not
// on the first-parent chain, history is one net change from the base to HEAD.
func HistoryCallbacks(repo *gogit.Repository, baseCommit plumbing.Hash) callbacks.HistoryCallbacks {
	return callbacks.HistoryCallbacks{
		ListCommits: func(ctx context.Context, offset, limit int) (callbacks.CommitListResult, error) {
			all, netChange, err := collectCommits(repo, baseCommit)
			if err != nil {
				return callbacks.CommitListResult{}, err
			}

			var diffBase *object.Commit
			if netChange {
				diffBase, err = repo.CommitObject(baseCommit)
				if err != nil {
					return callbacks.CommitListResult{}, fmt.Errorf("get history base: %w", err)
				}
			}

			total := len(all)
			if offset >= total {
				return callbacks.CommitListResult{Total: total}, nil
			}
			page := all[offset:min(offset+limit, total)]

			infos := make([]callbacks.CommitInfo, 0, len(page))
			for _, c := range page {
				files, err := commitFiles(c, diffBase)
				if err != nil {
					return callbacks.CommitListResult{}, fmt.Errorf("diff for commit %s: %w", c.Hash.String()[:7], err)
				}
				message := c.Message
				if netChange {
					message = "Net PR changes since " + baseCommit.String()[:7] + "\n\nHEAD commit: " + c.Message
				}
				infos = append(infos, callbacks.CommitInfo{
					SHA:     c.Hash.String()[:7],
					Message: message,
					Files:   files,
				})
			}

			result := callbacks.CommitListResult{
				Commits: infos,
				Total:   total,
			}
			if offset+len(infos) < total {
				next := offset + len(infos)
				result.NextOffset = &next
			}
			return result, nil
		},
		GetFileDiff: func(ctx context.Context, path, start, end string, offset int64, limit int) (callbacks.FileDiffResult, error) {
			fromCommit, err := resolveCommitOrBase(repo, baseCommit, start)
			if err != nil {
				return callbacks.FileDiffResult{}, fmt.Errorf("resolve start: %w", err)
			}
			toCommit, err := resolveCommitOrHead(repo, end)
			if err != nil {
				return callbacks.FileDiffResult{}, fmt.Errorf("resolve end: %w", err)
			}

			fp, err := filePatchBetween(fromCommit, toCommit, path)
			if err != nil {
				return callbacks.FileDiffResult{}, fmt.Errorf("compute diff: %w", err)
			}

			var buf bytes.Buffer
			if err := encodeFilePatch(&buf, fp); err != nil {
				return callbacks.FileDiffResult{}, fmt.Errorf("encode diff: %w", err)
			}

			return paginateDiff(buf.String(), offset, limit), nil
		},
	}
}

// resolveBaseCommit walks commitCount commits from HEAD and returns the first
// parent of the oldest commit found. This derives the actual merge-base from
// the PR branch's own ancestry, avoiding reliance on the base branch tip SHA
// (which may not be present in a shallow clone).
//
// The walk follows first-parent links so that merge commits are handled
// correctly — the traversal stays on the mainline rather than descending
// into side branches.
//
// The caller must ensure the clone has sufficient depth (commitCount+1) via
// WithCommitDepth before calling this function. Lease.BaseCommit
// handles this automatically by using the depth recorded at lease creation.
//
// Returns HEAD's hash when commitCount is 0 (no PR commits to walk, so the
// base is the current checkout — producing empty change history).
// Returns plumbing.ZeroHash if the oldest commit has no parents (root commit).
func resolveBaseCommit(repo *gogit.Repository, commitCount int) (plumbing.Hash, error) {
	head, err := repo.Head()
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("get HEAD: %w", err)
	}

	// When there are no PR commits, the base is HEAD itself so that
	// history tools see an empty changeset.
	if commitCount == 0 {
		return head.Hash(), nil
	}

	c, err := repo.CommitObject(head.Hash())
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("get HEAD commit: %w", err)
	}

	// Walk commitCount-1 first-parent links to reach the oldest PR commit
	// (HEAD is the first of the commitCount commits), then return its parent.
	for range commitCount - 1 {
		if c.NumParents() == 0 {
			return plumbing.ZeroHash, nil
		}
		// Parent(0) follows the first-parent (mainline) link. For merge
		// commits, Parent(0) is the branch tip before the merge and
		// Parent(1+) are the merged-in side branches.
		c, err = c.Parent(0)
		if err != nil {
			return plumbing.ZeroHash, fmt.Errorf("walk commit: %w", err)
		}
	}

	if c.NumParents() == 0 {
		return plumbing.ZeroHash, nil
	}
	return c.ParentHashes[0], nil
}

// collectCommits follows first parents to the base. If a merge put the base
// off that chain, a net HEAD change avoids unrelated history or shallow parents.
func collectCommits(repo *gogit.Repository, baseCommit plumbing.Hash) ([]*object.Commit, bool, error) {
	head, err := repo.Head()
	if err != nil {
		return nil, false, fmt.Errorf("get HEAD: %w", err)
	}
	c, err := repo.CommitObject(head.Hash())
	if err != nil {
		return nil, false, fmt.Errorf("get HEAD commit: %w", err)
	}
	headCommit := c
	shallow, err := repo.Storer.Shallow()
	if err != nil {
		return nil, false, fmt.Errorf("get shallow boundaries: %w", err)
	}
	var commits []*object.Commit
	for c.Hash != baseCommit {
		commits = append(commits, c)
		if c.NumParents() == 0 {
			break
		}
		// go-git can retain shallow entries after their parents have been fetched.
		parent, err := c.Parent(0)
		if errors.Is(err, plumbing.ErrObjectNotFound) && baseCommit != plumbing.ZeroHash && slices.Contains(shallow, c.Hash) {
			break
		}
		if err != nil {
			return nil, false, fmt.Errorf("walk commit: %w", err)
		}
		c = parent
	}
	if baseCommit != plumbing.ZeroHash && c.Hash != baseCommit {
		return []*object.Commit{headCommit}, true, nil
	}
	return commits, false, nil
}

// commitFiles diffs against diffBase when set, otherwise the first parent
// (or an empty tree for root commits).
func commitFiles(c *object.Commit, diffBase *object.Commit) ([]callbacks.CommitFile, error) {
	var patch *object.Patch
	switch {
	case diffBase != nil:
		var err error
		patch, err = diffBase.Patch(c)
		if err != nil {
			return nil, fmt.Errorf("compute net PR patch: %w", err)
		}
	case c.NumParents() > 0:
		parent, err := c.Parent(0)
		if err != nil {
			return nil, fmt.Errorf("get parent: %w", err)
		}
		patch, err = parent.Patch(c)
		if err != nil {
			return nil, fmt.Errorf("compute patch: %w", err)
		}
	default:
		toTree, err := c.Tree()
		if err != nil {
			return nil, fmt.Errorf("get tree: %w", err)
		}
		patch, err = (&object.Tree{}).Patch(toTree)
		if err != nil {
			return nil, fmt.Errorf("compute patch: %w", err)
		}
	}

	return filesFromPatch(patch)
}

// filePatchBetween computes the diff between two commits and returns the
// file patch for the specified path. If from is nil, diffs against an empty tree.
func filePatchBetween(from, to *object.Commit, path string) (diff.FilePatch, error) {
	var patch *object.Patch
	var err error
	if from == nil {
		toTree, err := to.Tree()
		if err != nil {
			return nil, fmt.Errorf("get tree: %w", err)
		}
		patch, err = (&object.Tree{}).Patch(toTree)
		if err != nil {
			return nil, fmt.Errorf("compute patch: %w", err)
		}
	} else {
		patch, err = from.Patch(to)
		if err != nil {
			return nil, fmt.Errorf("compute patch: %w", err)
		}
	}

	for _, fp := range patch.FilePatches() {
		fpFrom, fpTo := fp.Files()
		if (fpTo != nil && fpTo.Path() == path) || (fpFrom != nil && fpFrom.Path() == path) {
			return fp, nil
		}
	}
	return nil, fmt.Errorf("file %q not changed in the specified range", path)
}

// filesFromPatch extracts file change information from a patch.
func filesFromPatch(patch *object.Patch) ([]callbacks.CommitFile, error) {
	filePatches := patch.FilePatches()
	files := make([]callbacks.CommitFile, 0, len(filePatches))

	for _, fp := range filePatches {
		from, to := fp.Files()

		var cf callbacks.CommitFile
		switch {
		case from == nil && to != nil:
			cf.Path = to.Path()
			cf.Type = "added"
		case from != nil && to == nil:
			cf.Path = from.Path()
			cf.Type = "deleted"
		case from != nil && to != nil && from.Path() != to.Path():
			cf.Path = to.Path()
			cf.OldPath = from.Path()
			cf.Type = "renamed"
		default:
			cf.Path = to.Path()
			cf.Type = "modified"
		}

		size, err := filePatchSize(fp)
		if err != nil {
			return nil, fmt.Errorf("encode diff for %s: %w", cf.Path, err)
		}
		cf.DiffSize = size
		files = append(files, cf)
	}
	return files, nil
}

// filePatchSize computes the byte size of a single file's unified diff.
func filePatchSize(fp diff.FilePatch) (int, error) {
	var buf bytes.Buffer
	if err := encodeFilePatch(&buf, fp); err != nil {
		return 0, err
	}
	return buf.Len(), nil
}

// resolveCommitOrBase resolves a short SHA to a commit object. If sha is empty,
// returns the commit at baseCommit. Returns nil for the base commit to
// signal "diff against empty tree" when baseCommit itself is the zero hash.
func resolveCommitOrBase(repo *gogit.Repository, baseCommit plumbing.Hash, sha string) (*object.Commit, error) {
	if sha == "" {
		if baseCommit.IsZero() {
			return nil, nil
		}
		return repo.CommitObject(baseCommit)
	}
	hash, err := repo.ResolveRevision(plumbing.Revision(sha))
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", sha, err)
	}
	return repo.CommitObject(*hash)
}

// resolveCommitOrHead resolves a short SHA to a commit, or HEAD if empty.
func resolveCommitOrHead(repo *gogit.Repository, sha string) (*object.Commit, error) {
	if sha == "" {
		head, err := repo.Head()
		if err != nil {
			return nil, fmt.Errorf("get HEAD: %w", err)
		}
		return repo.CommitObject(head.Hash())
	}
	hash, err := repo.ResolveRevision(plumbing.Revision(sha))
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", sha, err)
	}
	return repo.CommitObject(*hash)
}

// encodeFilePatch writes a single file's unified diff to w.
func encodeFilePatch(w io.Writer, fp diff.FilePatch) error {
	e := diff.NewUnifiedEncoder(w, 3)
	return e.Encode(&singleFilePatch{fp: fp})
}

// singleFilePatch wraps a single FilePatch to satisfy the diff.Patch interface.
type singleFilePatch struct {
	fp diff.FilePatch
}

func (s *singleFilePatch) FilePatches() []diff.FilePatch { return []diff.FilePatch{s.fp} }
func (s *singleFilePatch) Message() string               { return "" }

// paginateDiff applies byte offset/limit pagination to diff text.
func paginateDiff(fullDiff string, offset int64, limit int) callbacks.FileDiffResult {
	total := int64(len(fullDiff))

	if offset >= total {
		return callbacks.FileDiffResult{}
	}

	end := min(offset+int64(limit), total)
	remaining := total - end
	result := callbacks.FileDiffResult{
		Diff:      fullDiff[offset:end],
		Remaining: remaining,
	}
	if remaining > 0 {
		result.NextOffset = &end
	}
	return result
}
