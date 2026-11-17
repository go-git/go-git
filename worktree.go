package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-git/go-billy/v6"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/internal/pathutil"
	"github.com/go-git/go-git/v6/internal/sync"
	giturl "github.com/go-git/go-git/v6/internal/url"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/format/gitignore"
	"github.com/go-git/go-git/v6/plumbing/format/index"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/utils/convert"
	"github.com/go-git/go-git/v6/utils/ioutil"
	"github.com/go-git/go-git/v6/utils/merkletrie"
	"github.com/go-git/go-git/v6/utils/trace"
)

// Worktree errors.
var (
	// ErrWorktreeNotClean is returned when the worktree is not clean.
	ErrWorktreeNotClean = errors.New("worktree is not clean")
	// ErrSubmoduleNotFound is returned when the submodule is not found.
	ErrSubmoduleNotFound = errors.New("submodule not found")
	// ErrUnstagedChanges is returned when the worktree has unstaged changes.
	ErrUnstagedChanges = errors.New("worktree contains unstaged changes")
	// ErrLocalChanges is returned when a reset, checkout or pull would change
	// or remove a file that has local modifications.
	ErrLocalChanges = errors.New("worktree contains local changes that would be overwritten")
	// ErrGitModulesSymlink is returned when .gitmodules is a symlink.
	ErrGitModulesSymlink = errors.New(gitmodulesFile + " is a symlink")
	// ErrNonFastForwardUpdate is returned when a non-fast-forward update is attempted.
	ErrNonFastForwardUpdate = errors.New("non-fast-forward update")
	// ErrRestoreWorktreeOnlyNotSupported is returned when worktree only restore is not supported.
	ErrRestoreWorktreeOnlyNotSupported = errors.New("worktree only is not supported")
	// ErrSparseResetDirectoryNotFound is returned when a sparse-reset directory is not found.
	ErrSparseResetDirectoryNotFound = errors.New("sparse-reset directory not found on commit")
)

// Worktree represents a git worktree.
type Worktree struct {
	// External excludes not found in the repository .gitignore
	Excludes []gitignore.Pattern

	r          *Repository
	filesystem *worktreeFilesystem
}

// Filesystem returns the underlying filesystem for the worktree.
// It bypasses the worktree wrapper's reserved-path and leading-symlink checks.
//
// PlainInit and PlainOpen use a filesystem bound to the worktree root, but
// root containment does not protect an in-root .git directory from direct
// writes or writes through an in-root symlink. Caller-supplied filesystems
// provide their own containment guarantees, which may be none.
//
// Use Checkout or Reset to materialize tree contents with worktree path
// validation and blocking-symlink handling.
func (w *Worktree) Filesystem() billy.Filesystem {
	return w.filesystem.Filesystem
}

// Pull incorporates changes from a remote repository into the current branch.
// Returns nil if the operation is successful, NoErrAlreadyUpToDate if there are
// no changes to be fetched, or an error.
//
// Pull only supports merges where the can be resolved as a fast-forward.
func (w *Worktree) Pull(o *PullOptions) error {
	return w.PullContext(context.Background(), o)
}

// PullContext incorporates changes from a remote repository into the current
// branch. Returns nil if the operation is successful, NoErrAlreadyUpToDate if
// there are no changes to be fetched, or an error.
//
// Pull only supports merges where the can be resolved as a fast-forward.
//
// The provided Context must be non-nil. If the context expires before the
// operation is complete, an error is returned. The context only affects the
// transport operations.
func (w *Worktree) PullContext(ctx context.Context, o *PullOptions) error {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			trace.Performance.Printf("performance: %.9f s: git command: git pull", time.Since(start).Seconds())
		}()
	}

	if err := o.Validate(); err != nil {
		return err
	}

	remote, err := w.r.Remote(o.RemoteName)
	if err != nil {
		return err
	}

	fetchHead, err := remote.fetch(ctx, &FetchOptions{
		RemoteName:    o.RemoteName,
		RemoteURL:     o.RemoteURL,
		Depth:         o.Depth,
		ClientOptions: o.ClientOptions,
		Progress:      o.Progress,
		Force:         o.Force,
	})

	updated := true
	if errors.Is(err, NoErrAlreadyUpToDate) {
		updated = false
	} else if err != nil {
		return err
	}

	ref, err := storer.ResolveReference(fetchHead, o.ReferenceName)
	if err != nil {
		return err
	}

	head, err := w.r.Head()
	if err == nil {
		// if we don't have a shallows list, just ignore it
		shallowList, _ := w.r.Storer.Shallow()

		headAheadOfRef, err := isFastForward(w.r.Storer, ref.Hash(), head.Hash(), shallowList)
		if err != nil {
			return err
		}

		if !updated && headAheadOfRef {
			return NoErrAlreadyUpToDate
		}

		ff, err := isFastForward(w.r.Storer, head.Hash(), ref.Hash(), shallowList)
		if err != nil {
			return err
		}

		if !ff {
			return ErrNonFastForwardUpdate
		}
	}

	if err != nil && !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return err
	}

	if err := w.reset(&ResetOptions{
		Mode:   MergeReset,
		Commit: ref.Hash(),
	}, false); err != nil {
		return err
	}

	// Publish the fetched commit only after the reset succeeds. updateHEAD
	// also creates the current branch when pulling into an unborn HEAD.
	if err := w.updateHEAD(ref.Hash()); err != nil {
		return err
	}

	if o.RecurseSubmodules != NoRecurseSubmodules {
		return w.updateSubmodules(ctx, &SubmoduleUpdateOptions{
			RecurseSubmodules: o.RecurseSubmodules,
			ClientOptions:     o.ClientOptions,
		})
	}

	return nil
}

func (w *Worktree) updateSubmodules(ctx context.Context, o *SubmoduleUpdateOptions) error {
	s, err := w.Submodules()
	if err != nil {
		return err
	}
	o.Init = true
	return s.UpdateContext(ctx, o)
}

// Checkout switch branches or restore working tree files.
func (w *Worktree) Checkout(opts *CheckoutOptions) error {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			trace.Performance.Printf("performance: %.9f s: git command: git checkout", time.Since(start).Seconds())
		}()
	}

	if err := opts.Validate(); err != nil {
		return err
	}

	if opts.Create {
		if err := w.validateNewBranch(opts); err != nil {
			return err
		}
	}

	c, err := w.getCommitFromCheckoutOptions(opts)
	if err != nil {
		return err
	}

	ro := &ResetOptions{
		Commit:     c,
		Mode:       MergeReset,
		SparseDirs: opts.SparseCheckoutDirectories,
	}
	if opts.Force {
		ro.Mode = HardReset
	} else if opts.Keep {
		ro.Mode = SoftReset
	}

	if err := w.reset(ro, false); err != nil {
		return err
	}

	// A failed tree read must not switch HEAD or create a branch. Resetting
	// through the current HEAD would also move the branch we are leaving.
	if opts.Create {
		// The reset can take long enough for another process to create the
		// branch. There is no create-only write, so check once more to narrow
		// the window before overwriting it.
		if err := w.checkBranchAbsent(opts.Branch); err != nil {
			return err
		}
		if err := w.r.Storer.SetReference(plumbing.NewHashReference(opts.Branch, c)); err != nil {
			return err
		}
	}
	if !opts.Hash.IsZero() && !opts.Create {
		return w.setHEADToCommit(c)
	}
	return w.setHEADToBranch(opts.Branch, c)
}

func (w *Worktree) validateNewBranch(opts *CheckoutOptions) error {
	// Git applies its branch-name rules to the shorthand a user types, so
	// recover the shorthand before checking a name that is one. A name that is
	// not under refs/heads/ gets the reference-name rules alone: handing it to
	// ValidateBranchName would splice a second "refs/heads/" in front and
	// judge that instead, which accepts the one-level spellings Validate
	// exists to refuse. That arm is not a second gate — "HEAD" reaches it and
	// passes, because Validate carves HEAD out; what stops it is the existing-
	// reference check below.
	if name, ok := strings.CutPrefix(opts.Branch.String(), plumbing.RefHeadPrefix); ok {
		if err := plumbing.ValidateBranchName(name); err != nil {
			return err
		}
	} else if err := opts.Branch.Validate(); err != nil {
		return err
	}

	if err := w.checkBranchAbsent(opts.Branch); err != nil {
		return err
	}

	if opts.Hash.IsZero() {
		ref, err := w.r.Head()
		if err != nil {
			return err
		}

		opts.Hash = ref.Hash()
	}

	return nil
}

func (w *Worktree) checkBranchAbsent(name plumbing.ReferenceName) error {
	_, err := w.r.Storer.Reference(name)
	if err == nil {
		return fmt.Errorf("a branch named %q already exists", name)
	}
	if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return err
	}
	return nil
}

func (w *Worktree) getCommitFromCheckoutOptions(opts *CheckoutOptions) (plumbing.Hash, error) {
	hash := opts.Hash
	if hash.IsZero() {
		b, err := w.r.Reference(opts.Branch, true)
		if err != nil {
			return plumbing.ZeroHash, err
		}

		hash = b.Hash()
	}

	o, err := w.r.Object(plumbing.AnyObject, hash)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	switch o := o.(type) {
	case *object.Tag:
		if o.TargetType != plumbing.CommitObject {
			return plumbing.ZeroHash, fmt.Errorf("%w: tag target %q", object.ErrUnsupportedObject, o.TargetType)
		}

		return o.Target, nil
	case *object.Commit:
		return o.Hash, nil
	}

	return plumbing.ZeroHash, fmt.Errorf("%w: %q", object.ErrUnsupportedObject, o.Type())
}

func (w *Worktree) setHEADToCommit(commit plumbing.Hash) error {
	head := plumbing.NewHashReference(plumbing.HEAD, commit)
	return w.r.Storer.SetReference(head)
}

func (w *Worktree) setHEADToBranch(branch plumbing.ReferenceName, commit plumbing.Hash) error {
	target, err := w.r.Storer.Reference(branch)
	if err != nil {
		return err
	}

	var head *plumbing.Reference
	if target.Name().IsBranch() {
		head = plumbing.NewSymbolicReference(plumbing.HEAD, target.Name())
	} else {
		head = plumbing.NewHashReference(plumbing.HEAD, commit)
	}

	return w.r.Storer.SetReference(head)
}

// Reset the worktree to a specified state.
func (w *Worktree) Reset(opts *ResetOptions) error {
	// A hard or keep reset reads the whole target, a path-limited one does
	// not.
	readTarget := opts.Mode == KeepReset || (opts.Mode == HardReset && len(opts.Files) == 0)
	if err := w.reset(opts, readTarget); err != nil {
		return err
	}
	return w.setHEADCommit(opts.Commit)
}

// reset updates the index and worktree without changing references. Checkout
// switches HEAD afterward; Reset and Pull move the current branch afterward.
//
// readTarget makes a hard or keep reset read every tree of the target before
// it changes anything, so a missing subtree fails it as it fails `git reset
// --hard`. Forced checkout and restore succeed with a subtree missing that
// the index's cache-tree vouches for, as the Git commands do, so they pass
// false.
func (w *Worktree) reset(opts *ResetOptions, readTarget bool) error {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			trace.Performance.Printf("performance: %.9f s: reset_worktree", time.Since(start).Seconds())
		}()
	}

	if err := opts.Validate(w.r); err != nil {
		return err
	}

	cfg, err := w.r.Config()
	if err != nil {
		return err
	}

	if opts.Mode == MergeReset {
		unstaged, err := w.containsUnstagedChanges(cfg)
		if err != nil {
			return err
		}

		if unstaged {
			return ErrUnstagedChanges
		}
	}

	if opts.Mode == SoftReset {
		return nil
	}

	t, err := w.r.getTreeFromCommitHash(opts.Commit)
	if err != nil {
		return err
	}

	if len(opts.SparseDirs) > 0 && !opts.SkipSparseDirValidation {
		if !treeContainsDirs(t, opts.SparseDirs) {
			return ErrSparseResetDirectoryNotFound
		}
	}

	if readTarget {
		walker := object.NewTreeWalker(t, true, nil)
		for {
			_, _, err := walker.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				walker.Close()
				return err
			}
		}
		walker.Close()
	}

	var trackedChanges merkletrie.Changes
	if opts.Mode == HardReset {
		// The index identifies tracked paths even when the old HEAD tree is
		// unreadable. Capture its diff before resetIndex replaces it, including
		// staged additions that must be removed when absent from the target,
		// and SkipWorktree entries, which the index must be brought to the
		// target for too.
		trackedChanges, err = w.diffTreeWithIndex(t, true)
		if err != nil {
			return err
		}
	}

	if opts.Mode == KeepReset {
		prevTree, err := w.headTree()
		if err != nil {
			return err
		}
		if err := w.checkKeepResetConflicts(prevTree, t, opts.SparseDirs, opts.Files); err != nil {
			return err
		}
		trackedChanges, err = diffTrees(prevTree, t)
		if err != nil {
			return err
		}
	}

	// Mixed resets only update the index.
	if opts.Mode == MixedReset {
		_, err := w.resetIndex(t, opts.SparseDirs, opts.Files, nil)
		return err
	}

	// The diff of the target against every index entry, from which the
	// index is built and the SkipWorktree entries the reset touches are
	// checked. A hard reset's tracked changes are that diff, so it is not
	// computed twice.
	indexChanges := trackedChanges
	if opts.Mode != HardReset {
		if indexChanges, err = w.diffTreeWithIndex(t, true); err != nil {
			return err
		}
	}
	skipChanges := indexChanges
	if opts.Mode == KeepReset {
		skipChanges = changesOfPaths(indexChanges, trackedChanges)
	}
	stored, err := w.r.Storer.Index()
	if err != nil {
		return err
	}
	skipped := skipWorktreeEntries(stored)
	skipUpdates, err := w.checkSkipWorktreeUpToDate(cfg, t, stored, skipped, skipChanges, opts.Files)
	if err != nil {
		return err
	}

	// Merge resets also check out the paths whose index entries changed.
	// As for hard and keep resets below, the index is stored only once the
	// worktree is updated.
	if opts.Mode == MergeReset {
		idx, changedFiles, err := w.buildResetIndex(t, opts.SparseDirs, opts.Files, indexChanges)
		if err != nil {
			return err
		}
		if err := w.updateSkipWorktreePaths(cfg, t, idx, skipped, skipUpdates); err != nil {
			return err
		}
		if len(changedFiles) == 0 {
			return w.storeIndex(idx)
		}
		return w.resetWorktree(cfg, t, idx, changedFiles)
	}

	// Hard and keep resets update the worktree in Git's order: the target
	// index is built first, which validates every path it adds or changes,
	// then the tracked paths the target drops are removed, the files the
	// target adds or changes are written, and only then is the index
	// stored. A target with an invalid path therefore changes nothing, and
	// a write that fails leaves the index and HEAD as they were, so a hard
	// reset can be run again. The tracked deletions come from the old index
	// or HEAD tree, which the stored index still describes until the end.
	idx, _, err := w.buildResetIndex(t, opts.SparseDirs, opts.Files, indexChanges)
	if err != nil {
		return err
	}
	if readTarget && opts.Mode == HardReset {
		// The whole target was read above, so every tree of it exists and the
		// index, now the target, can record them in its cache-tree.
		idx.FillCache(t.Hash)
	}
	if err := w.removeTrackedDeletions(trackedChanges, opts.Files); err != nil {
		return err
	}
	if err := w.updateSkipWorktreePaths(cfg, t, idx, skipped, skipUpdates); err != nil {
		return err
	}
	return w.resetWorktreeToTree(cfg, t, idx, skipped, opts.Files)
}

// treeContainsDirs checks if the given tree contains all the directories.
// if dirs is empty, it returns false.
func treeContainsDirs(tree *object.Tree, dirs []string) bool {
	if len(dirs) == 0 {
		return false
	}

	for _, dir := range dirs {
		entry, err := tree.FindEntry(dir)
		if err != nil {
			return false
		}
		if entry.Mode != filemode.Dir {
			return false
		}
	}

	return true
}

// Restore restores specified files in the working tree or stage with contents from
// a restore source. If a path is tracked but does not exist in the restore
// source, it will be removed to match the source.
//
// If Staged and Worktree are true, then the restore source will be the index.
// If only Staged is true, then the restore source will be HEAD.
// If only Worktree is true or neither Staged nor Worktree are true, will
// result in ErrRestoreWorktreeOnlyNotSupported because restoring the working
// tree while leaving the stage untouched is not currently supported.
//
// Restore with no files specified will return ErrNoRestorePaths.
func (w *Worktree) Restore(o *RestoreOptions) error {
	if err := o.Validate(); err != nil {
		return err
	}

	if o.Staged {
		opts := &ResetOptions{
			Files: o.Files,
		}

		if o.Worktree {
			// If we are doing both Worktree and Staging then it is a hard reset
			opts.Mode = HardReset
		} else {
			// If we are doing just staging then it is a mixed reset
			opts.Mode = MixedReset
		}

		return w.Reset(opts)
	}

	return ErrRestoreWorktreeOnlyNotSupported
}

// resetIndex resets the index to t, SkipWorktree entries included. changes
// is the diff of t against the index, as diffTreeWithIndex(t, true) returns
// it, or nil to compute it.
func (w *Worktree) resetIndex(t *object.Tree, dirs, files []string, changes merkletrie.Changes) ([]string, error) {
	idx, removedFiles, err := w.buildResetIndex(t, dirs, files, changes)
	if err != nil {
		return nil, err
	}
	return removedFiles, w.storeIndex(idx)
}

// buildResetIndex returns the index reset to t, without storing it, and the
// paths it changed. Every path it adds or changes is looked up in t, which
// validates it, so a target that names an invalid path fails here, before
// anything is written.
func (w *Worktree) buildResetIndex(t *object.Tree, dirs, files []string, changes merkletrie.Changes) (*index.Index, []string, error) {
	stored, err := w.r.Storer.Index()
	if err != nil {
		return nil, nil, err
	}
	// Some storages hand out the index they store, so it is copied: a reset
	// that fails before storing its index must leave the stored one as it
	// was.
	idx := copyIndex(stored)

	b := newIndexBuilder(idx)

	if changes == nil {
		if changes, err = w.diffTreeWithIndex(t, true); err != nil {
			return nil, nil, err
		}
	}

	// Index entries are the only record of the sparse-checkout state, which
	// a reset that does not restate dirs leaves untouched, so a rewritten
	// entry keeps its flag.
	skipped := skipWorktreeEntries(stored)

	removedFiles := make([]string, 0, len(changes))
	filesMap := buildFilePathMap(files)
	for _, ch := range changes {
		a, err := ch.Action()
		if err != nil {
			return nil, nil, err
		}

		var name string
		var e *object.TreeEntry

		switch a {
		case merkletrie.Modify, merkletrie.Insert:
			name = ch.To.String()
			e, err = t.FindEntry(name)
			if err != nil {
				return nil, nil, err
			}
		case merkletrie.Delete:
			name = ch.From.String()
		}

		if len(files) > 0 {
			contains := inFiles(filesMap, name)
			if !contains {
				continue
			}
		}

		b.Remove(name)
		removedFiles = append(removedFiles, name)
		if e == nil {
			continue
		}

		_, skip := skipped[name]
		b.Add(&index.Entry{
			Name:         name,
			Hash:         e.Hash,
			Mode:         e.Mode,
			SkipWorktree: skip,
		})
	}

	b.Write(idx)

	if len(dirs) > 0 {
		idx.SkipUnless(dirs)
	}

	return idx, removedFiles, nil
}

// storeIndex stores idx, whose entries the caller changed. A storer may keep
// the index it is given, and a stale cache-tree would tell a later diff that
// a changed directory is not, so every cache-tree entry that no longer
// describes the entries is invalidated first, whether or not the caller did.
func (w *Worktree) storeIndex(idx *index.Index) error {
	idx.PruneCache()
	return w.r.Storer.SetIndex(idx)
}

// skipWorktreeEntries returns idx's SkipWorktree entries by name.
func skipWorktreeEntries(idx *index.Index) map[string]*index.Entry {
	entries := make(map[string]*index.Entry)
	for _, e := range idx.Entries {
		if e.SkipWorktree {
			entries[e.Name] = e
		}
	}
	return entries
}

// checkSkipWorktreeUpToDate refuses a reset to t that changes or removes
// one of the SkipWorktree entries skipped whose path holds something other
// than what the entry records, with [ErrLocalChanges]. go-git's
// skip-worktree entries often carry no stat data, so it compares what the
// path holds. It runs before anything is written, and returns the changes
// to entries whose path holds their recorded content, which the reset
// applies like any tracked path. An entry whose path is absent is changed
// in the index alone: the flag is go-git's only record of the sparse
// checkout, so writing the path would undo it.
func (w *Worktree) checkSkipWorktreeUpToDate(cfg *config.Config, t *object.Tree, stored *index.Index, skipped map[string]*index.Entry, changes merkletrie.Changes, files []string) (merkletrie.Changes, error) {
	if len(skipped) == 0 {
		return nil, nil
	}
	var ignoreCase bool
	if cfg.Raw != nil {
		switch v := strings.ToLower(cfg.Raw.Section("core").Option("ignorecase")); v {
		case "true", "yes", "on":
			ignoreCase = true
		default:
			n, err := strconv.Atoi(v)
			ignoreCase = err == nil && n != 0
		}
	}
	attrs := newCheckinAttributes(w, stored, ignoreCase)

	filesMap := buildFilePathMap(files)
	var update merkletrie.Changes
	for _, ch := range changes {
		if ch.From == nil {
			continue
		}
		name := ch.From.String()
		e, skip := skipped[name]
		if !skip {
			continue
		}
		if len(files) > 0 && !inFiles(filesMap, name) {
			continue
		}
		var present, upToDate bool
		var err error
		if e.Mode == filemode.Submodule {
			present, upToDate, err = w.gitlinkPathReplaceable(t, name)
		} else {
			present, upToDate, err = w.worktreeMatchesEntry(cfg, attrs, e)
		}
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		if !upToDate {
			return nil, fmt.Errorf("%w: %s", ErrLocalChanges, name)
		}
		update = append(update, ch)
	}
	return update, nil
}

// gitlinkPathReplaceable reports whether the path of the gitlink name is
// present in the worktree, and whether a reset to t may change it. A
// submodule may be out of sync with the index, so the path may hold
// anything when t keeps a gitlink there or drops the path, which removes
// only an empty directory. When t puts a file, a symlink or a tree there,
// the path must be an empty directory: anything else is the user's.
func (w *Worktree) gitlinkPathReplaceable(t *object.Tree, name string) (present, ok bool, err error) {
	fi, err := w.filesystem.Lstat(name)
	switch {
	case errors.Is(err, syscall.ENOTDIR) || (os.IsNotExist(err) && w.underNonDirectory(name)):
		return true, false, nil
	case os.IsNotExist(err) || errors.Is(err, errLeadingSymlink):
		return false, false, nil
	case err != nil:
		return false, false, err
	}

	te, err := t.FindEntry(name)
	switch {
	case errors.Is(err, object.ErrEntryNotFound) || errors.Is(err, object.ErrDirectoryNotFound):
		return true, true, nil
	case err != nil:
		return true, false, err
	case te.Mode == filemode.Submodule:
		return true, true, nil
	}
	if !fi.IsDir() {
		return true, false, nil
	}
	entries, err := w.filesystem.ReadDir(name)
	if err != nil {
		return true, false, err
	}
	return true, len(entries) == 0, nil
}

// underNonDirectory reports whether a leading component of name is in the
// worktree but is not a directory. A lookup below a file can fail as
// missing on Windows, where it fails with ENOTDIR elsewhere, so the leading
// components are looked up to tell the two apart.
func (w *Worktree) underNonDirectory(name string) bool {
	for dir := path.Dir(name); dir != "." && dir != "/"; dir = path.Dir(dir) {
		fi, err := w.filesystem.Lstat(dir)
		if err == nil {
			return !fi.IsDir()
		}
	}
	return false
}

// worktreeMatchesEntry reports whether the path of e, which is not a
// gitlink, is present in the worktree, and whether it holds what e
// records: a file of e's type, and of e's executable bit when
// core.fileMode is set, whose contents, or a symlink whose target, hashes
// to e's hash, as written or, under core.autocrlf, with its CRLF line
// endings converted to LF, unless attrs says the line endings are kept for its path.
// A blob holding CRLF itself matches only as written. A path under a
// symlinked directory is not e's, and is reported absent.
func (w *Worktree) worktreeMatchesEntry(cfg *config.Config, attrs *checkinAttributes, e *index.Entry) (present, upToDate bool, err error) {
	fi, err := w.filesystem.Lstat(e.Name)
	switch {
	case errors.Is(err, syscall.ENOTDIR) || (os.IsNotExist(err) && w.underNonDirectory(e.Name)):
		return true, false, nil
	case os.IsNotExist(err) || errors.Is(err, errLeadingSymlink):
		return false, false, nil
	case err != nil:
		return false, false, err
	}

	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		if e.Mode != filemode.Symlink {
			return true, false, nil
		}
		target, err := w.filesystem.Readlink(e.Name)
		if err != nil {
			return true, false, err
		}
		h := plumbing.NewHasher(cfg.Extensions.ObjectFormat, plumbing.BlobObject, int64(len(target)))
		if _, err := io.WriteString(h, target); err != nil {
			return true, false, err
		}
		return true, h.Sum().Equal(e.Hash), nil
	case fi.Mode().IsRegular():
		if e.Mode != filemode.Regular && e.Mode != filemode.Executable && e.Mode != filemode.Deprecated {
			return true, false, nil
		}
		if cfg.Core.FileMode && (fi.Mode()&0o111 != 0) != (e.Mode == filemode.Executable) {
			return true, false, nil
		}
	default:
		return true, false, nil
	}

	got, err := w.hashWorktreeFile(cfg, e.Name, fi.Size(), false)
	if err != nil {
		return true, false, err
	}
	if got.Equal(e.Hash) || !autoCRLF(cfg) {
		return true, got.Equal(e.Hash), nil
	}
	if attrs.keepsCRLF(e.Name) {
		return true, false, nil
	}
	if got, err = w.hashWorktreeFile(cfg, e.Name, fi.Size(), true); err != nil {
		return true, false, err
	}
	return true, got.Equal(e.Hash), nil
}

// hashWorktreeFile returns the blob hash of the file at name, of the given
// size, streaming it. With lf, a text file is hashed with its CRLF line
// endings converted to LF, as Add stores it under core.autocrlf.
func (w *Worktree) hashWorktreeFile(cfg *config.Config, name string, size int64, lf bool) (plumbing.Hash, error) {
	f, err := w.filesystem.Open(name)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	defer func() { _ = f.Close() }()

	h := plumbing.NewHasher(cfg.Extensions.ObjectFormat, plumbing.BlobObject, size)
	var dst io.Writer = h
	if lf {
		var dropped int64
		if dst, dropped, err = toLF(f, h); err != nil {
			return plumbing.ZeroHash, err
		}
		h.Reset(plumbing.BlobObject, size-dropped)
	}
	if _, err := ioutil.CopyBufferPool(dst, f); err != nil {
		return plumbing.ZeroHash, err
	}
	return h.Sum(), nil
}

// updateSkipWorktreePaths applies changes, the changes to the SkipWorktree
// entries skipped whose path holds their recorded content, to the worktree: a
// modified entry's path gets the target's content, and a removed entry's
// path is removed, as for any tracked path. The entries keep their flag,
// and idx, the index being reset, gets the stat data of each file written,
// so Git does not take it for a local change. A removed path is also
// removed by the reset's pass over the tracked deletions; removing it here
// keeps this pass complete on its own, and the second removal finds
// nothing.
func (w *Worktree) updateSkipWorktreePaths(cfg *config.Config, t *object.Tree, idx *index.Index, skipped map[string]*index.Entry, changes merkletrie.Changes) error {
	if len(changes) == 0 {
		return nil
	}
	fs, closeFS := w.reusableRootFS()
	defer closeFS()

	for _, ch := range changes {
		a, err := ch.Action()
		if err != nil {
			return err
		}
		name := ch.From.String()
		old := skipped[name]
		switch a {
		case merkletrie.Delete:
			if err := rmEntryAndDirsIfEmpty(fs, name, old.Mode); err != nil {
				return err
			}
		case merkletrie.Modify:
			e, err := t.FindEntry(name)
			if err != nil {
				return err
			}
			if e.Mode == filemode.Submodule {
				// A gitlink's path is a directory go-git leaves to the
				// submodule. A file the entry recorded is replaced by
				// one, as a checkout of the gitlink would create it.
				if old.Mode == filemode.Submodule {
					continue
				}
				if err := fs.Remove(name); err != nil && !os.IsNotExist(err) {
					return err
				}
				mode, err := e.Mode.ToOSFileMode()
				if err != nil {
					return err
				}
				if err := fs.MkdirAll(name, mode); err != nil {
					return err
				}
				continue
			}
			if err := fs.Remove(name); err != nil && !os.IsNotExist(err) {
				return err
			}
			f, err := t.File(name)
			if err != nil {
				return err
			}
			if _, err := w.checkoutFile(cfg, fs, f); err != nil {
				return err
			}
			if err := recordStat(fs, idx, name); err != nil {
				return err
			}
		}
	}
	return nil
}

// recordStat sets the stat data of idx's entry for name from the file at
// name, as addIndexFromFile does for the entries it adds.
func recordStat(fs billy.Filesystem, idx *index.Index, name string) error {
	e, err := idx.Entry(name)
	if err != nil {
		return err
	}
	fi, err := fs.Lstat(name)
	if err != nil {
		return err
	}
	e.ModifiedAt = fi.ModTime()
	e.Size = uint32(fi.Size())
	if fillSystemInfo != nil {
		fillSystemInfo(e, fi.Sys())
	}
	return nil
}

// copyIndex returns a copy of idx whose entries can be changed without
// changing those of idx.
func copyIndex(idx *index.Index) *index.Index {
	c := *idx
	if idx.Cache != nil {
		// The copy is changed, after which the cache-tree has to be pruned
		// as the one stored with it.
		c.Cache = &index.Tree{Entries: slices.Clone(idx.Cache.Entries)}
	}
	c.Entries = make([]*index.Entry, len(idx.Entries))
	for i, e := range idx.Entries {
		ec := *e
		c.Entries[i] = &ec
	}
	return &c
}

// inFiles checks if the given file is in the list of files. The incoming filepaths in files should be cleaned before calling this function.
func inFiles(files map[string]struct{}, v string) bool {
	v = filepath.Clean(v)
	_, exists := files[v]
	return exists
}

// headTree returns the tree for the current HEAD commit.
// Returns nil, nil if there is no HEAD yet (e.g. an unborn branch).
func (w *Worktree) headTree() (*object.Tree, error) {
	head, err := w.r.Head()
	if err != nil {
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			return nil, nil
		}
		return nil, err
	}
	c, err := w.r.CommitObject(head.Hash())
	if err != nil {
		return nil, err
	}
	return c.Tree()
}

// checkKeepResetConflicts implements the safety check for KeepReset
// (git reset --keep): it aborts if any file that would be modified by the
// reset has local staged or unstaged modifications in the worktree.
//
// Two categories of "touched" paths are checked:
//
//  1. Files that differ between fromTree and toTree (filtered by files when
//     non-empty). Among these, paths that will be *written* to disk (Insert or
//     Modify) are additionally checked for untracked-overwrite collisions.
//
//  2. When sparseDirs is non-empty: currently-on-disk tracked files that will
//     become SkipWorktree because their path is no longer under any of the new
//     sparse directories. Step 3 of resetWorktreeToTree removes them from disk,
//     so KeepReset must refuse if they carry local modifications.
func (w *Worktree) checkKeepResetConflicts(fromTree, toTree *object.Tree, sparseDirs, files []string) error {
	changes, err := diffTrees(fromTree, toTree)
	if err != nil {
		return err
	}

	filesMap := buildFilePathMap(files)

	// touched: all paths that the reset will affect (checked for local mods).
	// writtenPaths: subset of touched that will be written to disk (Insert /
	// Modify). An untracked file at such a path would be silently overwritten,
	// which KeepReset must refuse — matching git reset --keep behaviour.
	touched := make(map[string]struct{})
	writtenPaths := make(map[string]struct{})

	for _, ch := range changes {
		// Canonical path for the files-filter: prefer To (Insert/Modify),
		// fall back to From (Delete).
		var name string
		if ch.To != nil {
			name = ch.To.String()
		} else {
			name = ch.From.String()
		}
		if len(files) > 0 && !inFiles(filesMap, name) {
			continue
		}
		if ch.From != nil {
			touched[ch.From.String()] = struct{}{}
		}
		if ch.To != nil {
			touched[ch.To.String()] = struct{}{}
			writtenPaths[ch.To.String()] = struct{}{}
		}
	}

	// When SparseDirs is changing, any currently-on-disk tracked file that
	// falls outside the new sparse set will be removed from disk by step 3 of
	// resetWorktreeToTree. KeepReset must refuse if such a file has local mods.
	if len(sparseDirs) > 0 {
		idx, err := w.r.Storer.Index()
		if err != nil {
			return err
		}
		for _, e := range idx.Entries {
			if e.SkipWorktree {
				continue // already excluded from the worktree
			}
			if len(files) > 0 && !inFiles(filesMap, e.Name) {
				continue
			}
			included := false
			for _, dir := range sparseDirs {
				if strings.HasPrefix(e.Name, dir+"/") || e.Name == dir {
					included = true
					break
				}
			}
			if !included {
				touched[e.Name] = struct{}{}
			}
		}
	}

	if len(touched) == 0 {
		return nil
	}

	// Check worktree status for local modifications on touched paths.
	status, err := w.Status()
	if err != nil {
		return err
	}
	for path, st := range status {
		if _, willChange := touched[path]; !willChange {
			continue
		}
		// Tracked file with staged or unstaged local changes → conflict.
		if (st.Staging != Unmodified && st.Staging != Untracked) ||
			(st.Worktree != Unmodified && st.Worktree != Untracked) {
			return fmt.Errorf("%w: %s", ErrLocalChanges, path)
		}
		// Untracked file at a path that will be written to disk → the reset
		// would silently overwrite it, which KeepReset must refuse.
		if st.Staging == Untracked && st.Worktree == Untracked {
			if _, willWrite := writtenPaths[path]; willWrite {
				return fmt.Errorf("%w: %s", ErrLocalChanges, path)
			}
		}
	}
	return nil
}

// removeTrackedDeletions removes from the worktree the tracked paths that
// changes deletes, restricted to files when it is not empty. Each is removed
// as a single entry: a directory that is not empty is left in place. changes
// must be computed before resetting the index: HardReset compares the old
// index with the target tree; KeepReset compares the old HEAD tree with it.
//
// The removal is selected by the mode of the entry being removed, as Git
// takes it from the index entry it unlinks[1]: the stored index's entry, which
// still describes the old state, or unknownMode for a path it lacks. For a
// conflict that is its lowest stage, the one Git's reset keeps when it drops
// an unmerged path to stage 0[2].
//
// [1]: https://github.com/git/git/blob/v2.54.0/entry.c#L595-L613
// [2]: https://github.com/git/git/blob/v2.54.0/read-cache.c#L3403-L3430
func (w *Worktree) removeTrackedDeletions(changes merkletrie.Changes, files []string) error {
	filesMap := buildFilePathMap(files)

	fs, closeFS := w.reusableRootFS()
	defer closeFS()

	// The stored index's entries, by name, read on the first deletion. A
	// lookup per deletion in the index itself would scan its entries.
	var entries map[string]*index.Entry
	for _, ch := range changes {
		a, err := ch.Action()
		if err != nil {
			return err
		}
		if a != merkletrie.Delete {
			continue
		}
		name := ch.From.String()
		if len(files) > 0 && !inFiles(filesMap, name) {
			continue
		}
		if entries == nil {
			entries, err = w.storedEntries()
			if err != nil {
				return err
			}
		}
		mode := unknownMode
		if e, ok := entries[name]; ok {
			mode = e.Mode
		}
		if err := rmEntryAndDirsIfEmpty(fs, name, mode); err != nil {
			return err
		}
	}
	return nil
}

// storedEntries returns the stored index's entries by name. A path with several
// stages maps to its lowest, the one Git keeps when it drops an unmerged path
// to stage 0.
func (w *Worktree) storedEntries() (map[string]*index.Entry, error) {
	idx, err := w.r.Storer.Index()
	if err != nil {
		return nil, err
	}
	entries := make(map[string]*index.Entry, len(idx.Entries))
	for _, e := range idx.Entries {
		if seen, ok := entries[e.Name]; !ok || e.Stage < seen.Stage {
			entries[e.Name] = e
		}
	}
	return entries, nil
}

// resetWorktreeToTree writes the contents of idx, the index a reset built
// for toTree, to the worktree, after removeTrackedDeletions has removed what
// the target drops, and then stores idx.
//
// Untracked paths absent from the target are preserved. SkipWorktree entries
// are removed separately because they are excluded from the worktree diff;
// those in wasSkipped, the stored index's, are left alone.
// A nonempty files slice restricts updates to the selected paths.
func (w *Worktree) resetWorktreeToTree(cfg *config.Config, toTree *object.Tree, idx *index.Index, wasSkipped map[string]*index.Entry, files []string) error {
	filesMap := buildFilePathMap(files)

	fs, closeFS := w.reusableRootFS()
	defer closeFS()

	// Step 2: write files that are in the new index but missing or stale
	// in the worktree. We use diffStagingWithWorktree(reverse=true) which
	// gives Insert for "in index, not on disk" and Modify for "differs".
	// Delete means "on disk, not in index" = untracked → always skip.
	// Note: SkipWorktree entries are invisible to the merkletrie diff;
	// they are cleaned up in step 3 below.
	//
	// excludeIgnoredChanges=true engages the filesystem walker's
	// IgnoreScope so untracked entries inside gitignored directories are
	// pruned at enumeration time rather than walked and then dropped as
	// Delete actions. The observable result is unchanged because Delete
	// actions are skipped by the loop below; the matcher only avoids the
	// pointless lstat of every file under directories like node_modules.
	worktreeChanges, err := w.diffIndexWithWorktree(cfg, idx, true, true)
	if err != nil {
		return err
	}

	b := newIndexBuilder(idx)

	for _, ch := range worktreeChanges {
		a, err := ch.Action()
		if err != nil {
			return err
		}
		if a == merkletrie.Delete {
			// In the reverse diff, Delete means the file exists on disk but is
			// absent from the index node tree. SkipWorktree entries are marked
			// skip=true in the merkletrie and never appear here; they are removed
			// in step 3 below. A Delete action here therefore always means the
			// file is truly untracked — preserve it.
			continue
		}

		if len(files) > 0 {
			file := ch.To.String()
			if !inFiles(filesMap, file) {
				continue
			}
		}

		if err := w.checkoutChange(cfg, fs, ch, toTree, b, unknownMode); err != nil {
			return err
		}
	}

	// Step 3: remove the files of the entries this reset excludes from the
	// sparse checkout. The worktree diff leaves SkipWorktree entries out, so they never
	// appear as Delete actions in step 2. An entry that was SkipWorktree
	// before the reset is left alone: the reset already checked and updated
	// the ones it changes, and the paths of the others stay as they are.
	for _, e := range idx.Entries {
		if !e.SkipWorktree {
			continue
		}
		if _, was := wasSkipped[e.Name]; was {
			continue
		}
		if len(files) > 0 && !inFiles(filesMap, e.Name) {
			continue
		}
		if _, statErr := fs.Lstat(e.Name); os.IsNotExist(statErr) {
			continue
		}
		if err := rmEntryAndDirsIfEmpty(fs, e.Name, e.Mode); err != nil {
			return err
		}
	}

	b.Write(idx)
	return w.storeIndex(idx)
}

// resetWorktree updates the worktree to match idx, the index a merge reset
// built, and then stores idx. files restricts the operation to the named
// paths; nil means all files.
//
// excludeIgnoredChanges is intentionally false here. The caller is
// MergeReset, and files contains paths that buildResetIndex just changed
// in idx. A tracked-but-gitignored path that was removed
// from the index in this same Reset is no longer in idxMap, so the
// noder's IgnoreScope would prune it from the walk and the Delete
// action needed to remove it from disk would never be emitted.
func (w *Worktree) resetWorktree(cfg *config.Config, t *object.Tree, idx *index.Index, files []string) error {
	changes, err := w.diffIndexWithWorktree(cfg, idx, true, false)
	if err != nil {
		return err
	}

	b := newIndexBuilder(idx)

	fs, closeFS := w.reusableRootFS()
	defer closeFS()

	var entries map[string]*index.Entry
	filesMap := buildFilePathMap(files)
	for _, ch := range changes {
		if len(files) > 0 {
			file := ""
			if ch.From != nil {
				file = ch.From.String()
			} else if ch.To != nil {
				file = ch.To.String()
			}

			if file == "" {
				continue
			}

			contains := inFiles(filesMap, file)
			if !contains {
				continue
			}
		}

		removedMode := unknownMode
		if a, err := ch.Action(); err == nil && a == merkletrie.Delete {
			if entries == nil {
				entries, err = w.storedEntries()
				if err != nil {
					return err
				}
			}
			if e, ok := entries[ch.From.String()]; ok {
				removedMode = e.Mode
			}
		}

		if err := w.checkoutChange(cfg, fs, ch, t, b, removedMode); err != nil {
			return err
		}
	}

	b.Write(idx)
	return w.storeIndex(idx)
}

func (w *Worktree) checkoutChange(cfg *config.Config, fs *worktreeFilesystem, ch merkletrie.Change, t *object.Tree, idx *indexBuilder, removedMode filemode.FileMode) error {
	a, err := ch.Action()
	if err != nil {
		return err
	}

	var e *object.TreeEntry
	var name string
	var isSubmodule bool

	switch a {
	case merkletrie.Modify, merkletrie.Insert:
		name = ch.To.String()
		// FindEntry validates name via pathutil.ValidTreePath, so a
		// dangerous tree-derived path is refused at the lookup
		// boundary before we materialise anything.
		e, err = t.FindEntry(name)
		if err != nil {
			return err
		}

		isSubmodule = e.Mode == filemode.Submodule
	case merkletrie.Delete:
		// These names come from the filesystem-vs-index diff. Apply the
		// configured worktree gate. Tree-derived deletes use the same
		// helper in resetWorktreeToTree.
		//
		// resetWorktree is the only caller that reaches this, for a merge
		// reset, and passes the stored index entry's mode. A file standing at
		// an uninitialised submodule's gitlink hashes as the gitlink, so the
		// reset is not refused for it and the mode keeps it.
		return rmEntryAndDirsIfEmpty(fs, ch.From.String(), removedMode)
	}

	if isSubmodule {
		return w.checkoutChangeSubmodule(fs, name, a, e, idx)
	}

	return w.checkoutChangeRegularFile(cfg, fs, name, a, t, e, idx)
}

func (w *Worktree) containsUnstagedChanges(cfg *config.Config) (bool, error) {
	ch, err := w.diffStagingWithWorktree(cfg, false, true)
	if err != nil {
		return false, err
	}

	for _, c := range ch {
		a, err := c.Action()
		if err != nil {
			return false, err
		}

		if a == merkletrie.Insert {
			continue
		}

		return true, nil
	}

	return false, nil
}

func (w *Worktree) setHEADCommit(commit plumbing.Hash) error {
	head, err := w.r.Reference(plumbing.HEAD, false)
	if err != nil {
		return err
	}

	if head.Type() == plumbing.HashReference {
		head = plumbing.NewHashReference(plumbing.HEAD, commit)
		return w.r.Storer.SetReference(head)
	}

	branch, err := w.r.Reference(head.Target(), false)
	if err != nil {
		return err
	}

	if !branch.Name().IsBranch() {
		return fmt.Errorf("invalid HEAD target should be a branch, found %s", branch.Type())
	}

	branch = plumbing.NewHashReference(branch.Name(), commit)
	return w.r.Storer.SetReference(branch)
}

func (w *Worktree) checkoutChangeSubmodule(fs *worktreeFilesystem,
	name string,
	a merkletrie.Action,
	e *object.TreeEntry,
	idx *indexBuilder,
) error {
	switch a {
	case merkletrie.Modify:
		sub, err := w.Submodule(name)
		if err != nil {
			return err
		}

		if !sub.initialized {
			return nil
		}

		return w.addIndexFromTreeEntry(name, e, idx)
	case merkletrie.Insert:
		mode, err := e.Mode.ToOSFileMode()
		if err != nil {
			return err
		}

		if err := w.clearBlockingSymlinks(fs, name); err != nil {
			return err
		}

		if err := fs.MkdirAll(name, mode); err != nil {
			return err
		}

		return w.addIndexFromTreeEntry(name, e, idx)
	}

	return nil
}

func (w *Worktree) checkoutChangeRegularFile(cfg *config.Config,
	fs *worktreeFilesystem,
	name string,
	a merkletrie.Action,
	t *object.Tree,
	e *object.TreeEntry,
	idx *indexBuilder,
) error {
	switch a {
	case merkletrie.Modify:
		idx.Remove(name)

		// to apply perm changes the file is deleted, billy doesn't implement
		// chmod
		if err := fs.Remove(name); err != nil {
			return err
		}

		fallthrough
	case merkletrie.Insert:
		f, err := t.File(name)
		if err != nil {
			return err
		}

		fi, err := w.checkoutFile(cfg, fs, f)
		if err != nil {
			return err
		}

		return w.addIndexFromFile(name, e.Hash, fi, idx)
	}

	return nil
}

// clearBlockingSymlinks removes a symlink that is in the way of
// materialising name, so the checkout writes a real entry in its place
// instead of following the link out of the worktree. Two cases:
//
//   - a leading directory component that is a symlink (e.g. "s" while
//     writing "s/config", where "s" links to ".git"): OpenFile/MkdirAll
//     would traverse it, so the write would land under the link's target.
//   - the final component itself being a symlink (e.g. writing "s" while
//     "s" links to ".git/config"): OpenFile with O_TRUNC, or Symlink,
//     would follow/replace through it and clobber the target.
//
// A symlink can never be a legitimate parent of, or the destination for,
// a tracked entry, so removing it is always correct. This mirrors upstream
// Git's forced checkout, which unlinks a blocking symlink in the leading
// path (create_directories) and unlinks an existing entry before
// write_entry.
// https://github.com/git/git/blob/v2.54.0/entry.c#L50
func (w *Worktree) clearBlockingSymlinks(fs *worktreeFilesystem, name string) error {
	var dirs []string
	for dir := filepath.Dir(name); dir != "." && dir != "" && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
	}
	// Leading components, shallowest-first: removing the shallowest symlink
	// invalidates every component beneath it, so a single removal is enough.
	for _, dir := range slices.Backward(dirs) {
		fi, err := fs.Lstat(dir)
		if err != nil {
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fs.Remove(dir)
		}
	}
	// Final component: an existing symlink here would be followed by the
	// subsequent OpenFile/Symlink/MkdirAll, so replace it.
	if fi, err := fs.Lstat(name); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fs.Remove(name)
	}
	return nil
}

func (w *Worktree) checkoutFile(cfg *config.Config, fs *worktreeFilesystem, f *object.File) (fi os.FileInfo, err error) {
	// checkoutFile is the materialisation boundary for tracked entries.
	// Remove any blocking symlink first so the subsequent OpenFile or
	// Symlink call writes the entry itself instead of following a planted
	// final-component link in the underlying filesystem.
	if err := w.clearBlockingSymlinks(fs, f.Name); err != nil {
		return nil, err
	}

	mode, err := f.Mode.ToOSFileMode()
	if err != nil {
		return nil, err
	}

	if mode&os.ModeSymlink != 0 {
		return w.checkoutFileSymlink(fs, f)
	}

	dstFile, err := fs.OpenFile(f.Name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm())
	if err != nil {
		return nil, err
	}
	defer ioutil.CheckClose(dstFile, &err)

	if err := w.copyObjectToWorktree(cfg, f, dstFile); err != nil {
		return nil, err
	}

	fi, err = dstFile.Stat()
	return fi, err
}

func (w *Worktree) copyObjectToWorktree(cfg *config.Config, object *object.File, file billy.File) (err error) {
	var src io.ReadCloser
	var dst io.Writer = file

	src, err = object.Reader()
	if err != nil {
		return err
	}
	defer ioutil.CheckClose(src, &err)

	if cfg.Core.AutoCRLF == "true" {
		br := sync.GetBufioReader(src)
		defer sync.PutBufioReader(br)

		stat, err := convert.GetStat(br)
		if err != nil {
			return err
		}

		src, err = object.Reader()
		if err != nil {
			return err
		}
		defer ioutil.CheckClose(src, &err)

		if !stat.IsBinary() {
			dst = convert.NewCRLFWriter(dst)
		}
	}

	_, err = ioutil.CopyBufferPool(dst, src)
	return err
}

func (w *Worktree) checkoutFileSymlink(fs *worktreeFilesystem, f *object.File) (fi os.FileInfo, err error) {
	// .gitmodules symlink rejection (and its NTFS / HFS variants) is
	// enforced by the worktreeFilesystem wrapper's Symlink method via
	// validSymlinkName. See https://github.com/git/git/commit/10ecfa7
	// for the upstream rationale.

	from, err := f.Reader()
	if err != nil {
		return nil, err
	}

	defer ioutil.CheckClose(from, &err)

	bytes, err := io.ReadAll(from)
	if err != nil {
		return nil, err
	}

	err = fs.Symlink(string(bytes), f.Name)

	// On windows, this might fail.
	// Follow Git on Windows behavior by writing the link as it is.
	if err != nil && isSymlinkWindowsNonAdmin(err) {
		mode, _ := f.Mode.ToOSFileMode()

		to, err := fs.OpenFile(f.Name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm())
		if err != nil {
			return nil, err
		}

		defer ioutil.CheckClose(to, &err)

		if _, err = to.Write(bytes); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	return fs.Lstat(f.Name)
}

func (w *Worktree) addIndexFromTreeEntry(name string, f *object.TreeEntry, idx *indexBuilder) error {
	idx.Remove(name)
	idx.Add(&index.Entry{
		Hash: f.Hash,
		Name: name,
		Mode: filemode.Submodule,
	})
	return nil
}

func (w *Worktree) addIndexFromFile(name string, h plumbing.Hash, fi os.FileInfo, idx *indexBuilder) error {
	idx.Remove(name)

	mode, err := filemode.NewFromOSFileMode(fi.Mode())
	if err != nil {
		return err
	}

	e := &index.Entry{
		Hash:       h,
		Name:       name,
		Mode:       mode,
		ModifiedAt: fi.ModTime(),
		Size:       uint32(fi.Size()),
	}

	// if the FileInfo.Sys() comes from os the ctime, dev, inode, uid and gid
	// can be retrieved, otherwise this doesn't apply
	if fillSystemInfo != nil {
		fillSystemInfo(e, fi.Sys())
	}
	idx.Add(e)
	return nil
}

func (r *Repository) getTreeFromCommitHash(commit plumbing.Hash) (*object.Tree, error) {
	c, err := r.CommitObject(commit)
	if err != nil {
		return nil, err
	}

	return c.Tree()
}

var fillSystemInfo func(e *index.Entry, sys any)

const gitmodulesFile = ".gitmodules"

// Submodule returns the submodule with the given name
func (w *Worktree) Submodule(name string) (*Submodule, error) {
	l, err := w.Submodules()
	if err != nil {
		return nil, err
	}

	for _, m := range l {
		if m.Config().Name == name {
			return m, nil
		}
	}

	return nil, ErrSubmoduleNotFound
}

// resolveModuleURL resolves relative URLs based on the originURL.
// The moduleURL is returned verbatim when originURL is empty or moduleURL is an absolute URL.
func resolveModuleURL(originURL, moduleURL string) (string, error) {
	if originURL == "" {
		return moduleURL, nil
	}
	if !strings.HasPrefix(moduleURL, "../") && !strings.HasPrefix(moduleURL, "./") {
		return moduleURL, nil
	}
	if !giturl.MatchesScheme(originURL) && giturl.MatchesScpLike(originURL) {
		if user, host, p, ok := giturl.FindScpLikeComponents(originURL); ok {
			p = path.Join(p, moduleURL)
			if user != "" {
				user += "@"
			}
			// The SCP-like form has no port: everything after the
			// first `:` is the path, so it is rebuilt verbatim. The
			// host keeps any brackets it was written with, which is
			// what makes an IPv6 literal parse the same way again.
			return fmt.Sprintf("%s%s:%s", user, host, p), nil
		}
	}
	base, err := url.Parse(originURL)
	if err != nil {
		return "", err
	}
	base.Path = path.Join(base.Path, moduleURL)
	return base.String(), nil
}

// Submodules returns all the available submodules
func (w *Worktree) Submodules() (Submodules, error) {
	cfg, err := w.r.Config()
	if err != nil {
		return nil, err
	}

	return w.submodulesWithConfig(cfg)
}

// submodulesWithConfig returns all the available submodules using an already-loaded config.
func (w *Worktree) submodulesWithConfig(cfg *config.Config) (Submodules, error) {
	l := make(Submodules, 0)
	m, err := w.readGitmodulesFile()
	if err != nil || m == nil {
		return l, err
	}

	var originURL string
	if origin, err := w.r.Remote(DefaultRemoteName); err == nil {
		if origin.c != nil && len(origin.c.URLs) > 0 {
			originURL = origin.c.URLs[0]
		}
	}

	for _, s := range m.Submodules {
		sub := w.newSubmodule(s, cfg.Submodules[s.Name])
		subCfg := sub.Config()
		resolvedURL, err := resolveModuleURL(originURL, subCfg.URL)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve submodule URL %q: %w", s.URL, err)
		}
		subCfg.URL = resolvedURL
		l = append(l, sub)
	}

	return l, nil
}

func (w *Worktree) newSubmodule(fromModules, fromConfig *config.Submodule) *Submodule {
	m := &Submodule{w: w}
	m.initialized = fromConfig != nil

	if !m.initialized {
		m.c = fromModules
		return m
	}

	m.c = fromConfig
	m.c.Path = fromModules.Path
	return m
}

func (w *Worktree) isSymlink(path string) bool {
	if s, err := w.filesystem.Lstat(path); err == nil {
		return s.Mode()&os.ModeSymlink != 0
	}
	return false
}

func (w *Worktree) readGitmodulesFile() (*config.Modules, error) {
	if w.isSymlink(gitmodulesFile) {
		return nil, ErrGitModulesSymlink
	}

	f, err := w.filesystem.Open(gitmodulesFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}

		return nil, err
	}

	defer func() { _ = f.Close() }()
	input, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}

	m := config.NewModules()
	if err := m.Unmarshal(input); err != nil {
		return nil, err
	}

	return m, nil
}

// Clean the worktree by removing untracked files.
// An empty dir could be removed - this is what  `git clean -f -d .` does.
func (w *Worktree) Clean(opts *CleanOptions) error {
	s, err := w.Status()
	if err != nil {
		return err
	}
	cfg, err := w.r.Config()
	if err != nil {
		return err
	}

	// Like Status, Clean works on the names it lists, so it uses the
	// worktree filesystem directly, and removes an untracked directory
	// named like a .git alias, such as git~1, as Git does. Every removal
	// still refuses a path through a symlink, as the worktree filesystem
	// does, so a directory swapped for a link after it was listed is
	// not followed.
	root := ""
	files, err := w.filesystem.walkFilesystem().ReadDir(root)
	if err != nil {
		return err
	}

	guard := cleanGuard{ignoreCase: cfg.Core.IgnoreCase, gitDirs: w.gitDirInfos(), fs: w.filesystem.walkFilesystem()}
	return w.doClean(s, opts, guard, root, files)
}

// cleanGuard decides which listed entries Clean leaves alone because they
// may be the repository's own Git directory.
//
// Git skips .git, and under core.ignorecase .git in any case [1]. With
// core.ignorecase false, Git lists an untracked .GIT and `git clean -fd`
// removes it, even where a case-insensitive filesystem makes it the
// repository's own directory. Clean diverges from Git in three ways so it
// can never remove that directory:
//
//   - with core.ignorecase unset, it skips .git in any case. Git's init
//     sets the key on a case-insensitive filesystem; go-git's does not, so
//     unset says nothing about the filesystem.
//   - it skips any directory that is the storer's Git directory or, for a
//     linked worktree, its common directory, compared with os.SameFile,
//     whatever its name and the setting say. This needs a storer that
//     exposes an operating system filesystem; on others, such as memfs,
//     only the name rules apply.
//   - it skips a directory named like .git in another case, or as HFS+
//     folds it, when <dir>/.git resolves although the listing has no such
//     entry: a case-insensitive filesystem's view of a nested repository
//     spelled .GIT, which Git keeps.
//
// Status follows Git and lists such a directory's files as untracked.
//
// [1]: https://github.com/git/git/blob/v2.54.0/dir.c#L2439
type cleanGuard struct {
	ignoreCase config.OptBool
	gitDirs    []os.FileInfo
	fs         billy.Filesystem
}

func (g cleanGuard) skip(dir string, e fs.DirEntry, siblings []fs.DirEntry) bool {
	name := e.Name()
	if isGitDirName(name, g.ignoreCase.IsTrue() || !g.ignoreCase.IsSet()) {
		return true
	}
	if !e.IsDir() {
		return false
	}
	fi, err := e.Info()
	if err != nil {
		return false
	}
	if isGitDirName(name, true) || pathutil.IsHFSDotGit(name) {
		if g.foldsToLiteralGit(dir, siblings) {
			return true
		}
	}
	for _, d := range g.gitDirs {
		if os.SameFile(fi, d) {
			return true
		}
	}
	return false
}

// foldsToLiteralGit reports whether <dir>/.git exists although the listing of
// dir has no entry of that exact name, which only a case-insensitive
// filesystem allows. The filesystem's file information cannot be compared
// with os.SameFile, as billy wraps it.
func (g cleanGuard) foldsToLiteralGit(dir string, siblings []fs.DirEntry) bool {
	if slices.ContainsFunc(siblings, func(s fs.DirEntry) bool { return s.Name() == GitDirName }) {
		return false
	}
	fi, err := g.fs.Lstat(filepath.Join(dir, GitDirName))
	return err == nil && fi.IsDir()
}

// gitDirInfos returns the file information of the storer's Git directory
// and, for a linked worktree, of its common directory. It returns nothing
// for a storer that does not expose a filesystem, and leaves out a
// directory that cannot be read.
func (w *Worktree) gitDirInfos() []os.FileInfo {
	s, ok := w.r.Storer.(interface{ Filesystem() billy.Filesystem })
	if !ok || s.Filesystem() == nil {
		return nil
	}
	fss := []billy.Filesystem{s.Filesystem()}
	if c, ok := s.Filesystem().(interface{ CommonFilesystem() billy.Filesystem }); ok && c.CommonFilesystem() != nil {
		fss = append(fss, c.CommonFilesystem())
	}
	var infos []os.FileInfo
	for _, fs := range fss {
		if fi, err := fs.Stat("."); err == nil {
			infos = append(infos, fi)
		}
	}
	return infos
}

func (w *Worktree) doClean(status Status, opts *CleanOptions, guard cleanGuard, dir string, files []fs.DirEntry) error {
	wfs := w.filesystem.walkFilesystem()
	for _, fi := range files {
		if guard.skip(dir, fi, files) {
			continue
		}

		// relative path under the root
		path := filepath.Join(dir, fi.Name())
		if fi.IsDir() {
			if !opts.Dir {
				continue
			}

			subfiles, err := wfs.ReadDir(path)
			if err != nil {
				return err
			}
			err = w.doClean(status, opts, guard, path, subfiles)
			if err != nil {
				return err
			}
		} else if status.IsUntracked(path) {
			if err := w.filesystem.validNoLeadingSymlink(path); err != nil {
				return err
			}
			if err := wfs.Remove(path); err != nil {
				return err
			}
		}
	}

	if opts.Dir && dir != "" {
		if err := w.filesystem.validNoLeadingSymlink(dir); err != nil {
			return err
		}
		_, err := removeDirIfEmpty(wfs, dir)
		return err
	}

	return nil
}

// isGitDirName reports whether a listed name is the repository's own
// directory, which Status and Clean skip: .git, or under core.ignorecase
// .git in any case, as Git's fspathcmp compares it.
func isGitDirName(name string, ignoreCase bool) bool {
	if ignoreCase {
		return strings.EqualFold(name, GitDirName)
	}
	return name == GitDirName
}

// GrepResult is structure of a grep result.
type GrepResult struct {
	// FileName is the name of file which contains match.
	FileName string
	// LineNumber is the line number of a file at which a match was found.
	LineNumber int
	// Content is the content of the file at the matching line.
	Content string
	// TreeName is the name of the tree (reference name/commit hash) at
	// which the match was performed.
	TreeName string
}

func (gr GrepResult) String() string {
	return fmt.Sprintf("%s:%s:%d:%s", gr.TreeName, gr.FileName, gr.LineNumber, gr.Content)
}

// Grep performs grep on a repository.
func (r *Repository) Grep(opts *GrepOptions) ([]GrepResult, error) {
	if err := opts.validate(r); err != nil {
		return nil, err
	}

	// Obtain commit hash from options (CommitHash or ReferenceName).
	var commitHash plumbing.Hash
	// treeName contains the value of TreeName in GrepResult.
	var treeName string

	if opts.ReferenceName != "" {
		ref, err := r.Reference(opts.ReferenceName, true)
		if err != nil {
			return nil, err
		}
		commitHash = ref.Hash()
		treeName = opts.ReferenceName.String()
	} else if !opts.CommitHash.IsZero() {
		commitHash = opts.CommitHash
		treeName = opts.CommitHash.String()
	}

	// Obtain a tree from the commit hash and get a tracked files iterator from
	// the tree.
	tree, err := r.getTreeFromCommitHash(commitHash)
	if err != nil {
		return nil, err
	}
	fileiter := tree.Files()

	return findMatchInFiles(fileiter, treeName, opts)
}

// Grep performs grep on a worktree.
func (w *Worktree) Grep(opts *GrepOptions) ([]GrepResult, error) {
	return w.r.Grep(opts)
}

// findMatchInFiles takes a FileIter, worktree name and GrepOptions, and
// returns a slice of GrepResult containing the result of regex pattern matching
// in content of all the files.
func findMatchInFiles(fileiter *object.FileIter, treeName string, opts *GrepOptions) ([]GrepResult, error) {
	var results []GrepResult

	err := fileiter.ForEach(func(file *object.File) error {
		var fileInPathSpec bool

		// When no pathspecs are provided, search all the files.
		if len(opts.PathSpecs) == 0 {
			fileInPathSpec = true
		}

		// Check if the file name matches with the pathspec. Break out of the
		// loop once a match is found.
		for _, pathSpec := range opts.PathSpecs {
			if pathSpec != nil && pathSpec.MatchString(file.Name) {
				fileInPathSpec = true
				break
			}
		}

		// If the file does not match with any of the pathspec, skip it.
		if !fileInPathSpec {
			return nil
		}

		grepResults, err := findMatchInFile(file, treeName, opts)
		if err != nil {
			return err
		}
		results = append(results, grepResults...)

		return nil
	})

	return results, err
}

// findMatchInFile takes a single File, worktree name and GrepOptions,
// and returns a slice of GrepResult containing the result of regex pattern
// matching in the given file.
func findMatchInFile(file *object.File, treeName string, opts *GrepOptions) ([]GrepResult, error) {
	var grepResults []GrepResult

	content, err := file.Contents()
	if err != nil {
		return grepResults, err
	}

	// Split the file content and parse line-by-line.
	contentByLine := strings.Split(content, "\n")
	for lineNum, cnt := range contentByLine {
		addToResult := false

		// Match the patterns and content. Break out of the loop once a
		// match is found.
		for _, pattern := range opts.Patterns {
			if pattern != nil && pattern.MatchString(cnt) {
				// Add to result only if invert match is not enabled.
				if !opts.InvertMatch {
					addToResult = true
					break
				}
			} else if opts.InvertMatch {
				// If matching fails, and invert match is enabled, add to
				// results.
				addToResult = true
				break
			}
		}

		if addToResult {
			grepResults = append(grepResults, GrepResult{
				FileName:   file.Name,
				LineNumber: lineNum + 1,
				Content:    cnt,
				TreeName:   treeName,
			})
		}
	}

	return grepResults, nil
}

// unknownMode is the mode rmEntryAndDirsIfEmpty takes for an entry whose own
// mode the caller cannot read. It is filemode.Empty, which the filemode
// package defines as the mode of a tree element after its deletion.
const unknownMode = filemode.Empty

// rmEntryAndDirsIfEmpty removes one tracked entry, name, and its empty parent
// directories.
//
// mode is the mode of the entry being removed, and selects the removal as
// Git's [remove_or_warn] does: rmdir for a gitlink, which takes an empty
// directory and nothing else, and unlink for every other mode, which takes
// anything that is not a directory. So a submodule worktree with contents of
// its own survives a reset that drops the gitlink, as does a file standing
// where a gitlink is tracked, and a directory standing where a file is
// tracked. With unknownMode only a nonempty directory is kept, the shape both
// removals refuse.
//
// Where the removal does not apply, or fails on a directory that remains in
// place, the entry is kept and parent cleanup stops; Git warns and continues,
// and this returns nil. Removal is never recursive. Billy filesystems have no
// shared directory-not-empty error, so directories are checked before removal
// and again if removal fails.
//
// Paths rejected by the worktree filesystem because of a leading symlink are
// left untouched, as in Git's [unlink_entry]. The symlink error stops parent
// cleanup too, so the blocking symlink is preserved.
//
// [remove_or_warn]: https://github.com/git/git/blob/v2.54.0/entry.c#L610-L613
// [unlink_entry]: https://github.com/git/git/blob/v2.54.0/entry.c#L595-L608
func rmEntryAndDirsIfEmpty(fs billy.Filesystem, name string, mode filemode.FileMode) error {
	if !canRemove(fs, name, mode) {
		return nil
	}

	if err := fs.Remove(name); err != nil {
		if errors.Is(err, errLeadingSymlink) {
			return nil
		}

		if !os.IsNotExist(err) && !isDir(fs, name) {
			return err
		}
	}

	dir := filepath.Dir(name)
	for dir != "." && dir != "" {
		removed, err := removeDirIfEmpty(fs, dir)
		if err != nil {
			if errors.Is(err, errLeadingSymlink) {
				return nil
			}

			if !os.IsNotExist(err) && !isDir(fs, dir) {
				return err
			}
		}

		if !removed {
			// directory was not empty and not removed,
			// stop checking parents
			break
		}

		// move to parent directory
		dir = filepath.Dir(dir)
	}

	return nil
}

// removeDirIfEmpty removes dir if it is empty and reports whether it was removed.
func removeDirIfEmpty(fs billy.Filesystem, dir string) (bool, error) {
	files, err := fs.ReadDir(dir)
	if err != nil {
		return false, err
	}

	if len(files) > 0 {
		return false, nil
	}

	err = fs.Remove(dir)
	if err != nil {
		return false, err
	}

	return true, nil
}

// isDir reports whether name is a directory. This is what a removal that has
// already failed asks: a directory it could not take away is one Git would
// have warned about and carried on from, and its contents are beside the
// point once the removal has been refused.
func isDir(fs billy.Filesystem, name string) bool {
	fi, err := fs.Lstat(name)

	return err == nil && fi.IsDir()
}

// canRemove reports whether the removal rmEntryAndDirsIfEmpty selects for
// mode should be attempted on what stands at name. A name that cannot be
// inspected is attempted, so the removal reports the outcome.
func canRemove(fs billy.Filesystem, name string, mode filemode.FileMode) bool {
	fi, err := fs.Lstat(name)
	if err != nil {
		return true
	}

	if !fi.IsDir() {
		// unlink takes any non-directory; rmdir takes none of them.
		return mode != filemode.Submodule
	}

	// A directory: unlink refuses it, and rmdir takes it only when empty.
	if mode != filemode.Submodule && mode != unknownMode {
		return false
	}
	return !nonemptyDir(fs, name)
}

// nonemptyDir reports whether name is a directory with entries in it, the
// shape rmEntryAndDirsIfEmpty keeps without attempting a removal at all.
//
// A directory whose entries cannot be read reports false. It reaches the
// removal, which fails, and isDir keeps it from there.
func nonemptyDir(fs billy.Filesystem, name string) bool {
	if !isDir(fs, name) {
		return false
	}

	entries, err := fs.ReadDir(name)

	return err == nil && len(entries) > 0
}

type indexBuilder struct {
	entries map[string]*index.Entry
}

func newIndexBuilder(idx *index.Index) *indexBuilder {
	entries := make(map[string]*index.Entry, len(idx.Entries))
	for _, e := range idx.Entries {
		entries[e.Name] = e
	}
	return &indexBuilder{
		entries: entries,
	}
}

func (b *indexBuilder) Write(idx *index.Index) {
	idx.Entries = idx.Entries[:0]
	for _, e := range b.entries {
		idx.Entries = append(idx.Entries, e)
	}
}

func (b *indexBuilder) Add(e *index.Entry) {
	b.entries[e.Name] = e
}

func (b *indexBuilder) Remove(name string) {
	delete(b.entries, filepath.ToSlash(name))
}

// buildFilePathMap creates a map of cleaned file paths for efficient lookup.
// Returns nil if the input slice is empty.
func buildFilePathMap(files []string) map[string]struct{} {
	if len(files) == 0 {
		return nil
	}
	filesMap := make(map[string]struct{}, len(files))
	for _, f := range files {
		filesMap[filepath.Clean(f)] = struct{}{}
	}
	return filesMap
}

// changesOfPaths returns the changes of changes to a path that also is
// the path of one of in. A keep reset leaves the worktree as it is where
// the target keeps what HEAD has, whatever the index holds there.
func changesOfPaths(changes, in merkletrie.Changes) merkletrie.Changes {
	names := make(map[string]struct{}, len(in))
	for _, ch := range in {
		names[changeName(ch)] = struct{}{}
	}
	var kept merkletrie.Changes
	for _, ch := range changes {
		if _, ok := names[changeName(ch)]; ok {
			kept = append(kept, ch)
		}
	}
	return kept
}

func changeName(ch merkletrie.Change) string {
	if ch.To != nil {
		return ch.To.String()
	}
	return ch.From.String()
}
