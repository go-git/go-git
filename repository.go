package git

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/osfs"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/internal/archive"
	"github.com/go-git/go-git/v6/internal/pathutil"
	"github.com/go-git/go-git/v6/internal/revision"
	"github.com/go-git/go-git/v6/internal/url"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/client"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/filesystem/dotgit"
	"github.com/go-git/go-git/v6/utils/ioutil"
	"github.com/go-git/go-git/v6/utils/trace"
	"github.com/go-git/go-git/v6/x/plugin"
	xstorage "github.com/go-git/go-git/v6/x/storage"
)

// GitDirName this is a special folder where all the git stuff is.
const GitDirName = ".git"

var (
	// ErrBranchExists an error stating the specified branch already exists
	ErrBranchExists = errors.New("branch already exists")
	// ErrBranchNotFound an error stating the specified branch does not exist
	ErrBranchNotFound = errors.New("branch not found")
	// ErrTagExists an error stating the specified tag already exists
	ErrTagExists = errors.New("tag already exists")
	// ErrTagNotFound an error stating the specified tag does not exist
	ErrTagNotFound = errors.New("tag not found")
	// ErrFetching is returned when the packfile could not be downloaded
	ErrFetching = errors.New("unable to fetch packfile")

	// ErrInvalidReference is returned when the reference is not a tag or branch.
	ErrInvalidReference = errors.New("invalid reference, should be a tag or a branch")
	// ErrRepositoryNotExists is returned when the repository does not exist.
	ErrRepositoryNotExists = errors.New("repository does not exist")
	// ErrRepositoryIncomplete is returned when the repository's commondir path does not exist.
	ErrRepositoryIncomplete = errors.New("repository's commondir path does not exist")
	// ErrRemoteNotFound is returned when the remote is not found.
	ErrRemoteNotFound = errors.New("remote not found")
	// ErrRemoteExists is returned when the remote already exists.
	ErrRemoteExists = errors.New("remote already exists")
	// ErrAnonymousRemoteName is returned when the anonymous remote name is not 'anonymous'.
	ErrAnonymousRemoteName = errors.New("anonymous remote name must be 'anonymous'")
	// ErrWorktreeNotProvided is returned when a worktree should be provided.
	ErrWorktreeNotProvided = errors.New("worktree should be provided")
	// ErrIsBareRepository is returned when the repository is bare.
	ErrIsBareRepository = errors.New("worktree not available in a bare repository")
	// ErrUnableToResolveCommit is returned when a commit cannot be resolved.
	ErrUnableToResolveCommit = errors.New("unable to resolve commit")
	// ErrPackedObjectsNotSupported is returned when packed objects are not supported.
	ErrPackedObjectsNotSupported = errors.New("packed objects not supported")
	// ErrAlternatePathNotSupported is returned when the alternate path is not a file scheme.
	ErrAlternatePathNotSupported = errors.New("alternate path must use the file scheme")
	// ErrUnsupportedMergeStrategy is returned when an unsupported merge strategy is used.
	ErrUnsupportedMergeStrategy = errors.New("unsupported merge strategy")
	// ErrFastForwardMergeNotPossible is returned when it's not possible to fast-forward merge.
	ErrFastForwardMergeNotPossible = errors.New("not possible to fast-forward merge changes")
	// ErrTargetDirNotEmpty is returned when the destination path is not empty.
	ErrTargetDirNotEmpty = errors.New("destination path already exists and is not empty")
	// ErrBareCloneWithWorktree is returned when a bare or mirror clone is
	// requested together with a worktree.
	ErrBareCloneWithWorktree = errors.New("bare clone cannot have a worktree")
)

// Repository represents a git repository
type Repository struct {
	Storer storage.Storer

	r  map[string]*Remote
	wt billy.Filesystem
}

type initOptions struct {
	defaultBranch    plumbing.ReferenceName
	defaultBranchSet bool
	workTree         billy.Filesystem
	objectFormat     formatcfg.ObjectFormat
	partialInit      bool
}

func newInitOptions() initOptions {
	return initOptions{}
}

// InitOption configures repository initialization.
type InitOption func(*initOptions)

// WithDefaultBranch sets the default branch for the new repo (e.g. "refs/heads/master").
// If not used, init.defaultBranch from the global or system config, as returned
// by the registered config loader, is used, falling back to "refs/heads/master"
// when that is unset.
func WithDefaultBranch(b plumbing.ReferenceName) InitOption {
	return func(o *initOptions) {
		o.defaultBranch = b
		o.defaultBranchSet = true
	}
}

// WithWorkTree sets the worktree filesystem for the repo. If not used, or a `nil` is
// passed as argument, will result in a bare repository.
func WithWorkTree(worktree billy.Filesystem) InitOption {
	return func(o *initOptions) {
		o.workTree = worktree
	}
}

// WithObjectFormat sets the repository's object format. Init returns an error
// when the format differs from the one the storer already uses and the storer
// does not implement
// [github.com/go-git/go-git/v6/x/storage.ObjectFormatSetter].
func WithObjectFormat(of formatcfg.ObjectFormat) InitOption {
	return func(o *initOptions) {
		o.objectFormat = of
	}
}

// withPartialInit enables a repository to be only partially initialised.
// This is used when cloning repositories and is reserved for internal use only.
func withPartialInit() InitOption {
	return func(o *initOptions) {
		o.partialInit = true
	}
}

// Init creates an empty git repository, based on the given Storer and worktree.
// The worktree Filesystem is optional, if nil a bare repository is created. If
// the given storer is not empty ErrTargetDirNotEmpty is returned.
//
// The caller owns the given Storer. Init does not close it, including when an
// error is returned.
//
// Unless [WithDefaultBranch] is given, HEAD points to the branch named by
// init.defaultBranch in the system and global config, as returned by the
// registered [plugin.ConfigLoader], or to master when that is unset or no
// loader is registered. Reading it freezes the registered config loader, so a
// later [plugin.Register] of [plugin.ConfigLoader] fails with
// [plugin.ErrFrozen]. Init returns an error when the system or global config
// cannot be loaded, or when init.defaultBranch is not a valid branch name.
func Init(s storage.Storer, opts ...InitOption) (*Repository, error) {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			trace.Performance.Printf("performance: %.9f s: init", time.Since(start).Seconds())
		}()
	}

	options := newInitOptions()
	for _, oFn := range opts {
		if oFn != nil {
			oFn(&options)
		}
	}

	if err := initStorer(s); err != nil {
		return nil, err
	}

	r := newRepository(s, options.workTree)
	_, err := r.Reference(plumbing.HEAD, false)
	switch err {
	case plumbing.ErrReferenceNotFound:
	case nil:
		return nil, ErrTargetDirNotEmpty
	default:
		return nil, err
	}

	// Like git, the default branch is only resolved for a new repository.
	if !options.partialInit {
		if !options.defaultBranchSet {
			b, err := r.defaultBranch()
			if err != nil {
				return nil, err
			}
			options.defaultBranch = b
		}

		if err := options.defaultBranch.Validate(); err != nil {
			return nil, err
		}
	}

	// SHA-1 is the default format, so like git the config is left untouched
	// when the storer already uses SHA-1.
	if of := options.objectFormat; of != formatcfg.UnsetObjectFormat {
		cfg, err := s.Config()
		if err != nil {
			return nil, err
		}

		current := cfg.Extensions.ObjectFormat
		if current == formatcfg.UnsetObjectFormat {
			current = formatcfg.SHA1
		}
		if of != current {
			setter, ok := s.(xstorage.ObjectFormatSetter)
			if !ok {
				return nil, fmt.Errorf("storer does not support object format %q", of)
			}
			if err := setter.SetObjectFormat(of); err != nil {
				return nil, err
			}
		}
	}

	if options.partialInit {
		return r.setInvalidHEAD()
	}

	h := plumbing.NewSymbolicReference(plumbing.HEAD, options.defaultBranch)
	if err := s.SetReference(h); err != nil {
		return nil, err
	}

	return r, r.setWorktreeAndStoragePaths()
}

// defaultBranch returns the branch that HEAD points to in a new repository.
// It reads init.defaultBranch from the system and global config, as returned
// by the registered config loader, and falls back to master when that is
// unset. A key that is present but empty is an error, as in git.
func (r *Repository) defaultBranch() (plumbing.ReferenceName, error) {
	// Use Has before Get so the key is not frozen when no plugin is
	// registered, allowing callers to register one later.
	if !plugin.Has(plugin.ConfigLoader()) {
		return plumbing.Master, nil
	}

	src, err := plugin.Get(plugin.ConfigLoader())
	if err != nil {
		return "", err
	}

	var name string
	var set bool
	// Global is read last so that it takes precedence over system.
	for _, scope := range []config.Scope{config.SystemScope, config.GlobalScope} {
		st, err := src.Load(scope)
		if err != nil {
			return "", err
		}
		cfg, err := st.Config()
		if err != nil {
			return "", err
		}

		switch {
		case cfg.Init.DefaultBranch != "":
			name, set = cfg.Init.DefaultBranch, true
		case cfg.Raw != nil && cfg.Raw.HasSection("init") &&
			cfg.Raw.Section("init").Options.Has("defaultBranch"):
			name, set = "", true
		}
	}

	if !set {
		return plumbing.Master, nil
	}

	b := plumbing.NewBranchReferenceName(name)
	if err := b.Validate(); err != nil {
		return "", fmt.Errorf("invalid branch name: init.defaultBranch = %s: %w", name, err)
	}

	return b, nil
}

func initStorer(s storer.Storer) error {
	if i, ok := s.(storer.Initializer); ok {
		return i.Init()
	}

	return nil
}

func (r *Repository) setWorktreeAndStoragePaths() error {
	if r.wt == nil {
		_ = r.setIsBare(true)
		return nil
	}

	type fsBased interface {
		Filesystem() billy.Filesystem
	}

	// .git file is only created if the storage is file based and the file
	// system is osfs.OS
	fs, isFSBased := r.Storer.(fsBased)
	if !isFSBased {
		return nil
	}

	if err := createDotGitFile(r.wt, fs.Filesystem()); err != nil {
		return err
	}

	return setConfigWorktree(r, r.wt, fs.Filesystem())
}

func createDotGitFile(worktree, storage billy.Filesystem) error {
	path, err := filepath.Rel(worktree.Root(), storage.Root())
	if err != nil {
		path = storage.Root()
	}

	if path == GitDirName {
		// not needed, since the folder is the default place
		return nil
	}

	f, err := worktree.Create(GitDirName)
	if err != nil {
		return err
	}

	defer func() { _ = f.Close() }()
	_, err = fmt.Fprintf(f, "gitdir: %s\n", path)
	return err
}

func setConfigWorktree(r *Repository, worktree, storage billy.Filesystem) error {
	path, err := filepath.Rel(storage.Root(), worktree.Root())
	if err != nil {
		path = worktree.Root()
	}

	if path == ".." {
		// not needed, since the folder is the default place
		return nil
	}

	cfg, err := r.Config()
	if err != nil {
		return err
	}

	cfg.Core.Worktree = path
	return r.Storer.SetConfig(cfg)
}

// Open opens a git repository using the given Storer and worktree filesystem,
// if the given storer is complete empty ErrRepositoryNotExists is returned.
// The worktree can be nil when the repository being opened is bare, if the
// repository is a normal one (not bare) and worktree is nil the err
// ErrWorktreeNotProvided is returned
func Open(s storage.Storer, worktree billy.Filesystem) (*Repository, error) {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			trace.Performance.Printf("performance: %.9f s: open", time.Since(start).Seconds())
		}()
	}

	_, err := s.Reference(plumbing.HEAD)
	if err == plumbing.ErrReferenceNotFound {
		return nil, ErrRepositoryNotExists
	}

	cfg, err := s.Config()
	if err != nil {
		return nil, err
	}

	err = verifyExtensions(s, cfg)
	if err != nil {
		return nil, err
	}

	return newRepository(s, worktree), nil
}

// Clone a repository into the given Storer and worktree Filesystem with the
// given options, if worktree is nil a bare repository is created. If the given
// storer is not empty ErrTargetDirNotEmpty is returned. A bare or mirror clone
// cannot have a worktree, so ErrBareCloneWithWorktree is returned when
// CloneOptions.Bare or CloneOptions.Mirror is set and worktree is not nil.
//
// When the clone leaves HEAD unborn, as for an empty remote, HEAD points to
// the branch named by init.defaultBranch, read as [Init] does through the
// registered config loader, which freezes it. A failure to load the system or
// global config makes the clone fail.
//
// The caller owns the given Storer. Clone does not close it when an error is
// returned, and the storer may then hold a partial clone.
func Clone(s storage.Storer, worktree billy.Filesystem, o *CloneOptions) (*Repository, error) {
	return CloneContext(context.Background(), s, worktree, o)
}

// CloneContext a repository into the given Storer and worktree Filesystem with
// the given options, if worktree is nil a bare repository is created. If the
// given storer is not empty ErrTargetDirNotEmpty is returned. A bare or mirror
// clone cannot have a worktree, so ErrBareCloneWithWorktree is returned when
// CloneOptions.Bare or CloneOptions.Mirror is set and worktree is not nil.
//
// When the clone leaves HEAD unborn, as for an empty remote, HEAD points to
// the branch named by init.defaultBranch, read as [Init] does through the
// registered config loader, which freezes it. A failure to load the system or
// global config makes the clone fail.
//
// The caller owns the given Storer. CloneContext does not close it when an error is
// returned, and the storer may then hold a partial clone.
//
// The provided Context must be non-nil. If the context expires before the
// operation is complete, an error is returned. The context only affects the
// transport operations.
func CloneContext(
	ctx context.Context, s storage.Storer, worktree billy.Filesystem, o *CloneOptions,
) (*Repository, error) {
	if o == nil {
		o = &CloneOptions{}
	}

	// A clone is bare exactly when no worktree is given, so asking for a
	// bare or mirror clone together with a worktree is contradictory.
	if worktree != nil && (o.Bare || o.Mirror) {
		return nil, ErrBareCloneWithWorktree
	}

	r, err := Init(s, withPartialInit())
	if err != nil {
		return nil, err
	}

	o.worktree = worktree

	return r, r.clone(ctx, o)
}

// PlainInit create an empty git repository at the given path. isBare defines
// if the repository will have worktree (non-bare) or not (bare), if the path
// is not empty ErrTargetDirNotEmpty is returned.
//
// Like [Init], PlainInit reads init.defaultBranch through the registered
// config loader unless [WithDefaultBranch] is given, and returns an error when
// the system or global config cannot be loaded.
func PlainInit(path string, isBare bool, options ...InitOption) (*Repository, error) {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			trace.Performance.Printf("performance: %.9f s: plain-init", time.Since(start).Seconds())
		}()
	}

	var wt, dot billy.Filesystem
	var initFn func(s *filesystem.Storage) (*Repository, error)

	o := newInitOptions()
	for _, oFn := range options {
		if oFn != nil {
			oFn(&o)
		}
	}

	var err error
	// go-git/go-git#1610
	if !filepath.IsAbs(path) {
		path, err = filepath.Abs(path)
		if err != nil {
			return nil, err
		}
	}

	if isBare {
		dot = osfs.New(path, osfs.WithBoundOS())
		initFn = func(s *filesystem.Storage) (*Repository, error) {
			return Init(s, options...)
		}
	} else {
		wt = osfs.New(path, osfs.WithBoundOS())
		dot, _ = wt.Chroot(GitDirName)
		initFn = func(s *filesystem.Storage) (*Repository, error) {
			oo := make([]InitOption, 0, 1+len(options))
			oo = append(oo, WithWorkTree(wt))
			oo = append(oo, options...)
			return Init(s, oo...)
		}
	}
	s := filesystem.NewStorageWithOptions(dot, cache.NewObjectLRUDefault(), filesystem.Options{
		ObjectFormat: o.objectFormat,
	})
	r, err := initFn(s)
	if err != nil {
		_ = s.Close()
		return nil, err
	}

	// Init already pointed HEAD at the clone placeholder.
	if o.partialInit {
		return r, nil
	}

	cfg, err := r.Config()
	if err != nil {
		_ = r.Close()
		return nil, err
	}

	err = r.Storer.SetConfig(cfg)
	if err != nil {
		_ = r.Close()
		return nil, err
	}

	return r, err
}

// setInvalidHEAD makes HEAD point to .invalid, acting as a stepping
// stone when initialising a new repository during a clone operation.
// This is required as:
//   - We can't tell what ObjectFormat the new repository requires until
//     the interactions with the remote take place.
//   - We don't want to allow ObjectFormat to be changed on a fully initialised
//     repository - regardless of its ObjectFormat being set explicitly or not.
//
// https://github.com/git/git/blob/ab380cb80b0727f7f2d7f6b17592ae6783e9820c/builtin/clone.c#L1216C60-L1216C68
func (r *Repository) setInvalidHEAD() (*Repository, error) {
	h := plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.Invalid)

	err := r.Storer.SetReference(h)
	if err != nil {
		return nil, err
	}

	return r, nil
}

// PlainOpen opens a git repository from the given path. It detects if the
// repository is bare or a normal one. If the path doesn't contain a valid
// repository ErrRepositoryNotExists is returned
func PlainOpen(path string) (*Repository, error) {
	return PlainOpenWithOptions(path, &PlainOpenOptions{})
}

// PlainOpenWithOptions opens a git repository from the given path with specific
// options. See PlainOpen for more info.
func PlainOpenWithOptions(path string, o *PlainOpenOptions) (*Repository, error) {
	if o == nil {
		o = &PlainOpenOptions{}
	}

	dot, wt, err := dotGitToOSFilesystems(path, o.DetectDotGit)
	if err != nil {
		return nil, err
	}

	if _, err := dot.Stat(""); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrRepositoryNotExists
		}

		return nil, err
	}

	var repositoryFs billy.Filesystem

	dotGitCommon, err := dotGitCommonDirectory(dot)
	if err != nil {
		return nil, err
	}
	repositoryFs = dotgit.NewRepositoryFilesystem(dot, dotGitCommon)

	s := filesystem.NewStorageWithOptions(repositoryFs, cache.NewObjectLRUDefault(), filesystem.Options{
		AlternatesFS: o.AlternatesFS,
	})

	r, err := Open(s, wt)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	return r, nil
}

func dotGitToOSFilesystems(path string, detect bool) (dot, wt billy.Filesystem, err error) {
	path, err = pathutil.ReplaceTildeWithHome(path)
	if err != nil {
		return nil, nil, err
	}

	if path, err = filepath.Abs(path); err != nil {
		return nil, nil, err
	}

	var fs billy.Filesystem
	var fi os.FileInfo
	for {
		fs = osfs.New(path, osfs.WithBoundOS())

		pathinfo, err := fs.Stat("/")
		if !errors.Is(err, os.ErrNotExist) {
			if pathinfo == nil {
				return nil, nil, err
			}
			if !pathinfo.IsDir() && detect {
				fs = osfs.New(filepath.Dir(path), osfs.WithBoundOS())
			}
		}

		fi, err = fs.Stat(GitDirName)
		if err == nil {
			// no error; stop
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			// unknown error; stop
			return nil, nil, err
		}
		if detect {
			// try its parent as long as we haven't reached
			// the root dir
			if dir := filepath.Dir(path); dir != path {
				path = dir
				continue
			}
		}
		// not detecting via parent dirs and the dir does not exist;
		// stop
		return fs, nil, nil
	}

	if fi.IsDir() {
		dot, err = fs.Chroot(GitDirName)
		return dot, fs, err
	}

	dot, err = dotGitFileToOSFilesystem(path, fs)
	if err != nil {
		return nil, nil, err
	}

	return dot, fs, nil
}

func dotGitFileToOSFilesystem(path string, fs billy.Filesystem) (bfs billy.Filesystem, err error) {
	f, err := fs.Open(GitDirName)
	if err != nil {
		return nil, err
	}
	defer ioutil.CheckClose(f, &err)

	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}

	line := string(b)
	const prefix = "gitdir: "
	if !strings.HasPrefix(line, prefix) {
		return nil, fmt.Errorf(".git file has no %s prefix", prefix)
	}

	gitdir, _, _ := strings.Cut(line[len(prefix):], "\n")
	gitdir = strings.TrimSpace(gitdir)
	if filepath.IsAbs(gitdir) {
		return osfs.New(gitdir, osfs.WithBoundOS()), nil
	}

	return osfs.New(fs.Join(path, gitdir), osfs.WithBoundOS()), nil
}

func dotGitCommonDirectory(fs billy.Filesystem) (commonDir billy.Filesystem, err error) {
	f, err := fs.Open("commondir")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer ioutil.CheckClose(f, &err)

	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if len(b) > 0 {
		path := strings.TrimSpace(string(b))
		if filepath.IsAbs(path) {
			commonDir = osfs.New(path, osfs.WithBoundOS())
		} else {
			commonDir = osfs.New(filepath.Join(fs.Root(), path), osfs.WithBoundOS())
		}
		if _, err := commonDir.Stat(""); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, ErrRepositoryIncomplete
			}

			return nil, err
		}
	}

	return commonDir, nil
}

// PlainClone a repository into the path with the given options. If the path is
// not empty ErrTargetDirNotEmpty is returned. Nil options are treated as zero
// CloneOptions, which fail with ErrMissingURL.
//
// PlainClone returns a nil *Repository when it fails. It then removes what the
// clone wrote: the path itself when it did not exist before, or every entry in
// it when it was an existing empty directory, which is kept.
//
// Like [Clone], it reads init.defaultBranch through the registered config
// loader when HEAD is left unborn, and fails when the system or global config
// cannot be loaded.
func PlainClone(path string, o *CloneOptions) (*Repository, error) {
	return PlainCloneContext(context.Background(), path, o)
}

// PlainCloneContext a repository into the path with the given options. If the
// path is not empty ErrTargetDirNotEmpty is returned. Nil options are treated as
// zero CloneOptions, which fail with ErrMissingURL.
//
// PlainCloneContext returns a nil *Repository when it fails. It then removes what the
// clone wrote: the path itself when it did not exist before, or every entry in
// it when it was an existing empty directory, which is kept.
//
// Like [Clone], it reads init.defaultBranch through the registered config
// loader when HEAD is left unborn, and fails when the system or global config
// cannot be loaded.
//
// The provided Context must be non-nil. If the context expires before the
// operation is complete, an error is returned. The context only affects the
// transport operations.
func PlainCloneContext(ctx context.Context, path string, o *CloneOptions) (*Repository, error) {
	empty, err := checkTargetDirIsEmpty(path)
	if err != nil {
		return nil, err
	}
	if !empty {
		return nil, fmt.Errorf("%w %s", ErrTargetDirNotEmpty, path)
	}

	if o == nil {
		o = &CloneOptions{}
	}

	isBare := o.Bare
	if o.Mirror {
		isBare = true
	}
	// Record whether the directory existed before we touched it so we can
	// roll back correctly on failure, matching the behaviour of `git clone`:
	//   - directory didn't exist → remove it entirely on failure
	//   - directory already existed (empty) → remove only content we added
	_, preErr := os.Stat(path)
	dirPreexisted := !os.IsNotExist(preErr)

	r, err := PlainInit(path, isBare, withPartialInit())
	if err != nil {
		return nil, err
	}

	if err := r.clone(ctx, o); err != nil {
		_ = r.Close()
		if dirPreexisted {
			// Restore the directory to its original empty state. It was
			// empty before, so every entry in it was created by the clone.
			// A bare clone writes its files directly under path.
			entries, rerr := os.ReadDir(path)
			if rerr != nil {
				return nil, errors.Join(err, rerr)
			}
			for _, e := range entries {
				_ = os.RemoveAll(filepath.Join(path, e.Name()))
			}
		} else {
			// We created the directory; remove it entirely.
			_ = os.RemoveAll(path)
		}
		return nil, err
	}

	return r, nil
}

func newRepository(s storage.Storer, worktree billy.Filesystem) *Repository {
	repo := &Repository{
		Storer: s,
		wt:     worktree,
		r:      make(map[string]*Remote),
	}

	return repo
}

func checkTargetDirIsEmpty(path string) (empty bool, err error) {
	fi, err := osfs.Default.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}

		return false, err
	}

	if !fi.IsDir() {
		return false, fmt.Errorf("path is not a directory: %s", path)
	}

	files, err := osfs.Default.ReadDir(path)
	if err != nil {
		return false, err
	}

	if len(files) == 0 {
		return true, nil
	}

	return false, nil
}

// Close releases any open resources held by the repository. It must be called
// when the repository is no longer needed. It is safe to call Close on a
// repository backed by memory storage, where it is a no-op.
func (r *Repository) Close() error {
	if c, ok := r.Storer.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// Config return the repository config. In a filesystem backed repository this
// means read the `.git/config`.
func (r *Repository) Config() (*config.Config, error) {
	return r.Storer.Config()
}

// SetConfig marshall and writes the repository config. In a filesystem backed
// repository this means write the `.git/config`. This function should be called
// with the result of `Repository.Config` and never with the output of
// `Repository.ConfigScoped`.
func (r *Repository) SetConfig(cfg *config.Config) error {
	return r.Storer.SetConfig(cfg)
}

// ConfigScoped returns the repository config, merged with requested scope and
// lower. For example if, config.GlobalScope is given the local and global config
// are returned merged in one config value.
func (r *Repository) ConfigScoped(scope config.Scope) (*config.Config, error) {
	// TODO(mcuadros): v6, add this as ConfigOptions.Scoped

	local, err := r.Storer.Config()
	if err != nil {
		return nil, err
	}

	// LocalScope only needs the repository's own config; no plugin required.
	if scope <= config.LocalScope {
		cfg := config.Merge(config.NewConfig(), config.NewConfig(), local)
		return &cfg, nil
	}

	// Use Has before Get so the key is not frozen when no plugin is
	// registered, allowing callers to register one later.
	if !plugin.Has(plugin.ConfigLoader()) {
		return nil, errors.New("no config loader registered")
	}

	src, err := plugin.Get(plugin.ConfigLoader())
	if err != nil {
		return nil, err
	}

	system := config.NewConfig()
	if scope >= config.SystemScope {
		ss, err := src.Load(config.SystemScope)
		if err != nil {
			return nil, err
		}
		system, err = ss.Config()
		if err != nil {
			return nil, err
		}
	}

	global := config.NewConfig()
	if scope >= config.GlobalScope {
		gs, err := src.Load(config.GlobalScope)
		if err != nil {
			return nil, err
		}
		global, err = gs.Config()
		if err != nil {
			return nil, err
		}
	}

	cfg := config.Merge(system, global, local)
	return &cfg, nil
}

// Remote return a remote if exists
func (r *Repository) Remote(name string) (*Remote, error) {
	cfg, err := r.Config()
	if err != nil {
		return nil, err
	}

	c, ok := cfg.Remotes[name]
	if !ok {
		return nil, ErrRemoteNotFound
	}

	return NewRemote(r.Storer, c), nil
}

// Remotes returns a list with all the remotes
func (r *Repository) Remotes() ([]*Remote, error) {
	cfg, err := r.Config()
	if err != nil {
		return nil, err
	}

	remotes := make([]*Remote, len(cfg.Remotes))

	var i int
	for _, c := range cfg.Remotes {
		remotes[i] = NewRemote(r.Storer, c)
		i++
	}

	return remotes, nil
}

// CreateRemote creates a new remote
func (r *Repository) CreateRemote(c *config.RemoteConfig) (*Remote, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}

	remote := NewRemote(r.Storer, c)

	cfg, err := r.Config()
	if err != nil {
		return nil, err
	}

	if _, ok := cfg.Remotes[c.Name]; ok {
		return nil, ErrRemoteExists
	}

	cfg.Remotes[c.Name] = c
	return remote, r.Storer.SetConfig(cfg)
}

// CreateRemoteAnonymous creates a new anonymous remote. c.Name must be "anonymous".
// It's used like 'git fetch git@github.com:src-d/go-git.git master:master'.
func (r *Repository) CreateRemoteAnonymous(c *config.RemoteConfig) (*Remote, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}

	if c.Name != "anonymous" {
		return nil, ErrAnonymousRemoteName
	}

	remote := NewRemote(r.Storer, c)

	return remote, nil
}

// DeleteRemote delete a remote from the repository and delete the config
func (r *Repository) DeleteRemote(name string) error {
	cfg, err := r.Config()
	if err != nil {
		return err
	}

	if _, ok := cfg.Remotes[name]; !ok {
		return ErrRemoteNotFound
	}

	delete(cfg.Remotes, name)
	return r.Storer.SetConfig(cfg)
}

// Branch return a Branch if exists
func (r *Repository) Branch(name string) (*config.Branch, error) {
	cfg, err := r.Config()
	if err != nil {
		return nil, err
	}

	b, ok := cfg.Branches[name]
	if !ok {
		return nil, ErrBranchNotFound
	}

	return b, nil
}

// CreateBranch creates a new branch configuration. The name must satisfy
// plumbing.ValidateBranchName; these creation rules do not apply when reading
// existing branch configurations.
func (r *Repository) CreateBranch(c *config.Branch) error {
	if err := c.Validate(); err != nil {
		return err
	}

	// The creation rules live here rather than in Branch.Validate, which also
	// runs when a config file is read: a repository whose config already names
	// a branch go-git would decline to create still has to open.
	if err := plumbing.ValidateBranchName(c.Name); err != nil {
		return err
	}

	cfg, err := r.Config()
	if err != nil {
		return err
	}

	if _, ok := cfg.Branches[c.Name]; ok {
		return ErrBranchExists
	}

	cfg.Branches[c.Name] = c
	return r.Storer.SetConfig(cfg)
}

// DeleteBranch delete a Branch from the repository and delete the config
func (r *Repository) DeleteBranch(name string) error {
	name = strings.TrimPrefix(name, "refs/heads/")

	cfg, err := r.Config()
	if err != nil {
		return err
	}

	if _, ok := cfg.Branches[name]; !ok {
		return ErrBranchNotFound
	}

	delete(cfg.Branches, name)
	return r.Storer.SetConfig(cfg)
}

// CreateTag creates a tag. If opts is included, the tag is an annotated tag,
// otherwise a lightweight tag is created.
// The shorthand name must satisfy plumbing.ValidateTagName.
func (r *Repository) CreateTag(name string, hash plumbing.Hash, opts *CreateTagOptions) (*plumbing.Reference, error) {
	if err := plumbing.ValidateTagName(name); err != nil {
		return nil, err
	}

	rname := plumbing.NewTagReferenceName(name)

	_, err := r.Storer.Reference(rname)
	switch err {
	case nil:
		// Tag exists, this is an error
		return nil, ErrTagExists
	case plumbing.ErrReferenceNotFound:
		// Tag missing, available for creation, pass this
	default:
		// Some other error
		return nil, err
	}

	var target plumbing.Hash
	if opts != nil {
		target, err = r.createTagObject(name, hash, opts)
		if err != nil {
			return nil, err
		}
	} else {
		target = hash
	}

	ref := plumbing.NewHashReference(rname, target)
	if err = r.Storer.SetReference(ref); err != nil {
		return nil, err
	}

	return ref, nil
}

func (r *Repository) createTagObject(name string, hash plumbing.Hash, opts *CreateTagOptions) (plumbing.Hash, error) {
	if err := opts.Validate(r, hash); err != nil {
		return plumbing.ZeroHash, err
	}

	rawobj, err := object.GetObject(r.Storer, hash)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	tag := &object.Tag{
		Name:       name,
		Tagger:     *opts.Tagger,
		Message:    opts.Message,
		TargetType: rawobj.Type(),
		Target:     hash,
	}

	signer := opts.Signer
	if signer == nil {
		cfg, err := r.ConfigScoped(config.SystemScope)
		if err == nil && cfg != nil && cfg.Tag.GpgSign.IsTrue() {
			// Use Has before Get so the key is not frozen when no plugin is
			// registered, allowing callers to register one later.
			if !plugin.Has(plugin.ObjectSigner()) {
				return plumbing.ZeroHash, fmt.Errorf("%w: tag.gpgSign is enabled, disable it, pass a Signer or register an ObjectSigner plugin", ErrNoObjectSigner)
			}

			signer, err = plugin.Get(plugin.ObjectSigner())
			if err != nil {
				return plumbing.ZeroHash, fmt.Errorf("get object signer: %w", err)
			}
		}
	}

	if signer != nil {
		sig, err := r.buildTagSignature(tag, signer)
		if err != nil {
			return plumbing.ZeroHash, err
		}

		tag.Signature = sig
	}

	obj := r.Storer.NewEncodedObject()
	if err := tag.Encode(obj); err != nil {
		return plumbing.ZeroHash, err
	}

	return r.Storer.SetEncodedObject(obj)
}

func (r *Repository) buildTagSignature(tag *object.Tag, signer Signer) (string, error) {
	encoded := &plumbing.MemoryObject{}
	if err := tag.Encode(encoded); err != nil {
		return "", err
	}

	rdr, err := encoded.Reader()
	if err != nil {
		return "", err
	}

	// TODO: thread a caller-supplied context once CreateTag accepts one.
	b, err := signer.Sign(context.TODO(), rdr)
	if err != nil {
		return "", err
	}

	return string(b), nil
}

// Tag returns the tag reference with the given shorthand name.
//
// The name is appended to "refs/tags/" verbatim, not cleaned as a path, so
// "../heads/main" denotes refs/tags/../heads/main rather than refs/heads/main,
// and "./v1.0" denotes refs/tags/./v1.0 rather than refs/tags/v1.0. Git splices
// a tag shorthand the same way.
//
// The Storer decides whether it can hold such a name, so the error varies with
// it: filesystem storage returns one wrapping plumbing.ErrInvalidReferenceName,
// while a Storer that keys references by name holds no entry under it and Tag
// returns ErrTagNotFound.
//
// https://github.com/git/git/blob/1630431f326e15fcde608827b5ff38422528eb59/builtin/tag.c#L106-L127
//
// To find out whether the tag is an annotated tag, call TagObject on the hash
// of the returned reference:
//
//	ref, err := r.Tag("v0.1.0")
//	if err != nil {
//	  // Handle error
//	}
//
//	obj, err := r.TagObject(ref.Hash())
//	switch err {
//	case nil:
//	  // Tag object present
//	case plumbing.ErrObjectNotFound:
//	  // Not a tag object
//	default:
//	  // Some other error
//	}
func (r *Repository) Tag(name string) (*plumbing.Reference, error) {
	ref, err := r.Reference(plumbing.NewTagReferenceName(name), false)
	if err != nil {
		if err == plumbing.ErrReferenceNotFound {
			// Return a friendly error for this one, versus just ReferenceNotFound.
			return nil, ErrTagNotFound
		}

		return nil, err
	}

	return ref, nil
}

// DeleteTag removes the tag reference with the given shorthand name.
//
// The name is appended to "refs/tags/" as Tag describes. DeleteTag resolves it
// through Tag first, so it reports Tag's error and removes nothing for a name
// that denotes no tag.
func (r *Repository) DeleteTag(name string) error {
	_, err := r.Tag(name)
	if err != nil {
		return err
	}

	return r.Storer.RemoveReference(plumbing.NewTagReferenceName(name))
}

func (r *Repository) resolveToCommitHash(h plumbing.Hash) (plumbing.Hash, error) {
	obj, err := r.Storer.EncodedObject(plumbing.AnyObject, h)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	switch obj.Type() {
	case plumbing.TagObject:
		t, err := object.DecodeTag(r.Storer, obj)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		return r.resolveToCommitHash(t.Target)
	case plumbing.CommitObject:
		return h, nil
	default:
		return plumbing.ZeroHash, ErrUnableToResolveCommit
	}
}

// Clone clones a remote repository
func (r *Repository) clone(ctx context.Context, o *CloneOptions) error {
	if trace.Performance.Enabled() {
		start := time.Now()
		defer func() {
			url := ""
			if o != nil {
				url = o.URL
			}
			trace.Performance.Printf("performance: %.9f s: git command: git clone %s", time.Since(start).Seconds(), url)
		}()
	}

	if err := o.Validate(); err != nil {
		return err
	}

	// PlainClone and Clone have two different execution paths, the former
	// populates r.wt, while the latter doesn't. A refactoring is in order to
	// better align both approaches.
	if r.wt == nil {
		r.wt = o.worktree
	}

	c := &config.RemoteConfig{
		Name:   o.RemoteName,
		URLs:   []string{o.URL},
		Fetch:  r.cloneRefSpec(o),
		Mirror: o.Mirror,
	}

	if _, err := r.CreateRemote(c); err != nil {
		return err
	}

	// When the repository to clone is on the local machine,
	// instead of using hard links, automatically setup .git/objects/info/alternates
	// to share the objects with the source repository
	if o.Shared {
		if !url.IsLocalEndpoint(o.URL) {
			return ErrAlternatePathNotSupported
		}
		altpath := o.URL
		remoteRepo, err := PlainOpen(o.URL)
		if err != nil {
			return fmt.Errorf("failed to open remote repository: %w", err)
		}
		defer func() { _ = remoteRepo.Close() }()
		conf, err := remoteRepo.Config()
		if err != nil {
			return fmt.Errorf("failed to read remote repository configuration: %w", err)
		}
		if !conf.Core.IsBare {
			altpath = path.Join(altpath, GitDirName)
		}
		if err := r.Storer.AddAlternate(altpath); err != nil {
			return fmt.Errorf("failed to add alternate file to git objects dir: %w", err)
		}
	}

	ref, err := r.fetchAndUpdateReferences(ctx, &FetchOptions{
		RefSpecs:      c.Fetch,
		Depth:         o.Depth,
		ClientOptions: o.ClientOptions,
		Progress:      o.Progress,
		Tags:          o.Tags,
		RemoteName:    o.RemoteName,
		Filter:        o.Filter,
	}, o.ReferenceName)

	hr, err1 := r.Storer.Reference(plumbing.HEAD)
	if err1 == nil && hr.Target() == plumbing.Invalid {
		branch, berr := r.defaultBranch()
		if berr != nil {
			return errors.Join(err, berr)
		}
		_ = r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, branch))
	}

	if o.AllowEmptyRepo && errors.Is(err, transport.ErrEmptyRemoteRepository) {
		// Like git, a reference requested explicitly must exist in the remote.
		if o.ReferenceName != plumbing.HEAD {
			return fmt.Errorf("remote branch %s not found in upstream %s: %w",
				o.ReferenceName.Short(), o.RemoteName, plumbing.ErrReferenceNotFound)
		}

		if err := r.setWorktreeAndStoragePaths(); err != nil {
			return err
		}

		if r.wt == nil || o.Mirror {
			return nil
		}

		// Like git, track the unborn branch so that the first pull or push
		// after a commit knows its upstream.
		head, err := r.Storer.Reference(plumbing.HEAD)
		if err != nil {
			return err
		}
		if !head.Target().IsBranch() {
			return nil
		}

		return r.createCloneBranchConfig(o, head.Target())
	}

	if err != nil {
		return err
	}

	err = r.setWorktreeAndStoragePaths()
	if err != nil {
		return err
	}

	if r.wt != nil && !o.NoCheckout {
		w, err := r.Worktree()
		if err != nil {
			return err
		}

		head, err := r.Head()
		if err != nil {
			return err
		}

		if err := w.Reset(&ResetOptions{
			Mode:   MergeReset,
			Commit: head.Hash(),
		}); err != nil {
			return err
		}

		if o.RecurseSubmodules != NoRecurseSubmodules {
			if err := w.updateSubmodules(ctx, &SubmoduleUpdateOptions{
				RecurseSubmodules: o.RecurseSubmodules,
				Depth: func() int {
					if o.ShallowSubmodules {
						return 1
					}
					return 0
				}(),
				ClientOptions: o.ClientOptions,
			}); err != nil {
				return err
			}
		}
	}

	if err := r.updateRemoteConfigIfNeeded(o, c, ref); err != nil {
		return err
	}

	if !o.Mirror && ref.Name().IsBranch() {
		if err := r.createCloneBranchConfig(o, ref.Name()); err != nil {
			return err
		}
	}

	return nil
}

// createCloneBranchConfig records the remote and merge settings of the
// branch checked out by a clone.
func (r *Repository) createCloneBranchConfig(o *CloneOptions, branchRef plumbing.ReferenceName) error {
	remote := o.RemoteName
	if remote == "" {
		remote = DefaultRemoteName
	}

	return r.CreateBranch(&config.Branch{
		Name:   branchRef.Short(),
		Remote: remote,
		Merge:  branchRef,
	})
}

const (
	refspecTag              = "+refs/tags/%s:refs/tags/%[1]s"
	refspecSingleBranch     = "+refs/heads/%s:refs/remotes/%s/%[1]s"
	refspecSingleBranchHEAD = "+HEAD:refs/remotes/%s/HEAD"
)

func (r *Repository) cloneRefSpec(o *CloneOptions) []config.RefSpec {
	switch {
	case o.Mirror:
		return []config.RefSpec{"+refs/*:refs/*"}
	case o.ReferenceName.IsTag():
		return []config.RefSpec{
			config.RefSpec(fmt.Sprintf(refspecTag, o.ReferenceName.Short())),
		}
	case o.SingleBranch && o.ReferenceName == plumbing.HEAD:
		return []config.RefSpec{
			config.RefSpec(fmt.Sprintf(refspecSingleBranchHEAD, o.RemoteName)),
		}
	case o.SingleBranch:
		return []config.RefSpec{
			config.RefSpec(fmt.Sprintf(refspecSingleBranch, o.ReferenceName.Short(), o.RemoteName)),
		}
	default:
		return []config.RefSpec{
			config.RefSpec(fmt.Sprintf(config.DefaultFetchRefSpec, o.RemoteName)),
		}
	}
}

func (r *Repository) setIsBare(isBare bool) error {
	cfg, err := r.Config()
	if err != nil {
		return err
	}

	cfg.Core.IsBare = isBare
	return r.Storer.SetConfig(cfg)
}

func (r *Repository) updateRemoteConfigIfNeeded(o *CloneOptions, c *config.RemoteConfig, _ *plumbing.Reference) error {
	if !o.SingleBranch {
		return nil
	}

	c.Fetch = r.cloneRefSpec(o)

	cfg, err := r.Config()
	if err != nil {
		return err
	}

	cfg.Remotes[c.Name] = c
	return r.Storer.SetConfig(cfg)
}

func (r *Repository) fetchAndUpdateReferences(
	ctx context.Context, o *FetchOptions, ref plumbing.ReferenceName,
) (*plumbing.Reference, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}

	remote, err := r.Remote(o.RemoteName)
	if err != nil {
		return nil, err
	}

	objsUpdated := true
	remoteRefs, err := remote.fetch(ctx, o)
	switch err {
	case NoErrAlreadyUpToDate:
		objsUpdated = false
	case packfile.ErrEmptyPackfile:
		return nil, ErrFetching
	case nil:
		// continue
	default:
		return nil, err
	}

	resolvedRef, err := expandRef(remoteRefs, ref)
	if err != nil {
		return nil, err
	}

	refsUpdated, err := r.updateReferences(remote.c.Fetch, resolvedRef)
	if err != nil {
		return nil, err
	}

	if !objsUpdated && !refsUpdated {
		return nil, NoErrAlreadyUpToDate
	}

	return resolvedRef, nil
}

func (r *Repository) updateReferences(spec []config.RefSpec,
	resolvedRef *plumbing.Reference,
) (updated bool, err error) {
	if !resolvedRef.Name().IsBranch() {
		// Detached HEAD mode
		h, err := r.resolveToCommitHash(resolvedRef.Hash())
		if err != nil {
			return false, err
		}
		head := plumbing.NewHashReference(plumbing.HEAD, h)
		return updateReferenceStorerIfNeeded(r.Storer, head)
	}

	remoteHeadRefs := r.calculateRemoteHeadReference(spec, resolvedRef)
	refs := make([]*plumbing.Reference, 0, 2+len(remoteHeadRefs))
	refs = append(refs,
		// Create local reference for the resolved ref
		resolvedRef,
		// Create local symbolic HEAD
		plumbing.NewSymbolicReference(plumbing.HEAD, resolvedRef.Name()),
	)
	refs = append(refs, remoteHeadRefs...)

	for _, ref := range refs {
		u, err := updateReferenceStorerIfNeeded(r.Storer, ref)
		if err != nil {
			return updated, err
		}

		if u {
			updated = true
		}
	}

	return updated, err
}

func (r *Repository) calculateRemoteHeadReference(spec []config.RefSpec,
	resolvedHead *plumbing.Reference,
) []*plumbing.Reference {
	var refs []*plumbing.Reference

	// Create resolved HEAD reference with remote prefix if it does not
	// exist. This is needed when using single branch and HEAD.
	for _, rs := range spec {
		name := resolvedHead.Name()
		if !rs.Match(name) {
			continue
		}

		name = rs.Dst(name)
		_, err := r.Storer.Reference(name)
		if err == plumbing.ErrReferenceNotFound {
			refs = append(refs, plumbing.NewHashReference(name, resolvedHead.Hash()))
		}
	}

	return refs
}

func checkAndUpdateReferenceStorerIfNeeded(
	s storer.ReferenceStorer, r, old *plumbing.Reference) (
	updated bool, err error,
) {
	p, err := s.Reference(r.Name())
	if err != nil && err != plumbing.ErrReferenceNotFound {
		return false, err
	}

	// we use the string method to compare references, is the easiest way
	if err == plumbing.ErrReferenceNotFound || r.String() != p.String() {
		if err := s.CheckAndSetReference(r, old); err != nil {
			return false, err
		}

		return true, nil
	}

	return false, nil
}

func updateReferenceStorerIfNeeded(
	s storer.ReferenceStorer, r *plumbing.Reference,
) (updated bool, err error) {
	return checkAndUpdateReferenceStorerIfNeeded(s, r, nil)
}

// Fetch fetches references along with the objects necessary to complete
// their histories, from the remote named as FetchOptions.RemoteName.
//
// Returns nil if the operation is successful, NoErrAlreadyUpToDate if there are
// no changes to be fetched, or an error.
func (r *Repository) Fetch(o *FetchOptions) error {
	return r.FetchContext(context.Background(), o)
}

// FetchContext fetches references along with the objects necessary to complete
// their histories, from the remote named as FetchOptions.RemoteName.
//
// Returns nil if the operation is successful, NoErrAlreadyUpToDate if there are
// no changes to be fetched, or an error.
//
// The provided Context must be non-nil. If the context expires before the
// operation is complete, an error is returned. The context only affects the
// transport operations.
func (r *Repository) FetchContext(ctx context.Context, o *FetchOptions) error {
	if err := o.Validate(); err != nil {
		return err
	}

	remote, err := r.Remote(o.RemoteName)
	if err != nil {
		return err
	}

	return remote.FetchContext(ctx, o)
}

// Push performs a push to the remote. Returns NoErrAlreadyUpToDate if
// the remote was already up-to-date, from the remote named as
// FetchOptions.RemoteName.
//
// Returns ErrUnmatchedRefSpec if the source of an explicit refspec matches
// nothing locally.
func (r *Repository) Push(o *PushOptions) error {
	return r.PushContext(context.Background(), o)
}

// PushContext performs a push to the remote. Returns NoErrAlreadyUpToDate if
// the remote was already up-to-date, from the remote named as
// FetchOptions.RemoteName.
//
// The provided Context must be non-nil. If the context expires before the
// operation is complete, an error is returned. The context only affects the
// transport operations.
func (r *Repository) PushContext(ctx context.Context, o *PushOptions) error {
	if err := o.Validate(); err != nil {
		return err
	}

	remote, err := r.Remote(o.RemoteName)
	if err != nil {
		return err
	}

	return remote.PushContext(ctx, o)
}

// ArchiveOptions stores the options for the Archive operation.
type ArchiveOptions struct {
	// Format is the archive format.
	// Archive supports tar, tar.gz, tgz, and zip locally.
	// ArchiveRemote passes the format through to the remote server, so
	// supported values are server-dependent.
	// Defaults to tar.
	Format string
	// Prefix is an optional prefix to prepend to each pathname.
	Prefix string
	// Treeish is the tree-ish object to archive (commit, tag, or tree).
	Treeish string
	// Paths is an optional list of paths to include in the archive.
	// If empty, all paths are included.
	Paths []string
	// ClientOptions are options for the transport client (used by ArchiveRemote).
	ClientOptions []client.Option
	// Progress receives human-readable status from the remote server.
	// Only used by ArchiveRemote, ignored by Archive.
	Progress sideband.Progress
}

// Validate validates the ArchiveOptions.
func (o *ArchiveOptions) Validate() error {
	if o.Treeish == "" {
		return errors.New("tree-ish is required")
	}

	if o.Prefix != "" && archive.HasInvalidPrefix(o.Prefix) {
		return fmt.Errorf("%w: %s", archive.ErrInvalidPrefix, o.Prefix)
	}

	return nil
}

// Archive creates an archive from the local repository.
// It returns an io.ReadCloser that yields the archive data.
// The caller must close the returned ReadCloser.
func (r *Repository) Archive(o *ArchiveOptions) (io.ReadCloser, error) {
	return r.ArchiveContext(context.Background(), o)
}

// ArchiveContext creates an archive from the local repository.
// The provided Context can be used to cancel the operation.
func (r *Repository) ArchiveContext(ctx context.Context, o *ArchiveOptions) (io.ReadCloser, error) {
	if o == nil {
		o = &ArchiveOptions{}
	}
	if err := o.Validate(); err != nil {
		return nil, err
	}

	format := o.Format
	if format == "" {
		format = "tar"
	}

	if !slices.Contains(archive.SupportedFormats(), format) {
		return nil, fmt.Errorf("%w: %s", archive.ErrUnsupportedFormat, format)
	}

	// Always allow unreachable refs for local archives.
	tree, commitHash, commitTime, err := archive.ResolveTreeish(r.Storer, o.Treeish, true)
	if err != nil {
		return nil, err
	}

	prefix := o.Prefix
	paths := slices.Clone(o.Paths)

	pr, pw := io.Pipe()
	cw := ioutil.NewContextWriter(ctx, pw)
	go func() {
		err := archive.WriteArchive(r.Storer, cw, tree, commitHash, commitTime, format, prefix, paths)
		_ = pw.CloseWithError(err)
	}()

	return pr, nil
}

// Log returns the commit history from the given LogOptions.
func (r *Repository) Log(o *LogOptions) (object.CommitIter, error) {
	fn := commitIterFunc(o.Order)
	if fn == nil {
		return nil, fmt.Errorf("invalid Order=%v", o.Order)
	}

	var (
		it  object.CommitIter
		err error
	)
	if o.All {
		it, err = r.logAll(fn)
	} else {
		it, err = r.log(o.From, fn)
	}

	if err != nil {
		return nil, err
	}

	if o.FileName != nil {
		// for `git log --all` also check parent (if the next commit comes from the real parent)
		it = r.logWithFile(*o.FileName, it, o.All)
	}
	if o.PathFilter != nil {
		it = r.logWithPathFilter(o.PathFilter, it, o.All)
	}

	if o.Since != nil || o.Until != nil || !o.To.IsZero() {
		limitOptions := object.LogLimitOptions{Since: o.Since, Until: o.Until, TailHash: o.To}
		it = r.logWithLimit(it, limitOptions)
	}

	return it, nil
}

func (r *Repository) log(from plumbing.Hash, commitIterFunc func(*object.Commit) object.CommitIter) (object.CommitIter, error) {
	h := from
	if from.IsZero() {
		head, err := r.Head()
		if err != nil {
			return nil, err
		}

		h = head.Hash()
	}

	commit, err := r.CommitObject(h)
	if err != nil {
		return nil, err
	}
	return commitIterFunc(commit), nil
}

func (r *Repository) logAll(commitIterFunc func(*object.Commit) object.CommitIter) (object.CommitIter, error) {
	return object.NewCommitAllIter(r.Storer, commitIterFunc)
}

func (*Repository) logWithFile(fileName string, commitIter object.CommitIter, checkParent bool) object.CommitIter {
	return object.NewCommitPathIterFromIter(
		func(path string) bool {
			return path == fileName
		},
		commitIter,
		checkParent,
	)
}

func (*Repository) logWithPathFilter(pathFilter func(string) bool, commitIter object.CommitIter, checkParent bool) object.CommitIter {
	return object.NewCommitPathIterFromIter(
		pathFilter,
		commitIter,
		checkParent,
	)
}

func (*Repository) logWithLimit(commitIter object.CommitIter, limitOptions object.LogLimitOptions) object.CommitIter {
	return object.NewCommitLimitIterFromIter(commitIter, limitOptions)
}

func commitIterFunc(order LogOrder) func(c *object.Commit) object.CommitIter {
	switch order {
	case LogOrderDefault:
		return func(c *object.Commit) object.CommitIter {
			return object.NewCommitPreorderIter(c, nil, nil)
		}
	case LogOrderDFS:
		return func(c *object.Commit) object.CommitIter {
			return object.NewCommitPreorderIter(c, nil, nil)
		}
	case LogOrderDFSPost:
		return func(c *object.Commit) object.CommitIter {
			return object.NewCommitPostorderIter(c, nil)
		}
	case LogOrderBSF:
		return func(c *object.Commit) object.CommitIter {
			return object.NewCommitIterBSF(c, nil, nil)
		}
	case LogOrderCommitterTime:
		return func(c *object.Commit) object.CommitIter {
			return object.NewCommitIterCTime(c, nil, nil)
		}
	case LogOrderDFSPostFirstParent:
		return func(c *object.Commit) object.CommitIter {
			return object.NewCommitPostorderIterFirstParent(c, nil)
		}
	}
	return nil
}

// Tags returns all the tag References in a repository.
//
// If you want to check to see if the tag is an annotated tag, you can call
// TagObject on the hash Reference passed in through ForEach:
//
//	iter, err := r.Tags()
//	if err != nil {
//	  // Handle error
//	}
//
//	if err := iter.ForEach(func (ref *plumbing.Reference) error {
//	  obj, err := r.TagObject(ref.Hash())
//	  switch err {
//	  case nil:
//	    // Tag object present
//	  case plumbing.ErrObjectNotFound:
//	    // Not a tag object
//	  default:
//	    // Some other error
//	    return err
//	  }
//	}); err != nil {
//	  // Handle outer iterator error
//	}
func (r *Repository) Tags() (storer.ReferenceIter, error) {
	refIter, err := r.Storer.IterReferences()
	if err != nil {
		return nil, err
	}

	return storer.NewReferenceFilteredIter(
		func(r *plumbing.Reference) bool {
			return r.Name().IsTag()
		}, refIter,
	), nil
}

// Branches returns all the References that are Branches.
func (r *Repository) Branches() (storer.ReferenceIter, error) {
	refIter, err := r.Storer.IterReferences()
	if err != nil {
		return nil, err
	}

	return storer.NewReferenceFilteredIter(
		func(r *plumbing.Reference) bool {
			return r.Name().IsBranch()
		}, refIter,
	), nil
}

// Notes returns all the References that are notes. For more information:
// https://git-scm.com/docs/git-notes
func (r *Repository) Notes() (storer.ReferenceIter, error) {
	refIter, err := r.Storer.IterReferences()
	if err != nil {
		return nil, err
	}

	return storer.NewReferenceFilteredIter(
		func(r *plumbing.Reference) bool {
			return r.Name().IsNote()
		}, refIter,
	), nil
}

// TreeObject return a Tree with the given hash. If not found
// plumbing.ErrObjectNotFound is returned
func (r *Repository) TreeObject(h plumbing.Hash) (*object.Tree, error) {
	return object.GetTree(r.Storer, h)
}

// TreeObjects returns an unsorted TreeIter with all the trees in the repository
func (r *Repository) TreeObjects() (*object.TreeIter, error) {
	iter, err := r.Storer.IterEncodedObjects(plumbing.TreeObject)
	if err != nil {
		return nil, err
	}

	return object.NewTreeIter(r.Storer, iter), nil
}

// CommitObject return a Commit with the given hash. If not found
// plumbing.ErrObjectNotFound is returned.
func (r *Repository) CommitObject(h plumbing.Hash) (*object.Commit, error) {
	return object.GetCommit(r.Storer, h)
}

// CommitObjects returns an unsorted CommitIter with all the commits in the repository.
func (r *Repository) CommitObjects() (object.CommitIter, error) {
	iter, err := r.Storer.IterEncodedObjects(plumbing.CommitObject)
	if err != nil {
		return nil, err
	}

	return object.NewCommitIter(r.Storer, iter), nil
}

// BlobObject returns a Blob with the given hash. If not found
// plumbing.ErrObjectNotFound is returned.
func (r *Repository) BlobObject(h plumbing.Hash) (*object.Blob, error) {
	return object.GetBlob(r.Storer, h)
}

// BlobObjects returns an unsorted BlobIter with all the blobs in the repository.
func (r *Repository) BlobObjects() (*object.BlobIter, error) {
	iter, err := r.Storer.IterEncodedObjects(plumbing.BlobObject)
	if err != nil {
		return nil, err
	}

	return object.NewBlobIter(r.Storer, iter), nil
}

// TagObject returns a Tag with the given hash. If not found
// plumbing.ErrObjectNotFound is returned. This method only returns
// annotated Tags, no lightweight Tags.
func (r *Repository) TagObject(h plumbing.Hash) (*object.Tag, error) {
	return object.GetTag(r.Storer, h)
}

// TagObjects returns a unsorted TagIter that can step through all of the annotated
// tags in the repository.
func (r *Repository) TagObjects() (*object.TagIter, error) {
	iter, err := r.Storer.IterEncodedObjects(plumbing.TagObject)
	if err != nil {
		return nil, err
	}

	return object.NewTagIter(r.Storer, iter), nil
}

// Object returns an Object with the given hash. If not found
// plumbing.ErrObjectNotFound is returned.
func (r *Repository) Object(t plumbing.ObjectType, h plumbing.Hash) (object.Object, error) {
	obj, err := r.Storer.EncodedObject(t, h)
	if err != nil {
		return nil, err
	}

	return object.DecodeObject(r.Storer, obj)
}

// Objects returns an unsorted ObjectIter with all the objects in the repository.
func (r *Repository) Objects() (*object.ObjectIter, error) {
	iter, err := r.Storer.IterEncodedObjects(plumbing.AnyObject)
	if err != nil {
		return nil, err
	}

	return object.NewObjectIter(r.Storer, iter), nil
}

// Head returns the reference where HEAD is pointing to.
func (r *Repository) Head() (*plumbing.Reference, error) {
	return storer.ResolveReference(r.Storer, plumbing.HEAD)
}

// Reference returns the reference for a given reference name. If resolved is
// true, any symbolic reference will be resolved.
func (r *Repository) Reference(name plumbing.ReferenceName, resolved bool) (
	*plumbing.Reference, error,
) {
	if resolved {
		return storer.ResolveReference(r.Storer, name)
	}

	return r.Storer.Reference(name)
}

// References returns an unsorted ReferenceIter for all references.
func (r *Repository) References() (storer.ReferenceIter, error) {
	return r.Storer.IterReferences()
}

// Worktree returns a worktree based on the given fs, if nil the default
// worktree will be used.
func (r *Repository) Worktree() (*Worktree, error) {
	if r.wt == nil {
		return nil, ErrIsBareRepository
	}

	protectNTFS := defaultProtectNTFS()
	protectHFS := defaultProtectHFS()
	if cfg, err := r.Config(); err == nil {
		if cfg.Core.ProtectNTFS.IsSet() {
			protectNTFS = cfg.Core.ProtectNTFS.IsTrue()
		}
		if cfg.Core.ProtectHFS.IsSet() {
			protectHFS = cfg.Core.ProtectHFS.IsTrue()
		}
	}

	return &Worktree{r: r, filesystem: newWorktreeFilesystem(r.wt, protectNTFS, protectHFS)}, nil
}

func expandRef(s storer.ReferenceStorer, ref plumbing.ReferenceName) (*plumbing.Reference, error) {
	// For improving troubleshooting, this preserves the error for the provided `ref`,
	// and returns the error for that specific ref in case all parse rules fails.
	var ret error
	for _, rule := range plumbing.RefRevParseRules {
		resolvedRef, err := storer.ResolveReference(s, plumbing.ReferenceName(fmt.Sprintf(rule, ref)))

		if err == nil {
			return resolvedRef, nil
		} else if ret == nil {
			ret = err
		}
	}

	return nil, ret
}

// ResolveRevision resolves revision to corresponding hash. It will always
// resolve to a commit hash, not a tree or annotated tag.
//
// Implemented resolvers : HEAD, branch, tag, heads/branch, refs/heads/branch,
// refs/tags/tag, refs/remotes/origin/branch, refs/remotes/origin/HEAD, tilde and caret (HEAD~1, master~^, tag~2, ref/heads/master~1, ...), selection by text (HEAD^{/fix nasty bug}), hash (prefix and full)
func (r *Repository) ResolveRevision(in plumbing.Revision) (*plumbing.Hash, error) {
	rev := in.String()
	if rev == "" {
		return &plumbing.ZeroHash, plumbing.ErrReferenceNotFound
	}

	p := revision.NewParserFromString(rev)
	items, err := p.Parse()
	if err != nil {
		return nil, err
	}

	var commit *object.Commit

	for _, item := range items {
		switch item := item.(type) {
		case revision.Ref:
			revisionRef := item

			var tryHashes []plumbing.Hash

			tryHashes = append(tryHashes, r.resolveHashPrefix(string(revisionRef))...)

			ref, err := expandRef(r.Storer, plumbing.ReferenceName(revisionRef))
			if err == nil {
				tryHashes = append(tryHashes, ref.Hash())
			}

			// in ambiguous cases, `git rev-parse` will emit a warning, but
			// will always return the oid in preference to a ref; we don't have
			// the ability to emit a warning here, so (for speed purposes)
			// don't bother to detect the ambiguity either, just return in the
			// priority that git would.
			gotOne := false
			for _, hash := range tryHashes {
				commitObj, err := r.CommitObject(hash)
				if err == nil {
					commit = commitObj
					gotOne = true
					break
				}

				tagObj, err := r.TagObject(hash)
				if err == nil {
					// If the tag target lookup fails here, this most likely
					// represents some sort of repo corruption, so let the
					// error bubble up.
					tagCommit, err := tagObj.Commit()
					if err != nil {
						return &plumbing.ZeroHash, err
					}
					commit = tagCommit
					gotOne = true
					break
				}
			}

			if !gotOne {
				return &plumbing.ZeroHash, plumbing.ErrReferenceNotFound
			}

		case revision.CaretPath:
			depth := item.Depth

			if depth == 0 {
				break
			}

			iter := commit.Parents()

			c, err := iter.Next()
			if err != nil {
				return &plumbing.ZeroHash, err
			}

			if depth == 1 {
				commit = c

				break
			}

			c, err = iter.Next()
			if err != nil {
				return &plumbing.ZeroHash, err
			}

			commit = c
		case revision.TildePath:
			for i := 0; i < item.Depth; i++ {
				c, err := commit.Parents().Next()
				if err != nil {
					return &plumbing.ZeroHash, err
				}

				commit = c
			}
		case revision.CaretReg:
			history := object.NewCommitPreorderIter(commit, nil, nil)

			re := item.Regexp
			negate := item.Negate

			var c *object.Commit

			err := history.ForEach(func(hc *object.Commit) error {
				if !negate && re.MatchString(hc.Message) {
					c = hc
					return storer.ErrStop
				}

				if negate && !re.MatchString(hc.Message) {
					c = hc
					return storer.ErrStop
				}

				return nil
			})
			if err != nil {
				return &plumbing.ZeroHash, err
			}

			if c == nil {
				return &plumbing.ZeroHash, fmt.Errorf("no commit message match regexp: %q", re.String())
			}

			commit = c
		}
	}

	if commit == nil {
		return &plumbing.ZeroHash, plumbing.ErrReferenceNotFound
	}

	return &commit.Hash, nil
}

// resolveHashPrefix returns a list of potential hashes that the given string
// is a prefix of. It quietly swallows errors, returning nil.
func (r *Repository) resolveHashPrefix(hashStr string) []plumbing.Hash {
	// Handle complete and partial hashes.
	// plumbing.NewHash forces args into a full 20 byte hash, which isn't suitable
	// for partial hashes since they will become zero-filled.

	if hashStr == "" {
		return nil
	}
	// A full id has the length of the repository's object format. Shorter
	// input, such as 40 hex digits in a SHA-256 repository, is a prefix.
	// Only full-id lengths depend on the format, so the config is read
	// for those alone.
	if n := len(hashStr); n == formatcfg.SHA1.HexSize() || n == formatcfg.SHA256.HexSize() {
		hexSize := formatcfg.DefaultObjectFormat.HexSize()
		if cfg, err := r.Storer.Config(); err == nil && cfg != nil {
			hexSize = cfg.Extensions.ObjectFormat.HexSize()
		}
		if n == hexSize {
			h, ok := plumbing.FromHex(hashStr)
			if !ok {
				return nil
			}
			return []plumbing.Hash{h}
		}
	}

	// Partial hash.
	// hex.DecodeString only decodes to complete bytes, so only works with pairs of hex digits.
	evenHex := hashStr[:len(hashStr)&^1]
	hexb, err := hex.DecodeString(evenHex)
	if err != nil {
		return nil
	}
	candidates := expandPartialHash(r.Storer, hexb)
	if len(evenHex) == len(hashStr) {
		// The prefix was an exact number of bytes.
		return candidates
	}
	// Do another prefix check to ensure the dangling nybble is correct.
	var hashes []plumbing.Hash
	for _, h := range candidates {
		if strings.HasPrefix(h.String(), hashStr) {
			hashes = append(hashes, h)
		}
	}
	return hashes
}

// RepackConfig configures the repack operation.
type RepackConfig struct {
	// UseRefDeltas configures whether packfile encoder will use reference deltas.
	// By default OFSDeltaObject is used.
	UseRefDeltas bool
	// OnlyDeletePacksOlderThan if set to non-zero value
	// selects only objects older than the time provided.
	OnlyDeletePacksOlderThan time.Time
}

// RepackObjects packs reachable objects and removes old packs according to cfg.
// Reachability follows symbolic references. Missing targets are ignored, but
// other resolution errors, including the recursion limit, stop the operation
// before it creates a replacement pack or removes existing objects.
func (r *Repository) RepackObjects(cfg *RepackConfig) (err error) {
	pos, ok := r.Storer.(storer.PackedObjectStorer)
	if !ok {
		return ErrPackedObjectsNotSupported
	}

	// Get the existing object packs.
	hs, err := pos.ObjectPacks()
	if err != nil {
		return err
	}

	// Create a new pack.
	nh, err := r.createNewObjectPack(cfg)
	if err != nil {
		return err
	}

	// Delete old packs.
	for _, h := range hs {
		// Skip if new hash is the same as an old one.
		if h == nh {
			continue
		}
		err = pos.DeleteOldObjectPackAndIndex(h, cfg.OnlyDeletePacksOlderThan)
		if err != nil {
			return err
		}
	}

	return nil
}

// Merge merges the reference branch into the current branch.
//
// If the merge is not possible (or supported) returns an error without changing
// the HEAD for the current branch. Possible errors include:
//   - The merge strategy is not supported.
//   - The specific strategy cannot be used (e.g. using FastForwardMerge when one is not possible).
func (r *Repository) Merge(ref plumbing.Reference, opts MergeOptions) error {
	if opts.Strategy != FastForwardMerge {
		return ErrUnsupportedMergeStrategy
	}

	// Ignore error as not having a shallow list is optional here.
	shallowList, _ := r.Storer.Shallow()

	head, err := r.Head()
	if err != nil {
		return err
	}

	ff, err := isFastForward(r.Storer, head.Hash(), ref.Hash(), shallowList)
	if err != nil {
		return err
	}

	if !ff {
		return ErrFastForwardMergeNotPossible
	}

	return r.Storer.SetReference(plumbing.NewHashReference(head.Name(), ref.Hash()))
}

// newPackWriter opens a writer for the pack a repack is about to produce.
//
// Repacking a partial clone folds objects out of promisor packs into the new
// one, which therefore has to be marked promisor itself. Left unmarked, the
// trees it carries would reference blobs the remote withheld with nothing to
// record that the absence is intended, and git would report them as broken
// links and refuse to gc the repository — the very state repacking is meant to
// tidy up.
func (r *Repository) newPackWriter(promisor bool) (io.WriteCloser, error) {
	if promisor {
		ppw, ok := r.Storer.(storer.PromisorPackfileWriter)
		if !ok {
			return nil, fmt.Errorf("repository storer cannot record promisor packs, refusing to repack a partial clone")
		}
		return ppw.PromisorPackfileWriter("")
	}

	pfw, ok := r.Storer.(storer.PackfileWriter)
	if !ok {
		return nil, fmt.Errorf("Repository storer is not a storer.PackfileWriter")
	}
	return pfw.PackfileWriter()
}

// createNewObjectPack is a helper for RepackObjects taking care
// of creating a new pack. It is used so the PackfileWriter
// deferred close has the right scope.
func (r *Repository) createNewObjectPack(cfg *RepackConfig) (h plumbing.Hash, err error) {
	ow := newObjectWalker(r.Storer)
	err = ow.walkAllRefs()
	if err != nil {
		return h, err
	}
	// Only objects that are actually present can be written out. In a partial
	// clone the walk reaches objects the promisor remote withheld, and asking
	// the encoder for those fails with "object not found".
	objs := ow.present()

	wc, err := r.newPackWriter(ow.promisor)
	if err != nil {
		return h, err
	}
	// Close publishes the pack, so it has to precede the deletion below (#2370).
	closed := false
	defer func() {
		if !closed {
			ioutil.CheckClose(wc, &err)
		}
	}()

	scfg, err := r.Config()
	if err != nil {
		return h, err
	}
	enc := packfile.NewEncoder(wc, r.Storer, cfg.UseRefDeltas)
	h, err = enc.Encode(objs, scfg.Pack.Window)
	if err != nil {
		return h, err
	}

	closed = true
	if err = wc.Close(); err != nil {
		return h, err
	}

	// Delete the packed, loose objects.
	if los, ok := r.Storer.(storer.LooseObjectStorer); ok {
		err = los.ForEachObjectHash(func(hash plumbing.Hash) error {
			if ow.isSeen(hash) {
				err = los.DeleteLooseObject(hash)
				if err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return h, err
		}
	}

	return h, err
}

func expandPartialHash(st storer.EncodedObjectStorer, prefix []byte) (hashes []plumbing.Hash) {
	// The fast version is implemented by storage/filesystem.ObjectStorage.
	type fastIter interface {
		HashesWithPrefix(prefix []byte) ([]plumbing.Hash, error)
	}
	if fi, ok := st.(fastIter); ok {
		h, err := fi.HashesWithPrefix(prefix)
		if err != nil {
			return nil
		}
		return h
	}

	// Slow path.
	iter, err := st.IterEncodedObjects(plumbing.AnyObject)
	if err != nil {
		return nil
	}
	_ = iter.ForEach(func(obj plumbing.EncodedObject) error {
		h := obj.Hash()
		if h.HasPrefix(prefix) {
			hashes = append(hashes, h)
		}
		return nil
	})
	return hashes
}
