package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"

	"github.com/go-git/go-billy/v6"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/internal/pathutil"
	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/index"
	"github.com/go-git/go-git/v6/plumbing/transport"
)

// Submodule errors.
var (
	ErrSubmoduleAlreadyInitialized = errors.New("submodule already initialized")
	ErrSubmoduleNotInitialized     = errors.New("submodule not initialized")
)

// Submodule a submodule allows you to keep another Git repository in a
// subdirectory of your repository.
type Submodule struct {
	// initialized defines if a submodule was already initialized.
	initialized bool

	c *config.Submodule
	w *Worktree
}

// Config returns the submodule config
func (s *Submodule) Config() *config.Submodule {
	return s.c
}

// Init initialize the submodule reading the recorded Entry in the index for
// the given submodule
func (s *Submodule) Init() error {
	cfg, err := s.w.r.Config()
	if err != nil {
		return err
	}

	_, ok := cfg.Submodules[s.c.Name]
	if ok {
		return ErrSubmoduleAlreadyInitialized
	}

	s.initialized = true

	cfg.Submodules[s.c.Name] = s.c
	return s.w.r.Storer.SetConfig(cfg)
}

// Status returns the status of the submodule.
func (s *Submodule) Status() (*SubmoduleStatus, error) {
	idx, err := s.w.r.Storer.Index()
	if err != nil {
		return nil, err
	}

	return s.status(idx)
}

func (s *Submodule) status(idx *index.Index) (*SubmoduleStatus, error) {
	status := &SubmoduleStatus{
		Path: s.c.Path,
	}

	e, err := idx.Entry(s.c.Path)
	if err != nil && !errors.Is(err, index.ErrEntryNotFound) {
		return nil, err
	}

	if e != nil {
		status.Expected = e.Hash
	}

	if !s.initialized {
		return status, nil
	}

	storer, err := s.w.r.Storer.Module(s.c.Name)
	if err != nil {
		return nil, err
	}

	_, err = storer.Reference(plumbing.HEAD)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return status, nil
	}
	if err != nil {
		return nil, err
	}

	r, err := s.Repository()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()

	head, err := r.Head()
	if err == nil {
		status.Current = head.Hash()
	}

	if err != nil && errors.Is(err, plumbing.ErrReferenceNotFound) {
		err = nil
	}

	return status, err
}

// Repository returns the Repository represented by this submodule
func (s *Submodule) Repository() (*Repository, error) {
	if !s.initialized {
		return nil, ErrSubmoduleNotInitialized
	}

	storer, err := s.w.r.Storer.Module(s.c.Name)
	if err != nil {
		return nil, err
	}

	_, err = storer.Reference(plumbing.HEAD)
	if err != nil && !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return nil, err
	}

	var exists bool
	if err == nil {
		exists = true
	}

	// .gitmodules supplies the path. Apply the submodule policy before
	// chroot; its alias checks remain active even with worktree
	// protection disabled. The worktree wrapper independently checks
	// every .git position, but accepts the NTFS and HFS+ spellings of "."
	// and ".." because an ordinary worktree path may carry them, so the
	// chroot base is validated here.
	if err := pathutil.ValidSubmodulePath(s.c.Path); err != nil {
		return nil, err
	}

	var worktree billy.Filesystem
	if worktree, err = s.w.filesystem.Chroot(s.c.Path); err != nil {
		return nil, err
	}

	if exists {
		return Open(storer, worktree)
	}

	r, err := Init(storer, WithWorkTree(worktree))
	if err != nil {
		return nil, err
	}

	moduleEndpoint, err := transport.ParseURL(s.c.URL)
	if err != nil {
		_ = r.Close()
		return nil, err
	}

	if !path.IsAbs(moduleEndpoint.Path) && !filepath.IsAbs(moduleEndpoint.Path) && moduleEndpoint.Scheme == "file" {
		base, err := defaultRemote(s.w.r)
		if err != nil {
			_ = r.Close()
			return nil, fmt.Errorf("resolving relative submodule URL: %w", err)
		}

		rootEndpoint, err := transport.ParseURL(base.URLs[0])
		if err != nil {
			_ = r.Close()
			return nil, err
		}

		rootEndpoint.Path = path.Join(rootEndpoint.Path, moduleEndpoint.Path)
		*moduleEndpoint = *rootEndpoint
	}

	_, err = r.CreateRemote(&config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{moduleEndpoint.String()},
	})
	if err != nil {
		_ = r.Close()
		return nil, err
	}

	return r, nil
}

// defaultRemote returns the remote that relative submodule URLs are
// resolved against, mirroring canonical Git's repo_default_remote
// (remote.c) and resolve_relative_url (builtin/submodule--helper.c):
//
//  1. if HEAD is on a branch with branch.<name>.remote configured,
//     use that remote;
//  2. else if exactly one remote is configured, use it;
//  3. otherwise fall back to DefaultRemoteName ("origin").
//
// Each rule falls through unconditionally: a branch lookup that
// finds the branch but with an empty Remote does not short-circuit
// rule (2). Returns an error when the chosen remote is not configured.
func defaultRemote(r *Repository) (*config.RemoteConfig, error) {
	cfg, err := r.Config()
	if err != nil {
		return nil, err
	}

	if ref, err := r.Reference(plumbing.HEAD, false); err == nil &&
		ref.Type() == plumbing.SymbolicReference &&
		ref.Target().IsBranch() {
		if b, ok := cfg.Branches[ref.Target().Short()]; ok && b.Remote != "" {
			return lookupRemote(cfg, b.Remote)
		}
	}

	if len(cfg.Remotes) == 1 {
		for name := range cfg.Remotes {
			return lookupRemote(cfg, name)
		}
	}

	return lookupRemote(cfg, DefaultRemoteName)
}

func lookupRemote(cfg *config.Config, name string) (*config.RemoteConfig, error) {
	rc, ok := cfg.Remotes[name]
	if !ok {
		return nil, fmt.Errorf("remote %q not found", name)
	}
	if len(rc.URLs) == 0 {
		return nil, fmt.Errorf("remote %q has no configured URL", name)
	}
	return rc, nil
}

// Update the registered submodule to match what the superproject expects, the
// submodule should be initialized first calling the Init method or setting in
// the options SubmoduleUpdateOptions.Init equals true
func (s *Submodule) Update(o *SubmoduleUpdateOptions) error {
	return s.UpdateContext(context.Background(), o)
}

// UpdateContext the registered submodule to match what the superproject
// expects, the submodule should be initialized first calling the Init method or
// setting in the options SubmoduleUpdateOptions.Init equals true.
//
// The provided Context must be non-nil. If the context expires before the
// operation is complete, an error is returned. The context only affects the
// transport operations.
func (s *Submodule) UpdateContext(ctx context.Context, o *SubmoduleUpdateOptions) error {
	return s.update(ctx, o, plumbing.ZeroHash)
}

// indexEntry returns the index entry recorded for the submodule path.
func (s *Submodule) indexEntry() (*index.Entry, error) {
	idx, err := s.w.r.Storer.Index()
	if err != nil {
		return nil, err
	}

	return idx.Entry(s.c.Path)
}

func (s *Submodule) update(ctx context.Context, o *SubmoduleUpdateOptions, forceHash plumbing.Hash) error {
	if !s.initialized && !o.Init {
		return ErrSubmoduleNotInitialized
	}

	if !s.initialized && o.Init {
		if err := s.Init(); err != nil {
			return err
		}
	}

	hash := forceHash
	if hash.IsZero() {
		e, err := s.indexEntry()
		if err != nil {
			return fmt.Errorf("submodule %q: %w", s.c.Name, err)
		}

		hash = e.Hash
	}

	r, err := s.Repository()
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()

	if err := s.fetchAndCheckout(ctx, r, o, hash); err != nil {
		return err
	}

	return s.doRecursiveUpdate(ctx, r, o)
}

func (s *Submodule) doRecursiveUpdate(ctx context.Context, r *Repository, o *SubmoduleUpdateOptions) error {
	if o.RecurseSubmodules == NoRecurseSubmodules {
		return nil
	}

	w, err := r.Worktree()
	if err != nil {
		return err
	}

	l, err := w.Submodules()
	if err != nil {
		return err
	}

	opts := &SubmoduleUpdateOptions{}
	*opts = *o

	opts.RecurseSubmodules--
	return l.UpdateContext(ctx, opts)
}

func (s *Submodule) fetchAndCheckout(
	ctx context.Context, r *Repository, o *SubmoduleUpdateOptions, hash plumbing.Hash,
) (retErr error) {
	cfg, err := r.Config()
	if err != nil {
		return err
	}

	if !o.NoFetch {
		// Temporarily mark HEAD as .invalid on an unborn submodule with no
		// configured object format so transport negotiation can adopt sha256
		// from the remote (see plumbing/transport/negotiate.go).
		var prevHead *plumbing.Reference
		if cfg.Extensions.ObjectFormat == formatcfg.UnsetObjectFormat {
			ref, err := r.Reference(plumbing.HEAD, false)
			if err != nil && !errors.Is(err, plumbing.ErrReferenceNotFound) {
				return err
			}
			if err == nil && ref.Type() == plumbing.SymbolicReference && ref.Target() != plumbing.Invalid {
				_, targetErr := r.Reference(ref.Target(), true)
				if targetErr != nil && !errors.Is(targetErr, plumbing.ErrReferenceNotFound) {
					return targetErr
				}
				if errors.Is(targetErr, plumbing.ErrReferenceNotFound) {
					if err := r.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.Invalid)); err != nil {
						return err
					}
					prevHead = ref
					defer func() {
						if retErr != nil {
							_ = r.Storer.SetReference(prevHead)
						}
					}()
				}
			}
		}

		err = r.FetchContext(ctx, &FetchOptions{ClientOptions: o.ClientOptions, Depth: o.Depth})
		if err != nil && !errors.Is(err, NoErrAlreadyUpToDate) {
			return err
		}

		cfg, err = r.Config()
		if err != nil {
			return err
		}
	}

	hash = normalizeSubmoduleHash(hash, cfg.Extensions.ObjectFormat)

	w, err := r.Worktree()
	if err != nil {
		return err
	}

	// Handle a case when submodule refers to an orphaned commit that's still reachable
	// through Git server using a special protocol capability[1].
	//
	// [1]: https://git-scm.com/docs/protocol-capabilities#_allow_reachable_sha1_in_want
	if !o.NoFetch {
		if _, err := w.r.Object(plumbing.AnyObject, hash); err != nil {
			refSpec := config.RefSpec("+" + hash.String() + ":" + hash.String())

			err := r.FetchContext(ctx, &FetchOptions{
				ClientOptions: o.ClientOptions,
				RefSpecs:      []config.RefSpec{refSpec},
				Depth:         o.Depth,
			})
			if err != nil && !errors.Is(err, NoErrAlreadyUpToDate) && !errors.Is(err, ErrExactSHA1NotSupported) {
				return err
			}
		}
	}

	if err := w.Checkout(&CheckoutOptions{Hash: hash}); err != nil {
		return err
	}

	head := plumbing.NewHashReference(plumbing.HEAD, hash)
	return r.Storer.SetReference(head)
}

// normalizeSubmoduleHash trims trailing zero-padding when a SHA-256
// superproject stores a SHA-1 gitlink commit ID for a SHA-1 submodule.
// Non-zero-padded SHA-256 hashes are returned unchanged so object lookup
// fails with ErrObjectNotFound instead of silently truncating them.
func normalizeSubmoduleHash(hash plumbing.Hash, submoduleFormat formatcfg.ObjectFormat) plumbing.Hash {
	if hash.Format() != formatcfg.SHA256 || submoduleFormat == formatcfg.SHA256 {
		return hash
	}

	raw := hash.Bytes()
	var zeroPadding [formatcfg.SHA256Size - formatcfg.SHA1Size]byte
	if !bytes.Equal(raw[formatcfg.SHA1Size:], zeroPadding[:]) {
		return hash
	}

	if trimmed, ok := plumbing.FromBytes(raw[:formatcfg.SHA1Size]); ok {
		return trimmed
	}

	return hash
}

// Submodules list of several submodules from the same repository.
type Submodules []*Submodule

// Init initializes the submodules in this list.
func (s Submodules) Init() error {
	for _, sub := range s {
		if err := sub.Init(); err != nil {
			return err
		}
	}

	return nil
}

// Update updates all the submodules in this list. Submodules declared in
// .gitmodules but missing from the index are skipped, matching the behaviour
// of the git CLI.
func (s Submodules) Update(o *SubmoduleUpdateOptions) error {
	return s.UpdateContext(context.Background(), o)
}

// UpdateContext updates all the submodules in this list. Submodules declared
// in .gitmodules but missing from the index are skipped, matching the
// behaviour of the git CLI.
//
// The provided Context must be non-nil. If the context expires before the
// operation is complete, an error is returned. The context only affects the
// transport operations.
func (s Submodules) UpdateContext(ctx context.Context, o *SubmoduleUpdateOptions) error {
	for _, sub := range s {
		// A .gitmodules entry whose path has no gitlink in the index is not
		// a submodule from git's point of view: the git CLI silently ignores
		// such stale entries on clone, update and status, so skip them here
		// instead of failing the whole operation.
		if _, err := sub.indexEntry(); err != nil {
			if errors.Is(err, index.ErrEntryNotFound) {
				continue
			}
			return err
		}

		if err := sub.UpdateContext(ctx, o); err != nil {
			return err
		}
	}

	return nil
}

// Status returns the status of the submodules.
func (s Submodules) Status() (SubmodulesStatus, error) {
	var list SubmodulesStatus

	var r *Repository
	for _, sub := range s {
		if r == nil {
			r = sub.w.r
		}

		idx, err := r.Storer.Index()
		if err != nil {
			return nil, err
		}

		status, err := sub.status(idx)
		if err != nil {
			return nil, err
		}

		list = append(list, status)
	}

	return list, nil
}

// SubmodulesStatus contains the status for all submodules in the worktree
type SubmodulesStatus []*SubmoduleStatus

// String is equivalent to `git submodule status`
func (s SubmodulesStatus) String() string {
	buf := bytes.NewBuffer(nil)
	for _, sub := range s {
		fmt.Fprintln(buf, sub)
	}

	return buf.String()
}

// SubmoduleStatus contains the status for a submodule in the worktree
type SubmoduleStatus struct {
	Path     string
	Current  plumbing.Hash
	Expected plumbing.Hash
	Branch   plumbing.ReferenceName
}

// IsClean is the HEAD of the submodule is equals to the expected commit
func (s *SubmoduleStatus) IsClean() bool {
	if s.Current == s.Expected {
		return true
	}

	if s.Expected.Format() == formatcfg.SHA256 && s.Current.Format() == formatcfg.SHA1 {
		return s.Current == normalizeSubmoduleHash(s.Expected, formatcfg.SHA1)
	}

	return false
}

// String is equivalent to `git submodule status <submodule>`
//
// This will print the SHA-1 of the currently checked out commit for a
// submodule, along with the submodule path and the output of git describe fo
// the SHA-1. Each SHA-1 will be prefixed with - if the submodule is not
// initialized, + if the currently checked out submodule commit does not match
// the SHA-1 found in the index of the containing repository.
func (s *SubmoduleStatus) String() string {
	var extra string
	status := ' '

	if s.Current.IsZero() {
		status = '-'
	} else if !s.IsClean() {
		status = '+'
	}

	if len(s.Branch) != 0 {
		extra = string(s.Branch[5:])
	} else if !s.Current.IsZero() {
		extra = s.Current.String()[:7]
	}

	if extra != "" {
		extra = fmt.Sprintf(" (%s)", extra)
	}

	return fmt.Sprintf("%c%s %s%s", status, s.Expected, s.Path, extra)
}
