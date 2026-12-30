/*
Copyright 2025 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package clonemanager

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"chainguard.dev/driftlessaf/reconcilers/githubreconciler"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/commitscope"
	"chainguard.dev/driftlessaf/reconcilers/githubreconciler/runbudget"
	"github.com/chainguard-dev/clog"
	"github.com/chainguard-dev/terraform-infra-common/pkg/gitexec/gitenv"
	"github.com/chainguard-dev/terraform-infra-common/pkg/gitexec/gogit"
	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"golang.org/x/oauth2"
)

const cloneDirPrefix = "clonemanager-clone-"

const gitFetchDepth = 1

// resetTimeout bounds the worktree reset on Return. It runs under
// context.WithoutCancel (so a canceled reconcile does not abort cleanup), which
// also drops the deadline, so a stalled CLI-backend reset/clean would otherwise
// hang forever. Generous versus a normal reset (~sub-second on a 46k-file tree).
const resetTimeout = 2 * time.Minute

// ErrNothingToCommit is returned by MakeAndPushChanges when the update function
// runs without error but leaves the working tree clean (i.e., no diff to commit).
// changemanager.Upsert translates this into changemanager.ErrNoChanges so callers
// can use the standard no-changes protocol.
var ErrNothingToCommit = errors.New("nothing to commit: working tree is clean")

// ErrUnguardedWorkflowEdit is returned by MakeAndPushChanges when the commit
// guard denies workflow edits, the run's commit scope is inactive, and the
// worktree holds a changed GitHub workflow or action. The denylist runs only on
// the scoped staging path, so an inactive scope cannot drop the change; rather
// than carry it into the commit through whole-tree staging, the commit is
// refused. The caller either marks its scope active (see
// [commitscope.Scope.MarkActive]) or declares the edit.
var ErrUnguardedWorkflowEdit = errors.New("commit guard: workflow edit in a run without an active commit scope")

// ErrBranchMoved is returned by MakeAndPushChanges when the target branch has
// moved since it was leased. Under this package's exclusive-lease model
// nothing else should legitimately move a branch during a lease, so any
// movement at all — regardless of how many commits, who authored them, or
// even an overlapping run of this same identity — is refused rather than
// silently discarded by a force push.
var ErrBranchMoved = errors.New("refusing to push: branch moved since it was leased")

// LeaseOption configures optional parameters for LeaseRef.
type LeaseOption func(*leaseOptions)

type leaseOptions struct {
	depth int
	base  plumbing.Hash
}

// WithBaseCommit pins the change's merge-base, obtained from a trusted compare
// response. Unlike walking the PR commit count, this also handles merge commits
// whose first parent is the base branch. The object is fetched if necessary.
func WithBaseCommit(base plumbing.Hash) LeaseOption {
	return func(o *leaseOptions) { o.base = base }
}

// WithCommitDepth sets the fetch depth for the lease. This controls how many
// commits of history are fetched. Use this when you need commit history
// walking (e.g., for list_commits), setting it to the PR commit count + 1
// to include the base commit.
func WithCommitDepth(depth int) LeaseOption {
	return func(o *leaseOptions) {
		o.depth = depth
	}
}

// repoURL resolves the remote git URL for a githubreconciler.Resource. Tests
// can override this to provide local filesystem paths by assigning a custom
// function to repoURL.
var repoURL = defaultRemoteURL

// Option configures a Manager.
type Option func(*Manager)

// WithMaxFetches sets how many pack-transferring fetches a clone serves before
// it is discarded and replaced by a fresh clone. Under the go-git backend
// every such fetch permanently grows a clone's object store — go-git
// appends a packfile per fetch and never prunes — so on a fast-moving
// repository a pooled clone grows without bound. The bound caps that growth
// at the amortized cost of one re-clone every n fetches. The git CLI backend
// transfers negotiated increments and runs auto maintenance, so there the
// bound is only a backstop. Fetches that find the ref already up to date
// transfer nothing and don't count. Zero or negative (the default) disables
// the bound.
func WithMaxFetches(n int) Option {
	return func(m *Manager) {
		m.maxFetches = n
	}
}

// WithMaxIdle bounds how many returned clones the pool keeps for reuse. A
// clone returned while the pool already holds n idle clones is discarded
// instead. Without the bound, the pool keeps every clone it ever created, so
// its size settles at the peak number of clones held at once. On a
// memory-backed /tmp (Cloud Run's default) that peak counts against the
// container's memory limit for the life of the instance. Zero or negative
// (the default) disables the bound.
func WithMaxIdle(n int) Option {
	return func(m *Manager) {
		m.maxIdle = n
	}
}

// WithCommitScopeGuard makes committed changes go through the commit-scope guard:
// the commit set is the paths the edit-tool callbacks recorded plus modifications
// to files already tracked at the base revision, minus the denylist, rather than
// every change in the worktree. It targets agents that edit through
// WorktreeCallbacks and run gates that litter the tree with build output, lock
// files, and caches.
//
// The guard applies only to a run that used the managed callback layer; a run
// that wrote to the worktree through some other path falls back to staging every
// change, so this option is safe to set on a Manager shared by both kinds of
// caller. Without it, staging is `git add -A`, the historical behavior.
func WithCommitScopeGuard(denylist commitscope.Denylist) Option {
	return func(m *Manager) {
		m.commitGuard = &denylist
	}
}

// Manager owns a pool of git clones that can be leased to callers for a single
// reconciliation. Each lease is dedicated to a GitHub resource and ensures the
// working tree is reset before being returned to the pool.
type Manager struct {
	tokenSource oauth2.TokenSource
	identity    string
	signer      git.Signer
	maxFetches  int
	maxIdle     int
	backend     gitBackend
	// commitGuard, when set, makes commitChanges stage the commit-scope guard's
	// selected paths instead of every worktree change. Nil keeps the historical
	// `git add -A` staging.
	commitGuard *commitscope.Denylist

	mu        sync.Mutex
	available []*clone
}

type clone struct {
	path string
	// root confines the manager's own filesystem operations to the clone
	// directory: it is opened once at creation and every direct read/write
	// (config reset, path checks) goes through it, so a symlink planted at
	// any path component by untrusted worktree code cannot redirect an op to
	// an external file. go-git and the git subprocess still use path directly.
	root *os.Root
	repo *git.Repository
	// fetches counts fetches that transferred a pack, i.e. the ones that
	// grew the object store.
	fetches int
}

// newClone wraps a freshly cloned directory, opening the os.Root that confines
// the manager's filesystem operations to it.
func newClone(dir string, repo *git.Repository) (*clone, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("opening clone root: %w", err)
	}
	return &clone{path: dir, root: root, repo: repo}, nil
}

// Lease represents an acquired clone prepared for a specific GitHub resource.
// Leases expose convenience accessors for inspecting the checked-out commit and
// a helper for applying and pushing changes.
type Lease struct {
	manager *Manager
	clone   *clone

	// remoteURL is the trusted push target, resolved from the GitHub resource
	// when the lease is created (before any untrusted code runs). forcePushBranch
	// pushes here rather than to the clone's on-disk .git/config: a consumer may
	// expose the lease's working tree (which contains .git/) to untrusted code
	// with write access, and a rewritten [remote "origin"] url would otherwise
	// redirect the credentialed push.
	remoteURL string

	sha        string
	pathExists bool
	// baseCommit is pinned by WithBaseCommit, or resolved by walking
	// (fetchDepth - 1) commits from HEAD when no explicit base is supplied.
	baseCommit plumbing.Hash
	// leasedRef is the ref this lease fetched sha from. MakeAndPushChanges
	// only re-checks for branch movement when pushing back to this same
	// ref: that's the only case where sha reflects that branch's own prior
	// remote state rather than some other ref (e.g. the default branch) a
	// fresh PR branch is about to be created from.
	leasedRef   string
	checkedHead string
}

// UpdateFunc receives the prepared working tree for a lease and returns the
// commit message that should be used when persisting staged changes.
type UpdateFunc func(context.Context, *git.Worktree) (string, error)

// New constructs a Manager. The provided OAuth2 token source must allow cloning
// and pushing to the targeted repository. Identity is used as the commit author
// name (and, when it lacks a domain, suffixed with @chainguard.dev). The signer
// may be nil when Gitsign-style signing is not required.
func New(ctx context.Context, tokenSource oauth2.TokenSource, identity string, signer git.Signer, opts ...Option) (*Manager, error) {
	if tokenSource == nil {
		return nil, errors.New("token source cannot be nil")
	}

	identity = strings.TrimSpace(identity)
	if identity == "" {
		return nil, errors.New("identity cannot be empty")
	}

	m := &Manager{
		tokenSource: tokenSource,
		identity:    identity,
		signer:      signer,
	}
	for _, opt := range opts {
		opt(m)
	}
	switch m.backend.(type) {
	case nil:
		m.backend = defaultBackend(ctx, tokenSource)
	case cliBackend:
		// A git that ignores the environment the CLI backend hardens with
		// would fail open, not closed, so refuse it at construction.
		if err := gitenv.CheckVersion(ctx); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// Lease hydrates a clone for the supplied GitHub resource and returns a Lease
// handle. For Path resources, it uses res.Ref; for Issue resources, it defaults
// to "main". Callers must invoke Return to release the clone back to the pool,
// or Discard to delete it.
func (m *Manager) Lease(ctx context.Context, res *githubreconciler.Resource) (*Lease, error) {
	if res == nil {
		return nil, errors.New("resource cannot be nil")
	}

	// Compute default ref based on resource type
	ref := "main"
	if res.Type == githubreconciler.ResourceTypePath {
		if res.Ref == "" {
			return nil, errors.New("resource ref cannot be empty for Path type")
		}
		ref = res.Ref
	}

	return m.leaseRef(ctx, res, ref, gitFetchDepth, plumbing.ZeroHash)
}

// LeaseRef hydrates a clone for the supplied GitHub resource at the specified
// ref and returns a Lease handle. The ref can be a branch name (e.g., "main",
// "feature-branch") that will be fetched and checked out.
// By default it fetches with depth 1. Use WithCommitDepth to fetch deeper
// history for commit walking (e.g., list_commits).
// Callers must invoke Return to release the clone back to the pool, or Discard
// to delete it.
func (m *Manager) LeaseRef(ctx context.Context, res *githubreconciler.Resource, ref string, opts ...LeaseOption) (*Lease, error) {
	o := leaseOptions{depth: gitFetchDepth}
	for _, opt := range opts {
		opt(&o)
	}
	return m.leaseRef(ctx, res, ref, o.depth, o.base)
}

func (m *Manager) leaseRef(ctx context.Context, res *githubreconciler.Resource, ref string, depth int, base plumbing.Hash) (*Lease, error) {
	if res == nil {
		return nil, errors.New("resource cannot be nil")
	}
	if ref == "" {
		return nil, errors.New("ref cannot be empty")
	}

	switch res.Type {
	case githubreconciler.ResourceTypePath:
		switch {
		case res.Owner == "":
			return nil, errors.New("resource owner cannot be empty")
		case res.Repo == "":
			return nil, errors.New("resource repo cannot be empty")
		case res.Path == "":
			return nil, errors.New("resource path cannot be empty")
		}
	case githubreconciler.ResourceTypeIssue, githubreconciler.ResourceTypePullRequest:
		switch {
		case res.Owner == "":
			return nil, errors.New("resource owner cannot be empty")
		case res.Repo == "":
			return nil, errors.New("resource repo cannot be empty")
		}
	default:
		return nil, fmt.Errorf("unsupported resource type %q", res.Type)
	}

	cl, err := m.acquireClone(ctx, ref, res)
	if err != nil {
		return nil, err
	}

	sha, exists, err := m.prepareClone(ctx, cl, ref, res, depth)
	if err != nil {
		clog.WarnContextf(ctx, "Discarding clone after prepare failure: %v", err)
		m.discardClone(cl)
		return nil, err
	}

	// Resolve the base eagerly. Without an explicit base, depth includes the
	// base commit, so subtract one to get the PR commit count to walk.
	baseCommit := base
	if base.IsZero() {
		baseCommit, err = resolveBaseCommit(cl.repo, max(depth-1, 0))
	} else {
		err = m.fetchCommit(ctx, cl, repoURL(res), base)
	}
	if err != nil {
		clog.WarnContextf(ctx, "Discarding clone after base commit resolution failure: %v", err)
		m.discardClone(cl)
		return nil, fmt.Errorf("resolve base commit: %w", err)
	}

	return &Lease{
		manager:    m,
		clone:      cl,
		remoteURL:  repoURL(res),
		sha:        sha,
		pathExists: exists,
		baseCommit: baseCommit,
		leasedRef:  ref,
	}, nil
}

// acquireClone returns a clone from the pool or creates a new one if the pool
// is empty. Clones are taken from the front of the pool while releaseClone
// appends to the back, so recently returned clones are not immediately reused.
// This prevents problematic clones from churning repeatedly by allowing them
// to age out at the back of the pool.
func (m *Manager) acquireClone(ctx context.Context, ref string, res *githubreconciler.Resource) (*clone, error) {
	m.mu.Lock()
	if n := len(m.available); n > 0 {
		cl := m.available[0]
		m.available = m.available[1:]
		m.mu.Unlock()
		return cl, nil
	}
	m.mu.Unlock()

	return m.createClone(ctx, ref, res)
}

func (m *Manager) createClone(ctx context.Context, ref string, res *githubreconciler.Resource) (*clone, error) {
	dir, err := os.MkdirTemp("", cloneDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("creating temp dir: %w", err)
	}

	remote := repoURL(res)
	clog.InfoContextf(ctx, "Cloning repository %s into %s", remote, dir)

	repo, err := m.backend.clone(ctx, dir, remote, ref)
	if err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("cloning repository: %w", err)
	}

	cl, err := newClone(dir, repo)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return cl, nil
}

func (m *Manager) prepareClone(ctx context.Context, cl *clone, ref string, res *githubreconciler.Resource, depth int) (string, bool, error) {
	repo := cl.repo
	if repo == nil {
		var err error
		repo, err = git.PlainOpen(cl.path)
		if err != nil {
			return "", false, fmt.Errorf("opening repo: %w", err)
		}
		cl.repo = repo
	}

	dst := plumbing.NewRemoteReferenceName("origin", ref)
	fetchURL := repoURL(res)
	refspec := fmt.Sprintf("+%s:%s", resolveRefName(ref), dst)

	// Fetch from the trusted URL (see trustedRemote), never from the clone's
	// on-disk .git/config: a pooled clone is reused across reconciles and
	// resetClone does not restore .git/config, so untrusted code that rewrote
	// [remote "origin"] url in an earlier lease could otherwise redirect this
	// credentialed fetch.
	clog.InfoContextf(ctx, "Fetching ref %s", ref)
	grew, err := m.backend.fetch(ctx, cl, fetchURL, refspec, dst, depth)
	if err != nil {
		return "", false, fmt.Errorf("fetching ref %s: %w", ref, err)
	}
	if grew {
		cl.fetches++
	}
	// The backend may have replaced the repository handle (the CLI backend
	// re-opens it after fetching).
	repo = cl.repo

	remoteRef, err := repo.Reference(dst, true)
	if err != nil {
		return "", false, fmt.Errorf("getting remote ref %s: %w", ref, err)
	}
	clog.InfoContext(ctx, "Fetched ref", "ref", ref, "sha", remoteRef.Hash().String())

	headRef, err := repo.Head()
	if err != nil {
		return "", false, fmt.Errorf("getting HEAD ref: %w", err)
	}

	// Skip checkout when HEAD already matches the remote ref: the worktree
	// already contains the correct content.
	if headRef.Hash() != remoteRef.Hash() {
		if err := m.backend.checkout(ctx, cl, remoteRef.Hash()); err != nil {
			return remoteRef.Hash().String(), false, fmt.Errorf("checking out ref %s: %w", ref, err)
		}
	}

	commit, err := repo.CommitObject(remoteRef.Hash())
	if err != nil {
		return remoteRef.Hash().String(), false, fmt.Errorf("getting commit object: %w", err)
	}

	// Only check path existence for Path-type resources
	if res.Type == githubreconciler.ResourceTypePath {
		tree, err := commit.Tree()
		if err != nil {
			return remoteRef.Hash().String(), false, fmt.Errorf("getting tree: %w", err)
		}

		// Verify the path exists in the git tree. FindEntry returns
		// ErrEntryNotFound when the final path component is missing, and
		// ErrDirectoryNotFound when an intermediate directory is missing.
		_, err = tree.FindEntry(res.Path)
		if err != nil {
			if errors.Is(err, object.ErrEntryNotFound) || errors.Is(err, object.ErrDirectoryNotFound) {
				clog.DebugContextf(ctx, "Path %s not found at commit %s", res.Path, remoteRef.Hash().String())
				return remoteRef.Hash().String(), false, nil
			}
			return remoteRef.Hash().String(), false, fmt.Errorf("checking tree path %s: %w", res.Path, err)
		}

		// Verify the path actually exists on the filesystem, not just in the
		// git tree. Stat through the clone's root so the check cannot be
		// redirected outside it by a symlinked path component.
		_, err = cl.root.Stat(res.Path)
		if err != nil {
			if os.IsNotExist(err) {
				clog.DebugContextf(ctx, "Path %s does not exist on filesystem at commit %s", res.Path, remoteRef.Hash().String())
				return remoteRef.Hash().String(), false, nil
			}
			return remoteRef.Hash().String(), false, fmt.Errorf("checking fs path %s: %w", res.Path, err)
		}

		clog.DebugContextf(ctx, "Path %s exists at commit %s", res.Path, remoteRef.Hash().String())
	}

	return remoteRef.Hash().String(), true, nil
}

func (m *Manager) resetClone(ctx context.Context, cl *clone) error {
	if err := m.backend.reset(ctx, cl); err != nil {
		return err
	}
	// reset --hard/clean leave .git/info/exclude (untracked), so a lease could
	// persist ignore rules there across Return. Remove it (git treats absent as
	// empty) through the clone's root: a symlink planted at any path component
	// (.git, .git/info, ...) that escapes the clone is refused rather than
	// followed, so the removal cannot reach an external file. An escaping
	// symlink surfaces as a non-ErrNotExist error and discards the clone, which
	// is the right outcome for a tampered one.
	if err := cl.root.Remove(".git/info/exclude"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clearing .git/info/exclude: %w", err)
	}
	// A git repository nested in a tracked directory keeps its files across
	// any reset and clean, and the go-git backend's clean keeps untracked ones
	// too. Their files would reach the next lease, so a clone that still holds
	// one is discarded rather than pooled.
	nested, err := nestedRepository(ctx, cl.root)
	if err != nil {
		return fmt.Errorf("checking for nested repositories: %w", err)
	}
	if nested != "" {
		return fmt.Errorf("nested git repository at %s", nested)
	}
	return nil
}

// nestedRepository returns the first path below the working tree's root
// named .git, a directory or a gitfile, or "" when there is none. The walk goes
// through the clone's root, so it neither follows symlinks nor leaves the
// clone, and it stops between filesystem calls once ctx is done.
func nestedRepository(ctx context.Context, root *os.Root) (string, error) {
	var nested string
	err := fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		case d.Name() != ".git":
			return nil
		case path == ".git" && d.IsDir():
			return fs.SkipDir
		case path == ".git":
			return nil
		}
		nested = path
		return fs.SkipAll
	})
	return nested, err
}

// releaseClone returns a clone to the back of the pool. Combined with
// acquireClone taking from the front, this prevents churning. It reports
// false, leaving the clone to the caller, when the pool already holds the
// idle bound.
func (m *Manager) releaseClone(cl *clone) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maxIdle > 0 && len(m.available) >= m.maxIdle {
		return false
	}
	m.available = append(m.available, cl)
	return true
}

func (m *Manager) discardClone(cl *clone) {
	if cl.root != nil {
		cl.root.Close()
	}
	os.RemoveAll(cl.path) //nolint:gosec // G703: our own MkdirTemp path
}

// authForRemote adapts an OAuth2 token source to go-git's BasicAuth shape.
func authForRemote(tokenSource oauth2.TokenSource) (*githttp.BasicAuth, error) {
	token, err := tokenSource.Token()
	if err != nil {
		return nil, err
	}

	return &githttp.BasicAuth{
		Username: "unused-when-using-access-tokens",
		Password: token.AccessToken,
	}, nil
}

func defaultRemoteURL(res *githubreconciler.Resource) string {
	return fmt.Sprintf("https://github.com/%s/%s", res.Owner, res.Repo)
}

// resolveRefName returns a fully qualified reference name. If ref already
// starts with "refs/" it is used as-is; otherwise it is treated as a branch
// name under refs/heads/.
func resolveRefName(ref string) plumbing.ReferenceName {
	if strings.HasPrefix(ref, "refs/") {
		return plumbing.ReferenceName(ref)
	}
	return plumbing.NewBranchReferenceName(ref)
}

type pushCheckKey struct{}

// WithPushCheck requires approval of the leased SHA and the exact committed
// tree before pushing. Checked pushes remain bound to request cancellation
// even when the publication budget would otherwise detach the request.
func WithPushCheck(ctx context.Context, check func(base, tree string) error) context.Context {
	return context.WithValue(ctx, pushCheckKey{}, check)
}

// MakeAndPushChanges creates a new branch at the leased SHA, delegates change
// application to updateFn, commits the staged changes using the manager's
// identity, and force pushes the branch to origin.
//
// The context passed to updateFn carries the worktree (see WithWorktree), so
// code the closure cannot thread the worktree to — result validators, tool
// handlers — can recover it via WorktreeFromContext.
//
// Once updateFn returns, the publication budget bounds commit and push.
// With a budget, only [WithPushCheck] retains request cancellation.
// Without a budget the commit and push run under ctx.
func (l *Lease) MakeAndPushChanges(ctx context.Context, branchName string, updateFn UpdateFunc) error {
	l.checkedHead = ""
	if updateFn == nil {
		return errors.New("update function cannot be nil")
	}

	ref, err := l.createFreshBranch(branchName)
	if err != nil {
		return fmt.Errorf("creating fresh branch: %w", err)
	}

	worktree, err := l.clone.repo.Worktree()
	if err != nil {
		return fmt.Errorf("getting worktree: %w", err)
	}

	// Resolve the base tree before updateFn runs. The commit guard compares the
	// worktree against it to decide which paths were tracked at the base; a run
	// with write access to the worktree's .git could otherwise rewrite HEAD
	// mid-run and make a planted artifact look tracked-at-base. Only the guard
	// needs it, so it is resolved only when the guard is enabled.
	var baseTree *object.Tree
	if l.manager.commitGuard != nil {
		baseTree, err = headTree(l.clone.repo)
		if err != nil {
			return fmt.Errorf("resolving base tree: %w", err)
		}
	}

	// scope records the paths the edit-tool callbacks change during the run, so
	// the commit guard can stage only those (plus tracked-file modifications) and
	// leave gate artifacts uncommitted. It rides the context the callbacks
	// receive; recording is a no-op when the guard is disabled.
	scope := commitscope.NewScope()

	commitMessage, err := updateFn(commitscope.WithScope(WithWorktree(ctx, worktree), scope), worktree)
	if err != nil {
		return fmt.Errorf("applying updates: %w", err)
	}

	if commitMessage == "" {
		return errors.New("commit message cannot be empty")
	}

	// Checked pushes retain request cancellation and the publication deadline.
	// Other callers may publish completed work after the request ends.
	requestCtx := ctx
	ctx, cancelPublication := runbudget.PublicationContext(ctx)
	defer cancelPublication()
	check, checked := requestCtx.Value(pushCheckKey{}).(func(string, string) error)
	if checked {
		if err := context.Cause(requestCtx); err != nil {
			return err
		}
		if deadline, ok := ctx.Deadline(); ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(requestCtx, deadline)
			defer cancel()
		}
	}

	committed, err := l.manager.commitChanges(ctx, l.clone.repo, scope, baseTree, commitMessage)
	if err != nil {
		return fmt.Errorf("committing changes: %w", err)
	}

	// Record where the pushed branch sits relative to its merge-base, so a
	// runaway reconcile (a branch that keeps accumulating commits, or that has
	// absorbed a fast-moving base while the PR's base pointer stays frozen at
	// creation) is visible per push rather than having to be reconstructed from
	// the GitHub compare API after the fact. commits_ahead_of_base counts the
	// commits the pushed branch carries above the merge-base resolved at lease
	// time; for a fresh-from-default-branch lease this is the single fix commit,
	// for a PR-branch iteration it is the running PR commit total.
	commitsAheadOfBase := -1
	if commits, netChange, cerr := collectCommits(l.clone.repo, l.baseCommit); cerr == nil && !netChange {
		commitsAheadOfBase = len(commits)
	}
	clog.InfoContext(ctx, "Pushing agent changes",
		"branch", branchName,
		"leased_base_sha", l.sha,
		"merge_base_sha", l.baseCommit.String(),
		"commits_ahead_of_base", commitsAheadOfBase)

	requireRemote, err := l.refuseIfOverwritesOthers(ctx, ref)
	if err != nil {
		return err
	}

	source := ref.String()
	if checked {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		commit, err := l.clone.repo.CommitObject(committed)
		if err != nil {
			return err
		}
		if check == nil || len(commit.ParentHashes) != 1 || commit.ParentHashes[0].String() != l.sha {
			return errors.New("push check requires one parent at the leased SHA")
		}
		if err := check(l.sha, commit.TreeHash.String()); err != nil {
			return fmt.Errorf("push check: %w", err)
		}
		if err := context.Cause(ctx); err != nil {
			return err
		}
		// A local ref may move after approval. Push the exact commit object.
		source = committed.String()
	}
	if err := l.manager.forcePushBranch(ctx, l.clone.repo, source, ref, l.remoteURL, requireRemote); err != nil {
		return fmt.Errorf("force pushing branch: %w", err)
	}
	if checked {
		l.checkedHead = source
	}
	return nil
}

// PushedHead reports the head after a successful [Lease.MakeAndPushChanges].
// Checked pushes pin the commit even if the local branch moves. For ordinary
// pushes it reads the local head and returns an empty string if unavailable.
func (l *Lease) PushedHead() string {
	if l.checkedHead != "" {
		return l.checkedHead
	}
	head, err := l.clone.repo.Head()
	if err != nil {
		return ""
	}
	return head.Hash().String()
}

// refuseIfOverwritesOthers re-fetches ref and refuses to let MakeAndPushChanges
// force-push over it if its tip moved since it was leased -- e.g. a human
// committing to the PR branch while updateFn is still running. ref must be
// the same ref createFreshBranch is about to push to, not recomputed from
// branchName independently: createFreshBranch always treats branchName as a
// bare name (plumbing.NewBranchReferenceName prepends "refs/heads/"
// unconditionally), so a caller passing an already-qualified branchName would
// otherwise make this guard and the actual push target disagree. It only
// applies when ref is the same ref this lease was created against (see
// leasedRef): a fresh branch has no prior remote state of its own to protect,
// so it returns a zero hash (no push constraint) in that case.
//
// On success it returns the SHA forcePushBranch must pin the push to via
// RequireRemoteRefs, so a commit landing after this check returns but
// before the push lands still fails the push (client- or server-side, see
// isRemoteRefLeaseRejected) instead of being silently discarded.
func (l *Lease) refuseIfOverwritesOthers(ctx context.Context, ref plumbing.ReferenceName) (plumbing.Hash, error) {
	if ref != resolveRefName(l.leasedRef) {
		return plumbing.ZeroHash, nil
	}

	// A fixed, single-segment ref name, not one built from ref: it's used and
	// removed synchronously under an exclusive lease, so it needs no
	// per-branch uniqueness, and a single segment is fully confined by one
	// Remove below. ref commonly nests (e.g.
	// "refs/heads/package-updater/os/foo.yaml"); a scratch ref built from it
	// would spread the confinement check across several directories, any of
	// which updateFn could symlink first.
	const dstFSPath = ".git/refs/clonemanager-recheck"
	dst := plumbing.ReferenceName("refs/clonemanager-recheck")

	// updateFn's untrusted content may have planted a symlink here, or at a
	// parent like .git/refs; clear it through the confined root, same as
	// resetClone's .git/info/exclude removal, so an escape aborts instead of
	// falling through to the unconfined fetch below.
	if err := l.clone.root.Remove(dstFSPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return plumbing.ZeroHash, fmt.Errorf("clearing recheck ref path: %w", err)
	}

	// updateFn may also have replaced .git/objects, or a directory directly
	// inside it (pack/, or a loose-object fan-out bucket like 3f/), with a
	// symlink: both backends write the fetch's received objects there, and
	// the CLI backend's git subprocess follows a symlink there with none of
	// go-git's own confinement. Unlike dstFSPath above, removing a symlink
	// here and leaving it absent isn't enough: an empty object store makes
	// git itself refuse the clone as "not a git repository", so a cleared
	// symlink is replaced with a real, empty directory in the same step.
	if err := clearSymlinkedDir(l.clone.root, ".git/objects"); err != nil {
		return plumbing.ZeroHash, err
	}
	// Enumerated rather than hardcoded to "pack" alone: a fan-out bucket only
	// exists once some object has hashed into it, so updateFn can plant a
	// symlink under any name here, including one git itself never created
	// yet. .git/objects is confirmed real above, so this only ever lists
	// what updateFn or a prior lease actually left behind.
	entries, err := fs.ReadDir(l.clone.root.FS(), ".git/objects")
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("listing .git/objects: %w", err)
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		if err := clearSymlinkedDir(l.clone.root, ".git/objects/"+e.Name()); err != nil {
			return plumbing.ZeroHash, err
		}
	}

	// dst is deleted above and removed below on every call, so
	// backend.fetch's grew signal always reports the ref as recreated here,
	// not whether a pack transferred. Counting it would inflate
	// WithMaxFetches past actual object-store growth.
	refspec := fmt.Sprintf("+%s:%s", ref, dst)
	if _, err := l.manager.backend.fetch(ctx, l.clone, l.remoteURL, refspec, dst, 1); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("re-fetching branch %q before push: %w", ref, err)
	}
	// This ref only exists to read the fetch result; clear it so it doesn't
	// linger in .git/refs between calls.
	defer func() {
		if err := l.clone.repo.Storer.RemoveReference(dst); err != nil {
			clog.WarnContextf(ctx, "Removing recheck ref %s: %v", dst, err)
		}
	}()

	currentRef, err := l.clone.repo.Reference(dst, true)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("reading re-fetched branch %q: %w", ref, err)
	}

	leasedSHA := plumbing.NewHash(l.sha)
	if currentRef.Hash() != leasedSHA {
		return plumbing.ZeroHash, fmt.Errorf("%w: branch %q now at %s, leased at %s",
			ErrBranchMoved, ref, currentRef.Hash(), l.sha)
	}
	return leasedSHA, nil
}

// clearSymlinkedDir replaces path with a real, empty directory if it is
// currently a symlink, and leaves it untouched otherwise (including when it
// doesn't exist, which callers that depend on path existing handle on their
// own next read). Unlike a path with no such dependent, such as dstFSPath in
// refuseIfOverwritesOthers, a cleared symlink here is recreated rather than
// left absent: callers use this for directories the clone itself needs
// present, where git would otherwise error out rather than proceed with a
// confined replacement.
func clearSymlinkedDir(root *os.Root, path string) error {
	fi, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking %s for a symlink: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	if err := root.Remove(path); err != nil {
		return fmt.Errorf("clearing symlinked %s: %w", path, err)
	}
	if err := root.Mkdir(path, 0o755); err != nil {
		return fmt.Errorf("recreating %s: %w", path, err)
	}
	return nil
}

func (l *Lease) createFreshBranch(branchName string) (plumbing.ReferenceName, error) {
	if branchName == "" {
		return "", errors.New("branch name cannot be empty")
	}

	refName := plumbing.NewBranchReferenceName(branchName)
	newBranchRef := plumbing.NewHashReference(refName, plumbing.NewHash(l.sha))

	if err := l.clone.repo.Storer.SetReference(newBranchRef); err != nil {
		return "", fmt.Errorf("setting branch reference: %w", err)
	}

	worktree, err := l.clone.repo.Worktree()
	if err != nil {
		return "", fmt.Errorf("getting worktree: %w", err)
	}

	if err := worktree.Checkout(&git.CheckoutOptions{Branch: refName, Keep: true}); err != nil {
		return "", fmt.Errorf("checking out branch: %w", err)
	}

	return refName, nil
}

// stageForCommit stages the changes the commit should include. When the
// commit-scope guard is enabled and the run used the managed edit-tool callback
// layer, it stages only the paths those tools recorded plus modifications to
// tracked files, minus the denylist, leaving gate artifacts uncommitted;
// otherwise it stages every change in the worktree, except that a guard which
// denies workflow edits refuses the commit outright when the worktree holds one
// (see [ErrUnguardedWorkflowEdit]), because this path cannot drop it.
//
// Staging runs once here, single-threaded, just before the commit. WorktreeCallbacks
// deliberately does not stage per write: the executor may run a turn's tool
// callbacks concurrently, and go-git's Worktree.Add rewrites .git/index
// non-atomically (truncate in place, no lock), so concurrent Adds tear the index
// and later reads fail with an "invalid checksum" error.
//
// baseTree is the tree of HEAD captured before the run; the guard compares the
// worktree against it. It is nil on the fallback path, which does not use it.
func (m *Manager) stageForCommit(ctx context.Context, worktree *git.Worktree, scope *commitscope.Scope, baseTree *object.Tree) error {
	if m.commitGuard == nil || !scope.Active() {
		if err := m.refuseUnguardedWorkflowEdits(worktree, scope); err != nil {
			return err
		}
		if err := worktree.AddWithOptions(&git.AddOptions{All: true}); err != nil {
			return fmt.Errorf("staging changes: %w", err)
		}
		return nil
	}

	res, err := commitscope.Stage(ctx, worktree, baseTree, scope, *m.commitGuard)
	if err != nil {
		return fmt.Errorf("staging changes: %w", err)
	}
	if len(res.Staged) == 0 {
		// Every change was an artifact or otherwise denied: nothing to commit.
		return ErrNothingToCommit
	}
	return nil
}

// refuseUnguardedWorkflowEdits fails closed on the whole-tree staging path: when
// the guard denies workflow edits and the run did not declare one, a changed
// workflow or action in the worktree refuses the commit instead of riding into
// it unchecked. Deletions pass, as they do under the denylist: a changed path
// is a deletion only when the file is gone from disk, which is what the
// whole-tree add commits; a staged deletion whose file is back on disk would be
// committed as content, so it is refused.
func (m *Manager) refuseUnguardedWorkflowEdits(worktree *git.Worktree, scope *commitscope.Scope) error {
	if m.commitGuard == nil || !m.commitGuard.DenyWorkflowEdits || scope.WorkflowEditDeclared() {
		return nil
	}
	status, err := worktree.Status()
	if err != nil {
		return fmt.Errorf("reading worktree status: %w", err)
	}
	// Stat through the confined root, so a status path that escapes the
	// worktree cannot redirect the check; such a path fails to stat with an
	// error other than not-exist and is refused.
	root, err := os.OpenRoot(worktree.Filesystem.Root())
	if err != nil {
		return fmt.Errorf("opening worktree root: %w", err)
	}
	defer root.Close()
	for p, st := range status {
		if st.Staging == git.Unmodified && st.Worktree == git.Unmodified {
			continue
		}
		if !commitscope.IsWorkflowPath(filepath.ToSlash(p)) {
			continue
		}
		if _, err := root.Lstat(filepath.FromSlash(p)); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		return fmt.Errorf("%w: %s", ErrUnguardedWorkflowEdit, p)
	}
	return nil
}

// headTree returns the tree of the repository's current HEAD commit, the base the
// commit-scope guard compares the worktree against.
func headTree(repo *git.Repository) (*object.Tree, error) {
	head, err := repo.Head()
	if err != nil {
		return nil, fmt.Errorf("resolving HEAD: %w", err)
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return nil, fmt.Errorf("reading HEAD commit: %w", err)
	}
	return commit.Tree()
}

func (m *Manager) commitChanges(ctx context.Context, repo *git.Repository, scope *commitscope.Scope, baseTree *object.Tree, commitMessage string) (plumbing.Hash, error) {
	worktree, err := repo.Worktree()
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("getting worktree: %w", err)
	}

	status, err := worktree.Status()
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("getting worktree status: %w", err)
	}
	if status.IsClean() {
		return plumbing.ZeroHash, ErrNothingToCommit
	}

	if err := m.stageForCommit(ctx, worktree, scope, baseTree); err != nil {
		return plumbing.ZeroHash, err
	}

	hash, err := worktree.Commit(commitMessage, &git.CommitOptions{
		Author: &object.Signature{
			Name:  m.identity,
			Email: m.authorEmail(),
			When:  time.Now(),
		},
		Signer: m.signer,
	})
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("committing: %w", err)
	}

	return hash, nil
}

// authorEmail returns the commit author email derived from the manager's
// identity, suffixing it with @chainguard.dev when the identity itself
// isn't already an email address.
func (m *Manager) authorEmail() string {
	if strings.Contains(m.identity, "@") {
		return m.identity
	}
	return fmt.Sprintf("%s@chainguard.dev", m.identity)
}

// trustedRemote returns an in-memory git remote pinned to remoteURL, so push and
// fetch resolve their target from it rather than the clone's on-disk .git/config.
// A consumer may expose the lease's working tree (which contains .git/) to
// untrusted code with write access; resolving the target from repo.Config() would
// let a rewritten [remote "origin"] url redirect the operation and leak the access
// token (carried as the BasicAuth password) to an attacker-chosen host.
func trustedRemote(repo *git.Repository, remoteURL string) *gogit.Remote {
	return gogit.NewRemote(repo.Storer, &gitconfig.RemoteConfig{
		Name: "origin",
		URLs: []string{remoteURL},
	})
}

// forcePushBranch force-pushes ref to remoteURL. When requireRemote is
// non-zero, the push carries a RequireRemoteRefs constraint pinning it to
// that SHA (force-with-lease semantics), rejecting the push if the remote's
// current value isn't exactly requireRemote. That closes the window a
// caller's own earlier check (necessarily separate from the push itself)
// cannot: a commit landing between that check and this call still fails the
// push instead of being silently discarded by the plain Force push below.
func (m *Manager) forcePushBranch(ctx context.Context, repo *git.Repository, source string, ref plumbing.ReferenceName, remoteURL string, requireRemote plumbing.Hash) error {
	if remoteURL == "" {
		return errors.New("refusing to push: no trusted remote URL")
	}

	token, err := m.tokenSource.Token()
	if err != nil {
		return fmt.Errorf("getting token: %w", err)
	}

	refSpec := gitconfig.RefSpec(fmt.Sprintf("%s:%s", source, ref.String()))
	pushHeadSHA := source
	if headRef, herr := repo.Reference(ref, true); source == ref.String() && herr == nil {
		pushHeadSHA = headRef.Hash().String()
	}
	clog.InfoContext(ctx, "Force pushing branch", "ref", ref.String(), "head_sha", pushHeadSHA, "remote", remoteURL, "require_remote", requireRemote.String())

	remote := trustedRemote(repo, remoteURL)

	pushOpts := &git.PushOptions{
		RemoteName: "origin",
		Auth: &githttp.BasicAuth{
			Username: "unused-when-using-access-tokens",
			Password: token.AccessToken,
		},
		Force:    true,
		RefSpecs: []gitconfig.RefSpec{refSpec},
	}
	if !requireRemote.IsZero() {
		pushOpts.RequireRemoteRefs = []gitconfig.RefSpec{gitconfig.RefSpec(requireRemote.String() + ":" + ref.String())}
	}

	err = remote.PushContext(ctx, pushOpts)
	switch {
	case errors.Is(err, git.NoErrAlreadyUpToDate):
		clog.InfoContextf(ctx, "Branch already up to date")
		return nil
	case err != nil:
		return classifyPushError(requireRemote, err)
	}

	return nil
}

// classifyPushError maps a force-push failure to ErrBranchMoved, gated on
// requireRemote: isRemoteRefLeaseRejected's markers are generic
// git-receive-pack ref-transaction text (e.g. "cannot lock ref" also covers
// a ref-name conflict or a stale server-side lock), so without the gate a
// fresh branch -- which carries no RequireRemoteRefs constraint to violate --
// could still be misreported as ErrBranchMoved.
func classifyPushError(requireRemote plumbing.Hash, err error) error {
	if !requireRemote.IsZero() && isRemoteRefLeaseRejected(err) {
		return fmt.Errorf("%w: %w", ErrBranchMoved, err)
	}
	return fmt.Errorf("force pushing: %w", err)
}

// isRemoteRefLeaseRejected reports whether err is git-receive-pack (or
// go-git's own client-side check) rejecting a RequireRemoteRefs-constrained
// push because the remote ref no longer matches the required value. Neither
// layer returns a typed error for this, only message text: "required to be"
// is go-git's own client-side RequireRemoteRefs check (remote.go); "incorrect
// old value provided" and "cannot lock ref" are git-receive-pack's
// ref-transaction hook rejecting the server-side compare-and-swap, narrowed
// here to the update (not create/delete) case this package's pushes are.
func isRemoteRefLeaseRejected(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, marker := range []string{"required to be", "incorrect old value provided", "cannot lock ref"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// ID returns a clone ID based on the underlying working tree path.
func (l *Lease) ID() string {
	return filepath.Base(l.clone.path)
}

// Repo returns the underlying git repository for this lease.
func (l *Lease) Repo() *git.Repository {
	return l.clone.repo
}

// WorkingTree returns the absolute path to the lease's working directory.
func (l *Lease) WorkingTree() string {
	return l.clone.path
}

// Root returns the lease's working tree as an [os.Root]. The lease owns it:
// callers must not close it, and it is invalid once Return or Discard is called.
func (l *Lease) Root() *os.Root {
	return l.clone.root
}

// SHA returns the commit hash currently checked out by the lease.
func (l *Lease) SHA() string {
	return l.sha
}

// PathExists reports whether the reconciled resource path exists at the
// checked-out commit.
func (l *Lease) PathExists() bool {
	return l.pathExists
}

// BaseCommit returns the merge-base resolved at lease creation time.
// For PR branch leases this is the parent of the oldest PR commit;
// for default branch leases (depth 1) this is HEAD, producing empty
// change history.
func (l *Lease) BaseCommit() plumbing.Hash {
	return l.baseCommit
}

// Discard deletes the clone instead of returning it to the pool.
//
// Use it in place of [Lease.Return] when the caller has grown the clone's
// object store, for example by deepening its history. Return resets the working
// tree but keeps every object, so the pool would hold that growth. The lease is
// invalid afterwards.
func (l *Lease) Discard() {
	l.manager.discardClone(l.clone)
	l.clone = nil
	l.manager = nil
	l.sha = ""
	l.pathExists = false
}

// Return resets the working tree and places the clone back into the manager's
// pool. Clones that have served the manager's fetch bound are discarded
// instead, so a replacement is cloned fresh on a later lease, as are clones
// returned while the pool already holds its idle bound. A clone the reset
// cannot bring back to a clean tree is discarded as well, and Return reports
// why: one such case is a git repository nested in the tree, which the go-git
// backend's clean keeps even in untracked directories. Once Return succeeds,
// the lease should be considered invalid.
func (l *Lease) Return(ctx context.Context) error {
	if max := l.manager.maxFetches; max > 0 && l.clone.fetches >= max {
		clog.InfoContextf(ctx, "Discarding clone %s after %d fetches", filepath.Base(l.clone.path), l.clone.fetches)
		l.manager.discardClone(l.clone)
		l.clone = nil
		l.manager = nil
		l.sha = ""
		l.pathExists = false
		return nil
	}

	// Reset must survive a canceled reconcile: callers defer Return with the
	// reconcile context, and failing here discards the clone — forcing the
	// full re-clone the pool exists to avoid. WithoutCancel drops the deadline
	// too, so bound it: a CLI-backend reset/clean subprocess that stalls (slow
	// disk, NFS) then fails and discards the clone instead of hanging Return.
	resetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resetTimeout)
	defer cancel()
	if err := l.manager.resetClone(resetCtx, l.clone); err != nil {
		l.manager.discardClone(l.clone)
		l.clone = nil
		return err
	}

	if !l.manager.releaseClone(l.clone) {
		clog.InfoContextf(ctx, "Discarding clone %s: pool holds %d idle clones", filepath.Base(l.clone.path), l.manager.maxIdle)
		l.manager.discardClone(l.clone)
	}
	l.clone = nil
	l.manager = nil
	l.sha = ""
	l.pathExists = false

	return nil
}
