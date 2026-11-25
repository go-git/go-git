package git

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-git/go-billy/v6/util"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/internal/pathutil"
	"github.com/go-git/go-git/v6/internal/sync"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/format/gitignore"
	"github.com/go-git/go-git/v6/plumbing/format/index"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/utils/convert"
	"github.com/go-git/go-git/v6/utils/ioutil"
	"github.com/go-git/go-git/v6/utils/merkletrie"
	"github.com/go-git/go-git/v6/utils/merkletrie/filesystem"
	mindex "github.com/go-git/go-git/v6/utils/merkletrie/index"
	"github.com/go-git/go-git/v6/utils/merkletrie/noder"
	"github.com/go-git/go-git/v6/utils/trace"
)

var (
	// ErrDestinationExists in an Move operation means that the target exists on
	// the worktree.
	ErrDestinationExists = errors.New("destination exists")
	// ErrGlobNoMatches in an AddGlob if the glob pattern does not match any
	// files in the worktree.
	ErrGlobNoMatches = errors.New("glob pattern did not match any files")
	// ErrUnsupportedStatusStrategy occurs when an invalid StatusStrategy is used
	// when processing the Worktree status.
	ErrUnsupportedStatusStrategy = errors.New("unsupported status strategy")
)

// Status returns the working tree status.
func (w *Worktree) Status() (Status, error) {
	return w.StatusWithOptions(StatusOptions{Strategy: defaultStatusStrategy})
}

// StatusOptions defines the options for Worktree.StatusWithOptions().
type StatusOptions struct {
	Strategy StatusStrategy

	// Path limits status to a literal file or directory, relative to the
	// worktree root. Absolute paths inside the worktree are also accepted.
	// Empty and "." select the whole worktree. As with git pathspecs, a
	// trailing slash matches only a directory or submodule, never a file.
	// Returned names remain relative to the worktree root.
	// IsClean on the returned status reports cleanliness only within Path.
	Path string
}

// StatusWithOptions returns the working tree status.
func (w *Worktree) StatusWithOptions(o StatusOptions) (Status, error) {
	var (
		dirOnly bool
		err     error
	)
	o.Path, dirOnly, err = w.statusPath(o.Path)
	if err != nil {
		return nil, err
	}

	var hash plumbing.Hash

	ref, err := w.r.Head()
	if err != nil && !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return nil, err
	}

	if err == nil {
		hash = ref.Hash()
	}

	cfg, err := w.r.Config()
	if err != nil {
		return nil, err
	}

	s, err := w.status(cfg, o, hash)
	if err != nil {
		return nil, err
	}

	// A trailing slash, as in "foo/", tells git to match only directories.
	// Entries under the directory, such as "foo/bar", always match, so they
	// stay in the result. The question is what to do with an entry named
	// exactly "foo".
	//
	// Status only records leaf entries, so an entry at exactly "foo" is a
	// file or a submodule (gitlink), never a plain directory. Of those, a
	// trailing slash matches the gitlink but not the file: git's pathspec
	// check treats an entry as directory-like when its mode is a tree or a
	// gitlink[1]. Git takes that mode from the index entry when there is
	// one, and from the HEAD entry only when the index has none[2]. So a
	// gitlink in HEAD that the index now records as a file does not match.
	//
	// [1]: https://github.com/git/git/blob/v2.54.0/read-cache.h#L36-L43
	// [2]: https://github.com/git/git/blob/v2.54.0/diff-lib.c#L533-L535
	if _, ok := s[o.Path]; ok && dirOnly {
		idx, err := w.r.Storer.Index()
		if err != nil {
			return nil, err
		}

		var gitlink bool
		e, err := idx.Entry(o.Path)
		switch {
		case err == nil:
			gitlink = e.Mode == filemode.Submodule
		case !errors.Is(err, index.ErrEntryNotFound):
			return nil, err
		case !hash.IsZero():
			c, err := w.r.CommitObject(hash)
			if err != nil {
				return nil, err
			}
			t, err := c.Tree()
			if err != nil {
				return nil, err
			}
			// A name Git refuses in trees, such as ".GIT", cannot be in HEAD.
			e, err := t.FindEntry(o.Path)
			notFound := errors.Is(err, object.ErrEntryNotFound) ||
				errors.Is(err, object.ErrDirectoryNotFound) ||
				errors.Is(err, plumbing.ErrObjectNotFound) || // a file ancestor is read as a missing tree
				errors.Is(err, pathutil.ErrInvalidPath)
			if err != nil && !notFound {
				return nil, err
			}
			gitlink = err == nil && e.Mode == filemode.Submodule
		}

		if !gitlink {
			delete(s, o.Path)
		}
	}

	return s, nil
}

// statusPath cleans original into a slash-separated, worktree-relative path,
// returning "" for the whole worktree. dirOnly reports a trailing "/" or "/.",
// which cleaning removes but which, as in git pathspecs, limits original to
// directories and submodules.
func (w *Worktree) statusPath(original string) (name string, dirOnly bool, err error) {
	slashed := filepath.ToSlash(original)
	dirOnly = strings.HasSuffix(slashed, "/") || strings.HasSuffix(slashed, "/.")

	root := w.filesystem.Root()
	name = filepath.Clean(original)
	if filepath.IsAbs(name) {
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return "", false, fmt.Errorf("path %q is not inside the worktree root %q: %w", original, root, err)
		}
		name = rel
	}

	name = filepath.ToSlash(name)
	if name == ".." || strings.HasPrefix(name, "../") {
		return "", false, fmt.Errorf("path %q is outside the worktree root %q", original, root)
	}

	if name == "." {
		return "", dirOnly, nil
	}

	return name, dirOnly, nil
}

func (w *Worktree) status(cfg *config.Config, opts StatusOptions, commit plumbing.Hash) (Status, error) {
	s, err := opts.Strategy.new(w, opts.Path)
	if err != nil {
		return nil, err
	}

	left, err := w.diffCommitWithStaging(commit, false, opts.Path)
	if err != nil {
		return nil, err
	}

	for _, ch := range left {
		a, err := ch.Action()
		if err != nil {
			return nil, err
		}

		fs := s.File(nameFromAction(&ch))
		fs.Worktree = Unmodified

		switch a {
		case merkletrie.Delete:
			s.File(ch.From.String()).Staging = Deleted
		case merkletrie.Insert:
			s.File(ch.To.String()).Staging = Added
		case merkletrie.Modify:
			s.File(ch.To.String()).Staging = Modified
		}
	}

	right, err := w.diffStagingWithWorktreePath(cfg, false, true, opts.Path)
	if err != nil {
		return nil, err
	}

	for _, ch := range right {
		a, err := ch.Action()
		if err != nil {
			return nil, err
		}

		fs := s.File(nameFromAction(&ch))
		if fs.Staging == Untracked {
			fs.Staging = Unmodified
		}

		switch a {
		case merkletrie.Delete:
			fs.Worktree = Deleted
		case merkletrie.Insert:
			fs.Worktree = Untracked
			fs.Staging = Untracked
		case merkletrie.Modify:
			fs.Worktree = Modified
		}
	}

	return s, nil
}

func nameFromAction(ch *merkletrie.Change) string {
	name := ch.To.String()
	if name == "" {
		return ch.From.String()
	}

	return name
}

func (w *Worktree) diffStagingWithWorktree(cfg *config.Config, reverse, excludeIgnoredChanges bool) (merkletrie.Changes, error) {
	return w.diffStagingWithWorktreePath(cfg, reverse, excludeIgnoredChanges, "")
}

// diffStagingWithWorktreePath scopes both trees while retaining their ancestor
// chains, so the diff still returns repository-relative paths.
func (w *Worktree) diffStagingWithWorktreePath(cfg *config.Config, reverse, excludeIgnoredChanges bool, scope string) (merkletrie.Changes, error) {
	idx, err := w.r.Storer.Index()
	if err != nil {
		return nil, err
	}
	return w.diffIndexWithWorktree(cfg, idx, reverse, excludeIgnoredChanges, scope)
}

// diffIndexWithWorktree is diffStagingWithWorktree for idx, which need not be
// the stored index: a reset compares the worktree with the index it is about
// to store.
func (w *Worktree) diffIndexWithWorktree(cfg *config.Config, idx *index.Index, reverse, excludeIgnoredChanges bool, scope string) (merkletrie.Changes, error) {
	from := mindex.NewRootNodeWithOptions(idx, mindex.RootNodeOptions{
		UpholdExecutableBit: cfg.Core.FileMode,
		Path:                scope,
	})
	submodules, err := w.getSubmodulesStatus(cfg, scope)
	if err != nil {
		return nil, err
	}

	fsOpts := filesystem.Options{
		Path:         scope,
		AutoCRLF:     cfg.Core.AutoCRLF == "true" || cfg.Core.AutoCRLF == "input",
		Index:        idx,
		ObjectFormat: cfg.Extensions.ObjectFormat,
		IgnoreCase:   cfg.Core.IgnoreCase.IsTrue(),
	}

	// When ignored changes are to be filtered out, hand the noder the ignore
	// scope in effect at the root and let it evaluate the rest per directory
	// as it descends. This avoids descending into large gitignored
	// directories like node_modules and makes a post-walk filter unnecessary:
	// tracked entries are still walked even when their parent matches an
	// ignore rule, so modifications to them are still reported.
	//
	// The scope is read lazily, so only directories the walk actually visits
	// pay for their .gitignore, and none below an excluded directory is read
	// at all. That both removes a second full traversal of the worktree and
	// keeps an excluded parent authoritative, which a flat pattern list
	// cannot express.
	if excludeIgnoredChanges {
		fsOpts.IgnoreScope = w.ignoreScope()
	}

	// The walk skips the worktree filesystem's path policy: every name in it
	// comes from listing its directory, so it names a real file, and Git
	// reports an untracked directory named like a .git alias, such as
	// git~1, as it does any other. That policy is for names taken from trees,
	// the index and .gitmodules. Reads still refuse a leading symlink.
	to := filesystem.NewRootNodeWithOptions(w.filesystem.walkFilesystem(), submodules, fsOpts)

	if reverse {
		return merkletrie.DiffTree(to, from, diffTreeIsEquals)
	}
	return merkletrie.DiffTree(from, to, diffTreeIsEquals)
}

// ignoreScope builds the ignore scope in effect at the root of the worktree:
// .git/info/exclude, the root .gitignore, then any patterns supplied by the
// caller, in ascending order of priority. Ignore files in subdirectories are
// read by the walk itself, only where it goes.
func (w *Worktree) ignoreScope() *gitignore.Scope {
	// A worktree whose root cannot be listed yields no patterns rather than an
	// error, as collecting them did before: the walk itself already treats a
	// missing root as an empty tree, and Status should not start failing for
	// worktrees it used to report on.
	patterns, err := gitignore.RootPatterns(w.filesystem)
	if err != nil {
		patterns = nil
	}

	patterns = append(patterns, w.Excludes...)

	// An empty root still yields a scope. Rules are read as the walk descends,
	// so a worktree with no .gitignore at the root may well have one further
	// down; returning nil here would mean never looking.

	return gitignore.NewScope(patterns)
}

func (w *Worktree) getSubmodulesStatus(cfg *config.Config, scope string) (map[string]plumbing.Hash, error) {
	o := map[string]plumbing.Hash{}

	sub, err := w.submodulesWithConfig(cfg)
	if err != nil {
		return nil, err
	}

	// The filesystem walker uses this map to distinguish submodules from
	// ordinary directories and stops at a submodule above the requested path.
	// For scope "docs/module/file.txt", keep the gitlink at "docs/module":
	// omitting it would leave a directory on disk that the walker could enter,
	// incorrectly reporting the submodule's files as untracked in the parent
	// repository, whose index records only the gitlink's commit hash.
	selected := make(Submodules, 0, len(sub))
	for _, module := range sub {
		if pathutil.IsWithinPath(module.c.Path, scope) || strings.HasPrefix(scope, module.c.Path+"/") {
			selected = append(selected, module)
		}
	}

	status, err := selected.Status()
	if err != nil {
		return nil, err
	}

	for _, s := range status {
		if s.Current.IsZero() {
			o[s.Path] = s.Expected
			continue
		}

		o[s.Path] = s.Current
	}

	return o, nil
}

func (w *Worktree) diffCommitWithStaging(commit plumbing.Hash, reverse bool, scope string) (merkletrie.Changes, error) {
	var t *object.Tree
	if !commit.IsZero() {
		c, err := w.r.CommitObject(commit)
		if err != nil {
			return nil, err
		}

		t, err = c.Tree()
		if err != nil {
			return nil, err
		}
	}

	return w.diffTreeWithStagingPath(t, reverse, scope)
}

func (w *Worktree) diffTreeWithStaging(t *object.Tree, reverse bool) (merkletrie.Changes, error) {
	return w.diffTreeWithStagingPath(t, reverse, "")
}

// diffTreeWithStagingPath limits both the commit tree and index tree to scope.
// An empty scope compares the full trees.
func (w *Worktree) diffTreeWithStagingPath(t *object.Tree, reverse bool, scope string) (merkletrie.Changes, error) {
	var from noder.Noder
	if t != nil {
		from = object.NewTreeRootNodeWithOptions(t, object.TreeRootNodeOptions{Path: scope})
	}

	idx, err := w.r.Storer.Index()
	if err != nil {
		return nil, err
	}

	to := mindex.NewRootNodeWithOptions(idx, mindex.RootNodeOptions{
		UpholdExecutableBit: true,
		Path:                scope,
	})

	if reverse {
		return merkletrie.DiffTree(to, from, diffTreeIsEquals)
	}

	return merkletrie.DiffTree(from, to, diffTreeIsEquals)
}

// diffTrees returns the changes between two tree objects.
// Either tree may be nil, which is treated as the empty tree.
func diffTrees(from, to *object.Tree) (merkletrie.Changes, error) {
	var fromNode, toNode noder.Noder
	if from != nil {
		fromNode = object.NewTreeRootNode(from)
	}
	if to != nil {
		toNode = object.NewTreeRootNode(to)
	}
	return merkletrie.DiffTree(fromNode, toNode, diffTreeIsEquals)
}

var emptyNoderHash = make([]byte, 24)

// diffTreeIsEquals is a implementation of noder.Equals, used to compare
// noder.Noder, it compare the content and the length of the hashes.
//
// Since some of the noder.Noder implementations doesn't compute a hash for
// some directories, if any of the hashes is a 24-byte slice of zero values
// the comparison is not done and the hashes are take as different.
func diffTreeIsEquals(a, b noder.Hasher) bool {
	hashA := a.Hash()
	hashB := b.Hash()

	if bytes.Equal(hashA, emptyNoderHash) || bytes.Equal(hashB, emptyNoderHash) {
		return false
	}

	return bytes.Equal(hashA, hashB)
}

// Add adds the file contents of a file in the worktree to the index. if the
// file is already staged in the index no error is returned. If a file deleted
// from the Workspace is given, the file is removed from the index. If a
// directory given, adds the files and all his sub-directories recursively in
// the worktree to the index. If any of the files is already staged in the index
// no error is returned. When path is a file, the blob.Hash is returned.
func (w *Worktree) Add(path string) (plumbing.Hash, error) {
	// TODO(mcuadros): deprecate in favor of AddWithOption in v6.
	return w.doAdd(path, make([]gitignore.Pattern, 0), false)
}

func (w *Worktree) doAddDirectory(cfg *config.Config, idx *index.Index, s Status, directory string, ignorePattern []gitignore.Pattern) (added bool, err error) {
	if len(ignorePattern) > 0 {
		m := gitignore.NewMatcher(ignorePattern)
		matchPath := strings.Split(directory, string(os.PathSeparator))
		if m.Match(matchPath, true) {
			// ignore
			return false, nil
		}
	}

	directory = filepath.ToSlash(filepath.Clean(directory))

	for name := range s {
		if !isPathInDirectory(name, directory) {
			continue
		}

		var a bool
		a, _, err = w.doAddFile(cfg, idx, s, name, ignorePattern)
		if err != nil {
			return added, err
		}

		added = added || a
	}

	return added, err
}

func isPathInDirectory(path, directory string) bool {
	return directory == "." || strings.HasPrefix(path, directory+"/")
}

// AddWithOptions file contents to the index,  updates the index using the
// current content found in the working tree, to prepare the content staged for
// the next commit.
//
// It typically adds the current content of existing paths as a whole, but with
// some options it can also be used to add content with only part of the changes
// made to the working tree files applied, or remove paths that do not exist in
// the working tree anymore.
func (w *Worktree) AddWithOptions(opts *AddOptions) error {
	if err := opts.Validate(w.r); err != nil {
		return err
	}

	if opts.All {
		_, err := w.doAdd(".", w.Excludes, false)
		return err
	}

	if opts.Glob != "" {
		return w.AddGlob(opts.Glob)
	}

	_, err := w.doAdd(opts.Path, make([]gitignore.Pattern, 0), opts.SkipStatus)
	return err
}

func (w *Worktree) doAdd(path string, ignorePattern []gitignore.Pattern, skipStatus bool) (plumbing.Hash, error) {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			trace.Performance.Printf("performance: %.9f s: git command: git add %s", time.Since(start).Seconds(), path)
		}()
	}

	cfg, err := w.r.Config()
	if err != nil {
		return plumbing.ZeroHash, err
	}

	idx, err := w.r.Storer.Index()
	if err != nil {
		return plumbing.ZeroHash, err
	}

	var h plumbing.Hash
	var added bool

	fi, err := w.filesystem.Lstat(path)

	path = filepath.Clean(path)
	if filepath.IsAbs(path) {
		root := w.filesystem.Root()
		relPath, err := filepath.Rel(root, path)
		if err != nil {
			return plumbing.ZeroHash, fmt.Errorf("path %q is not inside the worktree root %q: %w", path, root, err)
		}
		if relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
			return plumbing.ZeroHash, fmt.Errorf("path %q is outside the worktree root %q", path, root)
		}
		path = relPath
	}
	path = filepath.ToSlash(path)

	// Directory additions need status even when SkipStatus is set.
	var s Status
	var err2 error
	if !skipStatus || fi == nil || fi.IsDir() {
		s, err2 = w.StatusWithOptions(StatusOptions{Path: path})
		if err2 != nil {
			return plumbing.ZeroHash, err2
		}
	}

	if err != nil || !fi.IsDir() {
		added, h, err = w.doAddFile(cfg, idx, s, path, ignorePattern)
	} else {
		added, err = w.doAddDirectory(cfg, idx, s, path, ignorePattern)
	}

	if err != nil {
		return h, err
	}

	if !added {
		return h, nil
	}

	return h, w.r.Storer.SetIndex(idx)
}

// AddGlob adds all paths, matching pattern, to the index. If pattern matches a
// directory path, all directory contents are added to the index recursively. No
// error is returned if all matching paths are already staged in index.
func (w *Worktree) AddGlob(pattern string) error {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			trace.Performance.Printf("performance: %.9f s: add glob %s", time.Since(start).Seconds(), pattern)
		}()
	}

	// Make an absolute pattern relative before globbing, as git does for
	// pathspecs. The worktree filesystem rejects volume names, so on windows
	// an absolute pattern would otherwise never match.
	relPattern, dirOnly, err := w.statusPath(pattern)
	if err != nil {
		return err
	}
	if relPattern == "" {
		relPattern = "."
	}

	// TODO(mcuadros): deprecate in favor of AddWithOption in v6.
	files, err := util.Glob(w.filesystem, relPattern)
	if err != nil {
		return err
	}

	// Globbing the cleaned pattern also matches files, which a trailing slash
	// excludes, as git add does for "*.txt/".
	if dirOnly {
		dirs := files[:0]
		for _, name := range files {
			fi, err := w.filesystem.Lstat(name)
			if err != nil {
				return err
			}
			if fi.IsDir() {
				dirs = append(dirs, name)
			}
		}
		files = dirs
	}

	if len(files) == 0 {
		return ErrGlobNoMatches
	}

	cfg, err := w.r.Config()
	if err != nil {
		return err
	}

	for i, name := range files {
		files[i], _, err = w.statusPath(name)
		if err != nil {
			return err
		}
	}

	// Bound the status walk by the matches' common parent. The staging loop
	// below still selects exact glob matches, not everything under this path.
	scope := path.Dir(files[0])
	for _, name := range files[1:] {
		for scope != "." && !pathutil.IsWithinPath(name, scope) {
			scope = path.Dir(scope)
		}
	}

	s, err := w.StatusWithOptions(StatusOptions{Path: scope})
	if err != nil {
		return err
	}

	idx, err := w.r.Storer.Index()
	if err != nil {
		return err
	}

	var saveIndex bool
	for _, file := range files {
		fi, err := w.filesystem.Lstat(file)
		if err != nil {
			return err
		}

		var added bool
		if fi.IsDir() {
			added, err = w.doAddDirectory(cfg, idx, s, file, make([]gitignore.Pattern, 0))
		} else {
			added, _, err = w.doAddFile(cfg, idx, s, file, make([]gitignore.Pattern, 0))
		}

		if err != nil {
			return err
		}

		if !saveIndex && added {
			saveIndex = true
		}
	}

	if saveIndex {
		return w.r.Storer.SetIndex(idx)
	}

	return nil
}

// doAddFile create a new blob from path and update the index, added is true if
// the file added is different from the index.
// if s status is nil will skip the status check and update the index anyway
func (w *Worktree) doAddFile(cfg *config.Config, idx *index.Index, s Status, path string, ignorePattern []gitignore.Pattern) (added bool, h plumbing.Hash, err error) {
	if s != nil && s.File(path).Worktree == Unmodified {
		return false, h, nil
	}
	if len(ignorePattern) > 0 {
		m := gitignore.NewMatcher(ignorePattern)
		matchPath := strings.Split(path, string(os.PathSeparator))
		if m.Match(matchPath, true) {
			// ignore
			return false, h, nil
		}
	}

	h, err = w.copyFileToStorage(cfg, path)
	if err != nil {
		if os.IsNotExist(err) {
			added = true
			h, err = w.deleteFromIndex(idx, path)
		}

		return added, h, err
	}

	if err := w.addOrUpdateFileToIndex(idx, path, h); err != nil {
		return false, h, err
	}

	return true, h, err
}

func (w *Worktree) copyFileToStorage(cfg *config.Config, path string) (hash plumbing.Hash, err error) {
	fi, err := w.filesystem.Lstat(path)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	obj := w.r.Storer.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	obj.SetSize(fi.Size())

	writer, err := obj.Writer()
	if err != nil {
		return plumbing.ZeroHash, err
	}

	defer ioutil.CheckClose(writer, &err)

	if fi.Mode()&os.ModeSymlink != 0 {
		err = w.fillEncodedObjectFromSymlink(writer, path, fi)
	} else {
		err = w.fillEncodedObjectFromFile(cfg, writer, path, fi)
	}

	if err != nil {
		return plumbing.ZeroHash, err
	}

	return w.r.Storer.SetEncodedObject(obj)
}

func (w *Worktree) fillEncodedObjectFromFile(cfg *config.Config, dst io.Writer, path string, _ os.FileInfo) (err error) {
	file, err := w.filesystem.Open(path)
	if err != nil {
		return err
	}
	defer ioutil.CheckClose(file, &err)

	switch cfg.Core.AutoCRLF {
	case "true", "input":
		br := sync.GetBufioReader(file)
		defer sync.PutBufioReader(br)

		stat, err := convert.GetStat(br)
		if err != nil {
			return err
		}

		if _, err = file.Seek(0, io.SeekStart); err != nil {
			return err
		}

		if !stat.IsBinary() {
			dst = convert.NewLFWriter(dst)
		}
	}

	_, err = ioutil.CopyBufferPool(dst, file)
	return err
}

func (w *Worktree) fillEncodedObjectFromSymlink(dst io.Writer, path string, _ os.FileInfo) error {
	target, err := w.filesystem.Readlink(path)
	if err != nil {
		return err
	}

	_, err = dst.Write([]byte(target))
	return err
}

func (w *Worktree) addOrUpdateFileToIndex(idx *index.Index, filename string, h plumbing.Hash) error {
	e, err := idx.Entry(filename)
	if err != nil && !errors.Is(err, index.ErrEntryNotFound) {
		return err
	}

	if errors.Is(err, index.ErrEntryNotFound) {
		return w.doAddFileToIndex(idx, filename, h)
	}

	return w.doUpdateFileToIndex(e, filename, h)
}

func (w *Worktree) doAddFileToIndex(idx *index.Index, filename string, h plumbing.Hash) error {
	e, err := idx.Add(filename)
	if err != nil {
		return err
	}
	return w.doUpdateFileToIndex(e, filename, h)
}

func (w *Worktree) doUpdateFileToIndex(e *index.Entry, filename string, h plumbing.Hash) error {
	info, err := w.filesystem.Lstat(filename)
	if err != nil {
		return err
	}

	e.Hash = h
	e.ModifiedAt = info.ModTime()
	e.Mode, err = filemode.NewFromOSFileMode(info.Mode())
	if err != nil {
		return err
	}

	// The entry size must always reflect the current state, otherwise
	// it will cause go-git's Worktree.Status() to divert from "git status".
	// The size of a symlink is the length of the path to the target.
	// The size of Regular and Executable files is the size of the files.
	e.Size = uint32(info.Size())

	fillSystemInfo(e, info.Sys())
	return nil
}

// Remove removes files from the working tree and from the index.
func (w *Worktree) Remove(path string) (plumbing.Hash, error) {
	// TODO(mcuadros): remove plumbing.Hash from signature at v5.
	idx, err := w.r.Storer.Index()
	if err != nil {
		return plumbing.ZeroHash, err
	}

	var h plumbing.Hash

	fi, err := w.filesystem.Lstat(path)
	if err != nil || !fi.IsDir() {
		h, err = w.doRemoveFile(idx, path)
	} else {
		_, err = w.doRemoveDirectory(idx, path)
	}
	if err != nil {
		return h, err
	}

	return h, w.r.Storer.SetIndex(idx)
}

func (w *Worktree) doRemoveDirectory(idx *index.Index, directory string) (removed bool, err error) {
	files, err := w.filesystem.ReadDir(directory)
	if err != nil {
		return false, err
	}

	for _, file := range files {
		name := path.Join(directory, file.Name())

		var r bool
		if file.IsDir() {
			r, err = w.doRemoveDirectory(idx, name)
		} else {
			_, err = w.doRemoveFile(idx, name)
			if errors.Is(err, index.ErrEntryNotFound) {
				err = nil
			}
		}

		if err != nil {
			return removed, err
		}

		if !removed && r {
			removed = true
		}
	}

	err = w.removeEmptyDirectory(directory)
	return removed, err
}

func (w *Worktree) removeEmptyDirectory(path string) error {
	files, err := w.filesystem.ReadDir(path)
	if err != nil {
		return err
	}

	if len(files) != 0 {
		return nil
	}

	return w.filesystem.Remove(path)
}

func (w *Worktree) doRemoveFile(idx *index.Index, path string) (plumbing.Hash, error) {
	hash, err := w.deleteFromIndex(idx, path)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	return hash, w.deleteFromFilesystem(path)
}

func (w *Worktree) deleteFromIndex(idx *index.Index, path string) (plumbing.Hash, error) {
	e, err := idx.Remove(path)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	return e.Hash, nil
}

func (w *Worktree) deleteFromFilesystem(path string) error {
	err := w.filesystem.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}

	return err
}

// RemoveGlob removes all paths, matching pattern, from the index. If pattern
// matches a directory path, all directory contents are removed from the index
// recursively.
func (w *Worktree) RemoveGlob(pattern string) error {
	idx, err := w.r.Storer.Index()
	if err != nil {
		return err
	}

	entries, err := idx.Glob(pattern)
	if err != nil {
		return err
	}

	for _, e := range entries {
		file := filepath.FromSlash(e.Name)
		if _, err := w.filesystem.Lstat(file); err != nil && !os.IsNotExist(err) {
			return err
		}

		if _, err := w.doRemoveFile(idx, file); err != nil {
			return err
		}

		dir, _ := filepath.Split(file)
		if dir != "" {
			if err := w.removeEmptyDirectory(dir); err != nil {
				return err
			}
		}
	}

	return w.r.Storer.SetIndex(idx)
}

// Move moves or rename a file in the worktree and the index, directories are
// not supported.
func (w *Worktree) Move(from, to string) (plumbing.Hash, error) {
	// TODO(mcuadros): support directories and/or implement support for glob
	if _, err := w.filesystem.Lstat(from); err != nil {
		return plumbing.ZeroHash, err
	}

	if _, err := w.filesystem.Lstat(to); err == nil {
		return plumbing.ZeroHash, ErrDestinationExists
	}

	idx, err := w.r.Storer.Index()
	if err != nil {
		return plumbing.ZeroHash, err
	}

	hash, err := w.deleteFromIndex(idx, from)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	if err := w.filesystem.Rename(from, to); err != nil {
		return hash, err
	}

	if err := w.addOrUpdateFileToIndex(idx, to, hash); err != nil {
		return hash, err
	}

	return hash, w.r.Storer.SetIndex(idx)
}
