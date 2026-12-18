// Package filesystem provides a merkletrie noder implementation for billy filesystems.
package filesystem

import (
	"io"
	iofs "io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/go-git/go-billy/v6"

	"github.com/go-git/go-git/v6/internal/pathutil"
	"github.com/go-git/go-git/v6/internal/sync"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	format "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/gitignore"
	"github.com/go-git/go-git/v6/plumbing/format/index"
	"github.com/go-git/go-git/v6/utils/convert"
	"github.com/go-git/go-git/v6/utils/ioutil"
	"github.com/go-git/go-git/v6/utils/merkletrie/noder"
)

// Options contains configuration for the filesystem node.
type Options struct {
	// Path limits the walk to this slash-separated, repository-relative file
	// or directory. An empty path walks the whole filesystem. Ancestors are
	// visited to preserve inherited ignore rules and repository-relative paths.
	// Path is not normalized: it must be clean, with no leading or trailing
	// slash and no "." or ".." elements.
	Path string

	// AutoCRLF converts CRLF line endings in text files into LF line endings.
	AutoCRLF bool

	// ObjectFormat is the object format the hashes of the files are
	// computed in, which must be the index's for them to compare equal.
	// SHA-1 is used when it is unset.
	ObjectFormat format.ObjectFormat

	// Index is used to enable the metadata-first comparison optimization while
	// correctly handling the "racy git" condition. If no index is provided,
	// the function works without the optimization.
	Index *index.Index

	// IgnoreScope, if non-nil, is consulted while walking the tree. Untracked
	// entries (files or directories) that it reports as ignored are excluded
	// from the walk, so callers do not have to descend into large gitignored
	// directories like node_modules. Tracked entries are always walked even
	// when ignored, so modifications to them are still reported.
	//
	// It is the scope in effect at the root of the walk, normally
	// gitignore.NewScope of gitignore.RootPatterns plus any patterns the
	// caller supplies. The walk derives each directory's scope from the
	// listing it already takes, so a .gitignore is opened only in directories
	// actually visited and never below an excluded one, and an excluded
	// directory stays authoritative for everything under it.
	//
	// Requires Index to be set: without an index there is no way to identify
	// tracked entries, so the scope is treated as a no-op.
	IgnoreScope *gitignore.Scope

	// IgnoreCase skips the repository directory in any case, such as
	// .GIT, as Git does under core.ignorecase, where on a
	// case-insensitive filesystem such a name may be that directory.
	// Without it only .git is skipped, and a .GIT is walked like any
	// other entry, as Git lists it.
	IgnoreCase bool
}

// The node represents a file or a directory in a billy.Filesystem. It
// implements the interface noder.Noder of merkletrie package.
//
// This implementation implements a "standard" hash method being able to be
// compared with any other noder.Noder implementation inside of go-git.
type node struct {
	fs         billy.Filesystem
	submodules map[string]plumbing.Hash
	idx        *index.Index
	idxMap     map[string]*index.Entry
	// trackedDirs holds every directory path that has at least one entry
	// in the index. It is populated only when IgnoreScope is set so the
	// walker can keep tracked entries even if their parent directory
	// matches an ignore rule.
	trackedDirs map[string]struct{}

	options *Options

	// scope is the ignore scope governing this node's entries. On a child it
	// starts as the parent's scope and is replaced by this directory's own on
	// the first calculateChildren, which is when the listing that reveals
	// whether a .gitignore is present becomes available. scopeResolved tracks
	// that transition; the root node is created already resolved.
	scope         *gitignore.Scope
	scopeResolved bool

	path     string
	hash     []byte
	children []noder.Noder
	isDir    bool
	mode     os.FileMode
	size     int64
	modTime  time.Time
}

// NewRootNode returns the root node based on a given billy.Filesystem.
//
// In order to provide the submodule hash status, a map[string]plumbing.Hash
// should be provided where the key is the path of the submodule and the commit
// of the submodule HEAD
//
// Deprecated: Use NewRootNodeWithOptions instead for better performance.
// This function is kept for backward compatibility.
func NewRootNode(
	fs billy.Filesystem,
	submodules map[string]plumbing.Hash,
) noder.Noder {
	return NewRootNodeWithOptions(fs, submodules, Options{Index: nil})
}

// NewRootNodeWithOptions returns the root node based on a given billy.Filesystem
// with options for CRLF handling and an index. Providing an index enables the
// metadata-first comparison optimization while correctly handling the "racy git"
// condition. If no index is provided, the function works without the optimization.
//
// The index's ModTime field is used to detect the racy git condition. When a file's
// mtime equals or is newer than the index ModTime, we must hash the file content
// even if other metadata matches, because the file may have been modified in the
// same second that the index was written.
//
// Reference: https://git-scm.com/docs/racy-git
func NewRootNodeWithOptions(
	fs billy.Filesystem,
	submodules map[string]plumbing.Hash,
	options Options,
) noder.Noder {
	var idxMap map[string]*index.Entry
	var trackedDirs map[string]struct{}

	if options.Index != nil {
		size := 0
		if options.Path == "" {
			size = len(options.Index.Entries)
		}
		idxMap = make(map[string]*index.Entry, size)
		for _, entry := range options.Index.Entries {
			if !pathutil.IsWithinPath(entry.Name, options.Path) {
				continue
			}
			idxMap[entry.Name] = entry
		}

		if options.IgnoreScope != nil {
			trackedDirs = make(map[string]struct{})
			for name := range idxMap {
				for parent := path.Dir(name); parent != "." && parent != "/"; parent = path.Dir(parent) {
					if _, ok := trackedDirs[parent]; ok {
						break
					}
					trackedDirs[parent] = struct{}{}
				}
			}
		}
	}

	return &node{
		fs:          fs,
		submodules:  submodules,
		idx:         options.Index,
		idxMap:      idxMap,
		trackedDirs: trackedDirs,
		options:     &options,
		isDir:       true,
		// The root scope already accounts for the root's own ignore files, so
		// it must not descend again.
		scope:         options.IgnoreScope,
		scopeResolved: true,
	}
}

// Hash the hash of a filesystem is the result of concatenating the computed
// plumbing.Hash of the file as a Blob and its plumbing.FileMode; that way the
// difftree algorithm will detect changes in the contents of files and also in
// their mode.
//
// Please note that the hash is calculated on first invocation of Hash(),
// meaning that it will not update when the underlying file changes
// between invocations.
//
// The hash of a directory is always a 24-bytes slice of zero values
func (n *node) Hash() []byte {
	if n.hash == nil {
		n.calculateHash()
	}
	return n.hash
}

func (n *node) Name() string {
	return path.Base(n.path)
}

func (n *node) IsDir() bool {
	return n.isDir
}

func (n *node) Skip() bool {
	return false
}

func (n *node) Children() ([]noder.Noder, error) {
	if err := n.calculateChildren(); err != nil {
		return nil, err
	}

	return n.children, nil
}

func (n *node) NumChildren() (int, error) {
	if err := n.calculateChildren(); err != nil {
		return -1, err
	}

	return len(n.children), nil
}

func (n *node) calculateChildren() error {
	if !n.IsDir() {
		return nil
	}

	if len(n.children) != 0 {
		return nil
	}

	files, err := n.fs.ReadDir(n.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	if err := n.resolveScope(files); err != nil {
		return err
	}

	for _, file := range files {
		// The repository's own directory is skipped, compared as Git's
		// fspathcmp does: in any case under core.ignorecase.
		if n.isGitDir(file.Name()) {
			continue
		}

		// Ancestors remain visible for ignore inheritance. Unrelated entries
		// are pruned before Info(), which may itself require filesystem I/O.
		childPath := path.Join(n.path, file.Name())
		ancestor := strings.HasPrefix(n.options.Path, childPath+"/")
		if !ancestor && !pathutil.IsWithinPath(childPath, n.options.Path) {
			continue
		}

		fi, err := file.Info()
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSocket != 0 {
			continue
		}
		if ancestor {
			// Files and gitlinks cannot be traversed to reach a deeper scope.
			if !fi.IsDir() {
				continue
			}
			if _, submodule := n.submodules[childPath]; submodule {
				continue
			}
		}

		if n.shouldSkipIgnored(file.Name(), fi.IsDir()) {
			continue
		}

		c, err := n.newChildNode(fi)
		if err != nil {
			return err
		}

		n.children = append(n.children, c)
	}

	return nil
}

// isGitDir reports whether a listed name is the repository's own directory.
func (n *node) isGitDir(name string) bool {
	if n.options != nil && n.options.IgnoreCase {
		return strings.EqualFold(name, ".git")
	}
	return name == ".git"
}

// resolveScope derives this directory's ignore scope from the listing just
// taken for it. Deferring to this point is the whole benefit of the scoped
// walk: whether a .gitignore exists is read off a listing the walk needed
// anyway, the file is opened only in directories actually visited, and
// Scope.Descend declines to open it at all below an excluded directory.
func (n *node) resolveScope(files []iofs.DirEntry) error {
	if n.scopeResolved {
		return nil
	}
	n.scopeResolved = true

	if n.scope == nil {
		return nil
	}

	var readOwn func() ([]gitignore.Pattern, error)
	for _, f := range files {
		if f.Name() == gitignore.IgnoreFile && !f.IsDir() {
			dir := n.pathComponents()
			readOwn = func() ([]gitignore.Pattern, error) {
				return gitignore.DirPatterns(n.fs, dir)
			}
			break
		}
	}

	scope, err := n.scope.Descend(n.pathComponents(), readOwn)
	if err != nil {
		return err
	}
	n.scope = scope

	return nil
}

func (n *node) pathComponents() []string {
	if n.path == "" {
		return nil
	}
	return strings.Split(n.path, "/")
}

// shouldSkipIgnored reports whether the child entry of n with the given
// name should be skipped because it matches the ignore scope in effect
// AND has no entry in the index. Tracked entries are never skipped so
// modifications to them are still reported.
func (n *node) shouldSkipIgnored(name string, isDir bool) bool {
	if n.options == nil || n.options.IgnoreScope == nil {
		return false
	}
	// Without an index we cannot prove that a subtree contains no tracked
	// entries, so refuse to skip. This matches the documented contract on
	// Options.IgnoreScope.
	if n.idxMap == nil {
		return false
	}
	childPath := path.Join(n.path, name)
	if !n.scope.Match(strings.Split(childPath, "/"), isDir) {
		return false
	}
	// An entry whose own path is in the index is tracked, regardless of
	// whether it is a regular file or a directory-shaped entry such as a
	// submodule. Submodule entries' paths are *not* added to trackedDirs
	// (which only records parent chains), so this check has to come first.
	if _, tracked := n.idxMap[childPath]; tracked {
		return false
	}
	if isDir {
		_, hasTrackedDescendant := n.trackedDirs[childPath]
		return !hasTrackedDescendant
	}
	return true
}

func (n *node) newChildNode(file os.FileInfo) (*node, error) {
	path := path.Join(n.path, file.Name())

	node := &node{
		fs:          n.fs,
		submodules:  n.submodules,
		idx:         n.idx,
		idxMap:      n.idxMap,
		trackedDirs: n.trackedDirs,
		options:     n.options,

		// The child inherits this directory's scope and resolves its own on
		// its first listing.
		scope: n.scope,

		path:    path,
		isDir:   file.IsDir(),
		size:    file.Size(),
		mode:    file.Mode(),
		modTime: file.ModTime(),
	}

	if _, isSubmodule := n.submodules[path]; isSubmodule {
		node.isDir = false
	}

	return node, nil
}

func (n *node) calculateHash() {
	if n.isDir {
		n.hash = make([]byte, 24)
		return
	}
	mode, err := filemode.NewFromOSFileMode(n.mode)
	if err != nil {
		n.hash = plumbing.ZeroHash.Bytes()
		return
	}
	if submoduleHash, isSubmodule := n.submodules[n.path]; isSubmodule {
		n.hash = append(submoduleHash.Bytes(), filemode.Submodule.Bytes()...)
		return
	}

	if n.idxMap != nil {
		if entry, ok := n.idxMap[n.path]; ok {
			if n.metadataMatches(entry) {
				n.hash = append(entry.Hash.Bytes(), mode.Bytes()...)
				return
			}
		}
	}

	var hash plumbing.Hash
	if n.mode&os.ModeSymlink != 0 {
		hash = n.doCalculateHashForSymlink()
	} else {
		hash = n.doCalculateHashForRegular()
	}
	n.hash = append(hash.Bytes(), mode.Bytes()...)
}

func (n *node) metadataMatches(entry *index.Entry) bool {
	if entry == nil {
		return false
	}

	if uint32(n.size) != entry.Size {
		return false
	}

	if !n.modTime.IsZero() && !n.modTime.Equal(entry.ModifiedAt) {
		return false
	}

	mode, err := filemode.NewFromOSFileMode(n.mode)
	if err != nil {
		return false
	}

	if mode != entry.Mode {
		return false
	}

	if n.idx != nil && !n.idx.ModTime.IsZero() && !n.modTime.IsZero() {
		if !n.modTime.Before(n.idx.ModTime) {
			return false
		}
	}

	// If we couldn't perform the racy git check (idx is nil or idx.ModTime is zero),
	// we cannot safely rely on metadata alone — force content hashing.
	// This can occur with in-memory storage where the index file timestamp is unavailable.
	if n.idx == nil || n.idx.ModTime.IsZero() {
		return false
	}

	return true
}

// objectFormat returns the object format n's hash is computed in.
func (n *node) objectFormat() format.ObjectFormat {
	if n.options == nil || n.options.ObjectFormat == format.UnsetObjectFormat {
		return format.SHA1
	}
	return n.options.ObjectFormat
}

func (n *node) doCalculateHashForRegular() plumbing.Hash {
	f, err := n.fs.Open(n.path)
	if err != nil {
		return plumbing.ZeroHash
	}
	defer func() { _ = f.Close() }()

	h := plumbing.NewHasher(n.objectFormat(), plumbing.BlobObject, n.size)
	var dst io.Writer = h

	if n.options != nil && n.options.AutoCRLF {
		br := sync.GetBufioReader(f)
		defer sync.PutBufioReader(br)

		stat, err := convert.GetStat(br)
		if err != nil {
			return plumbing.ZeroHash
		}

		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return plumbing.ZeroHash
		}

		if !stat.IsBinary() {
			h.Reset(plumbing.BlobObject, n.size-int64(stat.CRLF))
			dst = convert.NewLFWriter(dst)
		}
	}

	if _, err := ioutil.CopyBufferPool(dst, f); err != nil {
		return plumbing.ZeroHash
	}

	return h.Sum()
}

func (n *node) doCalculateHashForSymlink() plumbing.Hash {
	target, err := n.fs.Readlink(n.path)
	if err != nil {
		return plumbing.ZeroHash
	}

	h := plumbing.NewHasher(n.objectFormat(), plumbing.BlobObject, n.size)
	if _, err := h.Write([]byte(target)); err != nil {
		return plumbing.ZeroHash
	}

	return h.Sum()
}

func (n *node) String() string {
	return n.path
}
