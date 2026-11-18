package git

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-billy/v6/util"
	fixtures "github.com/go-git/go-git-fixtures/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"golang.org/x/text/unicode/norm"

	"github.com/go-git/go-git/v6/config"
	testconfig "github.com/go-git/go-git/v6/internal/test/config"
	"github.com/go-git/go-git/v6/internal/test/gitenv"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/format/gitattributes"
	"github.com/go-git/go-git/v6/plumbing/format/gitignore"
	"github.com/go-git/go-git/v6/plumbing/format/index"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/filesystem/dotgit"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/x/plugin"
	xconfig "github.com/go-git/go-git/v6/x/plugin/config"
)

func defaultTestCommitOptions() *CommitOptions {
	return &CommitOptions{
		Author: &object.Signature{Name: "testuser", Email: "testemail"},
	}
}

type WorktreeSuite struct {
	BaseSuite
}

func TestWorktreeSuite(t *testing.T) {
	t.Parallel()
	suite.Run(t, new(WorktreeSuite))
}

func (s *WorktreeSuite) SetupSuite() {
	// WorktreeSuite creates its own repository in SetupTest,
	// so we don't call buildBasicRepository() here to avoid creating
	// a repository that will be immediately overwritten.
	// We only initialize the cache.
	s.cache = make(map[string]*Repository)
}

func (s *WorktreeSuite) SetupTest() {
	f := fixtures.Basic().One()
	r := NewRepositoryWithEmptyWorktree(f)
	s.T().Cleanup(func() {
		_ = r.Close()
	})
	s.Repository = r
}

func (s *WorktreeSuite) TestPullCheckout() {
	fs := memfs.New()
	r, _ := Init(memory.NewStorage(), WithWorkTree(fs))
	defer func() { _ = r.Close() }()
	r.CreateRemote(&config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	w, err := r.Worktree()
	s.NoError(err)

	err = w.Pull(&PullOptions{})
	s.NoError(err)

	fi, err := fs.ReadDir("")
	s.NoError(err)
	s.Len(fi, 8)
}

func (s *WorktreeSuite) TestPullFastForward() {
	url := s.GetLocalRepositoryURL(fixtures.Basic().ByTag("worktree").One())

	server, err := PlainClone(s.T().TempDir(), &CloneOptions{URL: url})
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	r, err := Clone(memory.NewStorage(), memfs.New(), &CloneOptions{URL: server.wt.Root()})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	w, err := server.Worktree()
	s.NoError(err)
	s.NoError(util.WriteFile(w.filesystem, "foo", []byte("foo"), 0o755))
	w.Add("foo")
	hash, err := w.Commit("foo", &CommitOptions{Author: defaultSignature()})
	s.NoError(err)

	w, err = r.Worktree()
	s.NoError(err)

	err = w.Pull(&PullOptions{})
	s.NoError(err)

	head, err := r.Head()
	s.NoError(err)
	s.Equal(hash, head.Hash())
}

func (s *WorktreeSuite) TestPullNonFastForward() {
	url := s.GetLocalRepositoryURL(fixtures.Basic().ByTag("worktree").One())

	server, err := PlainClone(s.T().TempDir(), &CloneOptions{URL: url})
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	r, err := Clone(memory.NewStorage(), memfs.New(), &CloneOptions{URL: server.wt.Root()})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	w, err := server.Worktree()
	s.NoError(err)
	s.NoError(util.WriteFile(w.filesystem, "foo", []byte("foo"), 0o755))
	w.Add("foo")
	_, err = w.Commit("foo", &CommitOptions{Author: defaultSignature()})
	s.NoError(err)

	w, err = r.Worktree()
	s.NoError(err)
	s.NoError(util.WriteFile(w.filesystem, "bar", []byte("bar"), 0o755))
	w.Add("bar")
	_, err = w.Commit("bar", &CommitOptions{Author: defaultSignature()})
	s.NoError(err)

	err = w.Pull(&PullOptions{})
	s.ErrorIs(err, ErrNonFastForwardUpdate)
}

func (s *WorktreeSuite) TestPullUpdateReferencesIfNeeded() {
	r, _ := Init(memory.NewStorage(), WithWorkTree(memfs.New()))
	defer func() { _ = r.Close() }()
	r.CreateRemote(&config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	err := r.Fetch(&FetchOptions{})
	s.NoError(err)

	_, err = r.Reference("refs/heads/master", false)
	s.NotNil(err)

	w, err := r.Worktree()
	s.NoError(err)

	err = w.Pull(&PullOptions{})
	s.NoError(err)

	head, err := r.Reference(plumbing.HEAD, true)
	s.NoError(err)
	s.Equal("6ecf0ef2c2dffb796033e5a02219af86ec6584e5", head.Hash().String())

	branch, err := r.Reference("refs/heads/master", false)
	s.NoError(err)
	s.Equal("6ecf0ef2c2dffb796033e5a02219af86ec6584e5", branch.Hash().String())

	err = w.Pull(&PullOptions{})
	s.ErrorIs(err, NoErrAlreadyUpToDate)
}

func (s *WorktreeSuite) TestPullInSingleBranch() {
	r, _ := Init(memory.NewStorage(), WithWorkTree(memfs.New()))
	defer func() { _ = r.Close() }()
	err := r.clone(context.Background(), &CloneOptions{
		URL:          s.GetBasicLocalRepositoryURL(),
		SingleBranch: true,
	})

	s.NoError(err)

	w, err := r.Worktree()
	s.NoError(err)

	err = w.Pull(&PullOptions{})
	s.ErrorIs(err, NoErrAlreadyUpToDate)

	branch, err := r.Reference("refs/heads/master", false)
	s.NoError(err)
	s.Equal("6ecf0ef2c2dffb796033e5a02219af86ec6584e5", branch.Hash().String())

	_, err = r.Reference("refs/remotes/foo/branch", false)
	s.NotNil(err)

	storage := r.Storer.(*memory.Storage)
	s.Len(storage.Objects, 28)
}

func (s *WorktreeSuite) TestPullProgress() {
	s.T().Skip("skipping test: progress capability not supported in server-side transport. " +
		"Local repositories use both server and client transport implementations. " +
		"See upload-pack.go for details.")

	r, _ := Init(memory.NewStorage(), WithWorkTree(memfs.New()))
	defer func() { _ = r.Close() }()

	r.CreateRemote(&config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	w, err := r.Worktree()
	s.NoError(err)

	buf := bytes.NewBuffer(nil)
	err = w.Pull(&PullOptions{
		Progress: buf,
	})

	s.NoError(err)
	s.NotEqual(0, buf.Len())
}

func (s *WorktreeSuite) TestPullProgressWithRecursion() {
	if testing.Short() {
		s.T().Skip("skipping test in short mode.")
	}

	path := s.GetLocalRepositoryURL(fixtures.ByTag("submodule").One())

	r, _ := Init(memory.NewStorage(), WithWorkTree(memfs.New()))
	defer func() { _ = r.Close() }()
	r.CreateRemote(&config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{path},
	})

	w, err := r.Worktree()
	s.Require().NoError(err)

	err = w.Pull(&PullOptions{
		RecurseSubmodules: DefaultSubmoduleRecursionDepth,
	})
	s.Require().NoError(err)

	cfg, err := r.Config()
	s.NoError(err)
	s.Len(cfg.Submodules, 2)
}

func (s *RepositorySuite) TestPullAdd() {
	url := s.GetLocalRepositoryURL(fixtures.Basic().ByTag("worktree").One())

	server, err := PlainClone(s.T().TempDir(), &CloneOptions{URL: url})
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	r, err := Clone(memory.NewStorage(), memfs.New(), &CloneOptions{URL: server.wt.Root()})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	storage := r.Storer.(*memory.Storage)
	s.Len(storage.Objects, 28)

	branch, err := r.Reference("refs/heads/master", false)
	s.NoError(err)
	s.Equal("6ecf0ef2c2dffb796033e5a02219af86ec6584e5", branch.Hash().String())

	ExecuteOnPath(s.T(), server.wt.Root(),
		"touch foo",
		"git add foo",
		"git commit --no-gpg-sign -m foo foo",
	)

	w, err := r.Worktree()
	s.NoError(err)

	err = w.Pull(&PullOptions{RemoteName: "origin"})
	s.NoError(err)

	// the commit command has introduced a new commit, tree and blob
	s.Len(storage.Objects, 31)

	branch, err = r.Reference("refs/heads/master", false)
	s.NoError(err)
	s.NotEqual("6ecf0ef2c2dffb796033e5a02219af86ec6584e5", branch.Hash().String())
}

func (s *WorktreeSuite) TestPullAbsentSubtreePreservesCurrentBranch() {
	const (
		readmePath     = "README"
		directoryName  = "adir"
		childName      = "child"
		siblingPath    = "zsibling"
		payloadContent = "payload\n"
	)

	t := s.T()
	dir := t.TempDir()
	remote, _, initial := initRepoWithReadme(t, dir)

	local, err := Clone(memory.NewStorage(), memfs.New(), &CloneOptions{URL: dir})
	s.Require().NoError(err)
	t.Cleanup(func() { require.NoError(t, local.Close()) })

	w, err := local.Worktree()
	s.Require().NoError(err)

	beforeBranch, err := local.Head()
	s.Require().NoError(err)

	beforeHEAD, err := local.Storer.Reference(plumbing.HEAD)
	s.Require().NoError(err)

	beforeIndex := snapshotIndex(t, local)

	payload := writeBlob(t, remote.Storer, []byte(payloadContent))
	subtree := storeRawTree(t, remote.Storer, []object.TreeEntry{
		{Name: childName, Mode: filemode.Regular, Hash: payload},
	})
	target := buildCommitWithEntries(t, remote.Storer, initial, initial.Hash, []object.TreeEntry{
		{Name: directoryName, Mode: filemode.Dir, Hash: subtree},
		{Name: siblingPath, Mode: filemode.Regular, Hash: payload},
	}, "withheld subtree")

	err = remote.Storer.SetReference(plumbing.NewHashReference(beforeBranch.Name(), target.Hash))
	s.Require().NoError(err)

	// Model a filtered fetch by copying the commit, root tree, and blobs
	// while withholding the subtree.
	for _, hash := range []plumbing.Hash{payload, target.TreeHash, target.Hash} {
		obj, err := remote.Storer.EncodedObject(plumbing.AnyObject, hash)
		s.Require().NoError(err)

		_, err = local.Storer.SetEncodedObject(obj)
		s.Require().NoError(err)
	}

	for range 2 {
		err = w.Pull(&PullOptions{})
		s.Require().ErrorIs(err, plumbing.ErrObjectNotFound)

		afterHEAD, err := local.Storer.Reference(plumbing.HEAD)
		s.Require().NoError(err)
		s.Equal(beforeHEAD, afterHEAD)

		afterBranch, err := local.Head()
		s.Require().NoError(err)
		s.Equal(beforeBranch, afterBranch)

		s.Equal(beforeIndex, snapshotIndex(t, local))

		readme, err := util.ReadFile(w.Filesystem(), readmePath)
		s.Require().NoError(err)
		s.Equal("init", string(readme))

		_, err = w.Filesystem().Lstat(siblingPath)
		s.ErrorIs(err, os.ErrNotExist)
	}

	_, err = w.Commit("after failed pull", &CommitOptions{Author: defaultSignature()})
	s.ErrorIs(err, ErrEmptyCommit)

	err = w.Checkout(&CheckoutOptions{Branch: beforeBranch.Name(), Force: true})
	s.Require().NoError(err)

	obj, err := remote.Storer.EncodedObject(plumbing.TreeObject, subtree)
	s.Require().NoError(err)

	_, err = local.Storer.SetEncodedObject(obj)
	s.Require().NoError(err)

	err = w.Pull(&PullOptions{})
	s.Require().NoError(err)

	afterBranch, err := local.Head()
	s.Require().NoError(err)
	s.Equal(target.Hash, afterBranch.Hash())

	for _, path := range []string{directoryName + "/" + childName, siblingPath} {
		data, err := util.ReadFile(w.Filesystem(), path)
		s.Require().NoError(err)
		s.Equal(payloadContent, string(data), "path: %s", path)
	}
}

func (s *WorktreeSuite) TestPullAlreadyUptodate() {
	url := s.GetLocalRepositoryURL(fixtures.Basic().ByTag("worktree").One())

	fs := memfs.New()
	r, err := Clone(memory.NewStorage(), fs, &CloneOptions{URL: url})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.NoError(err)
	err = util.WriteFile(fs, "bar", []byte("bar"), 0o755)
	s.NoError(err)
	w.Add("bar")
	_, err = w.Commit("bar", &CommitOptions{Author: defaultSignature()})
	s.NoError(err)

	err = w.Pull(&PullOptions{})
	s.ErrorIs(err, NoErrAlreadyUpToDate)
}

func (s *WorktreeSuite) TestPullDepth() {
	s.T().Skip("We don't support packing shallow-file in go-git server-side" +
		"yet. Since we're using local repositories here, the test will use the" +
		"server-side implementation. See transport/upload_pack.go and" +
		"packfile/encoder.go")
	r, err := Clone(memory.NewStorage(), memfs.New(), &CloneOptions{
		URL:   s.GetBasicLocalRepositoryURL(),
		Depth: 1,
	})

	s.NoError(err)

	w, err := r.Worktree()
	s.NoError(err)
	err = w.Pull(&PullOptions{})
	s.NoError(err)
}

func (s *WorktreeSuite) TestPullAfterShallowClone() {
	tempDir := s.T().TempDir()
	remoteURL := filepath.Join(tempDir, "remote")
	repoDir := filepath.Join(tempDir, "repo")

	remote, err := PlainInit(remoteURL, false)
	s.NoError(err)
	defer func() { _ = remote.Close() }()
	s.NotNil(remote)

	_ = CommitNewFile(s.T(), remote, "File1")
	_ = CommitNewFile(s.T(), remote, "File2")

	repo, err := PlainClone(repoDir, &CloneOptions{
		URL:           remoteURL,
		Depth:         1,
		Tags:          plumbing.NoTags,
		SingleBranch:  true,
		ReferenceName: "master",
	})
	s.NoError(err)
	defer func() { _ = repo.Close() }()

	_ = CommitNewFile(s.T(), remote, "File3")
	_ = CommitNewFile(s.T(), remote, "File4")

	w, err := repo.Worktree()
	s.NoError(err)

	err = w.Pull(&PullOptions{
		RemoteName:    DefaultRemoteName,
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName("master"),
	})
	s.NoError(err)
}

// TestPullAfterShallowClone_UntrackedFilesPreserved checks that an untracked
// file in a shallow-cloned worktree is not deleted by a subsequent pull.
// Regression test for https://github.com/go-git/go-git/issues/1719.
func (s *WorktreeSuite) TestPullAfterShallowClone_UntrackedFilesPreserved() {
	tempDir := s.T().TempDir()
	remoteURL := filepath.Join(tempDir, "remote")
	repoDir := filepath.Join(tempDir, "repo")

	remote, err := PlainInit(remoteURL, false)
	s.Require().NoError(err)
	defer func() { _ = remote.Close() }()

	_ = CommitNewFile(s.T(), remote, "File1")
	_ = CommitNewFile(s.T(), remote, "File2")

	repo, err := PlainClone(repoDir, &CloneOptions{
		URL:           remoteURL,
		Depth:         1,
		Tags:          plumbing.NoTags,
		SingleBranch:  true,
		ReferenceName: "master",
	})
	s.Require().NoError(err)
	defer func() { _ = repo.Close() }()

	// Create an untracked file in the cloned worktree.
	untrackedPath := filepath.Join(repoDir, "untracked.txt")
	s.Require().NoError(os.WriteFile(untrackedPath, []byte("do not delete me"), 0o644))

	// Push new commits to the remote so the pull has actual work to do.
	_ = CommitNewFile(s.T(), remote, "File3")
	_ = CommitNewFile(s.T(), remote, "File4")

	w, err := repo.Worktree()
	s.Require().NoError(err)

	// Test without Force first.
	err = w.Pull(&PullOptions{
		RemoteName:    DefaultRemoteName,
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName("master"),
	})
	s.Require().NoError(err)

	// The untracked file must survive the pull (mirrors real git behaviour).
	_, statErr := os.Stat(untrackedPath)
	s.Require().NoError(statErr, "untracked file was removed by pull (no Force) on a shallow clone")

	// Push another commit and test with Force: true.
	_ = CommitNewFile(s.T(), remote, "File5")

	err = w.Pull(&PullOptions{
		RemoteName:    DefaultRemoteName,
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName("master"),
		Force:         true,
	})
	s.Require().NoError(err)

	_, statErr = os.Stat(untrackedPath)
	s.Require().NoError(statErr, "untracked file was removed by pull (Force: true) on a shallow clone")
}

func (s *WorktreeSuite) TestCheckout() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{
		Force: true,
	})
	s.NoError(err)

	entries, err := fs.ReadDir("/")
	s.NoError(err)

	s.Len(entries, 8)
	ch, err := fs.Open("CHANGELOG")
	s.NoError(err)

	content, err := io.ReadAll(ch)
	s.NoError(err)
	s.Equal("Initial changelog\n", string(content))

	idx, err := s.Repository.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)
}

func (s *WorktreeSuite) TestCheckoutForce() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	w.filesystem = newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS())

	err = w.Checkout(&CheckoutOptions{
		Force: true,
	})
	s.NoError(err)

	entries, err := w.filesystem.ReadDir("/")
	s.NoError(err)
	s.Len(entries, 8)
}

func (s *WorktreeSuite) TestCheckoutKeep() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{
		Force: true,
	})
	s.NoError(err)

	// Create a new branch and create a new file.
	err = w.Checkout(&CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName("new-branch"),
		Create: true,
	})
	s.NoError(err)

	w.filesystem = newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS())
	f, err := w.filesystem.Create("new-file.txt")
	s.NoError(err)
	_, err = f.Write([]byte("DUMMY"))
	s.NoError(err)
	s.Nil(f.Close())

	// Add the file to staging.
	_, err = w.Add("new-file.txt")
	s.NoError(err)

	// Switch branch to master, and verify that the new file was kept in staging.
	err = w.Checkout(&CheckoutOptions{
		Keep: true,
	})
	s.NoError(err)

	fi, err := w.filesystem.Stat("new-file.txt")
	s.NoError(err)
	s.Equal(int64(5), fi.Size())
}

func (s *WorktreeSuite) TestCheckoutSymlink() {
	if runtime.GOOS == "windows" {
		s.T().Skip("git doesn't support symlinks by default in windows")
	}

	dir := s.T().TempDir()

	r, err := PlainInit(dir, false)
	s.NoError(err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.NoError(err)

	w.filesystem.Symlink("not-exists", "bar")
	w.Add("bar")
	w.Commit("foo", &CommitOptions{Author: defaultSignature()})

	r.Storer.SetIndex(&index.Index{Version: 2})
	w.filesystem = newWorktreeFilesystem(osfs.New(filepath.Join(dir, "worktree-empty")), defaultProtectNTFS(), defaultProtectHFS())

	err = w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())

	target, err := w.filesystem.Readlink("bar")
	s.Equal("not-exists", target)
	s.NoError(err)
}

func (s *WorktreeSuite) TestCheckoutReplacesBlockingFinalSymlink() {
	run := func(t *testing.T, fs billy.Filesystem) {
		t.Helper()

		w := &Worktree{
			r:          s.Repository,
			filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
		}

		require.NoError(t, util.WriteFile(fs, "target.txt", []byte("keep"), 0o644))
		require.NoError(t, fs.Symlink("target.txt", "tracked.txt"))

		blobObj := &plumbing.MemoryObject{}
		blobObj.SetType(plumbing.BlobObject)
		_, err := blobObj.Write([]byte("replacement"))
		require.NoError(t, err)

		blob, err := object.DecodeBlob(blobObj)
		require.NoError(t, err)

		_, err = w.checkoutFile(&config.Config{}, w.filesystem, object.NewFile("tracked.txt", filemode.Regular, blob))
		require.NoError(t, err)

		got, err := fs.Open("tracked.txt")
		require.NoError(t, err)
		defer func() { _ = got.Close() }()

		content, err := io.ReadAll(got)
		require.NoError(t, err)
		assert.Equal(t, "replacement", string(content))

		target, err := fs.Open("target.txt")
		require.NoError(t, err)
		defer func() { _ = target.Close() }()

		targetContent, err := io.ReadAll(target)
		require.NoError(t, err)
		assert.Equal(t, "keep", string(targetContent))

		fi, err := fs.Lstat("tracked.txt")
		require.NoError(t, err)
		assert.Zero(t, fi.Mode()&os.ModeSymlink)
	}

	s.Run("memfs", func() {
		run(s.T(), memfs.New())
	})

	s.Run("osfs", func() {
		if runtime.GOOS == "windows" {
			s.T().Skip("git doesn't support symlinks by default in windows")
		}

		dir := s.T().TempDir()
		run(s.T(), osfs.New(dir))
	})
}

func TestCheckoutSymlinkArbitraryTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("git doesn't support symlinks by default in windows")
	}
	t.Parallel()

	tests := []struct {
		name   string
		target string
	}{
		{name: "rel", target: "target"},
		{name: "absolute", target: "/etc/passwd"},
		{name: "dot-dot relative", target: "../../outside"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			r, err := PlainInit(dir, false)
			require.NoError(t, err)
			defer func() { _ = r.Close() }()

			w, err := r.Worktree()
			require.NoError(t, err)

			require.NoError(t, w.filesystem.Symlink(tc.target, "link"))
			_, err = w.Add("link")
			require.NoError(t, err)
			_, err = w.Commit("add symlink", &CommitOptions{Author: defaultSignature()})
			require.NoError(t, err)

			require.NoError(t, r.Storer.SetIndex(&index.Index{Version: 2}))
			w.filesystem = newWorktreeFilesystem(
				osfs.New(filepath.Join(dir, "worktree-empty")), true, true,
			)

			require.NoError(t, w.Checkout(&CheckoutOptions{}))

			status, err := w.Status()
			require.NoError(t, err)
			assert.True(t, status.IsClean())

			got, err := w.filesystem.Readlink("link")
			require.NoError(t, err)
			assert.Equal(t, tc.target, got)
		})
	}
}

func (s *WorktreeSuite) TestCheckoutSparse() {
	fs := memfs.New()
	r, err := Clone(memory.NewStorage(), fs, &CloneOptions{
		URL:        s.GetBasicLocalRepositoryURL(),
		NoCheckout: true,
	})
	s.NoError(err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.NoError(err)

	sparseCheckoutDirectories := []string{"go", "json", "php"}
	s.NoError(w.Checkout(&CheckoutOptions{
		SparseCheckoutDirectories: sparseCheckoutDirectories,
	}))

	fis, err := fs.ReadDir("/")
	s.NoError(err)

	for _, fi := range fis {
		s.True(fi.IsDir())
		var oneOfSparseCheckoutDirs bool

		for _, sparseCheckoutDirectory := range sparseCheckoutDirectories {
			if strings.HasPrefix(fi.Name(), sparseCheckoutDirectory) {
				oneOfSparseCheckoutDirs = true
			}
		}
		s.True(oneOfSparseCheckoutDirs)
	}
}

func (s *WorktreeSuite) TestCheckoutCRLF() {
	runTest := func(t *testing.T, autoCRLF string) (result []byte) {
		r := NewRepositoryWithEmptyWorktree(fixtures.Basic().One())
		defer func() { _ = r.Close() }()

		cfg, err := r.Config()
		require.NoError(t, err)
		cfg.Core.AutoCRLF = autoCRLF
		require.NoError(t, r.SetConfig(cfg))

		wt, err := r.Worktree()
		require.NoError(t, err)

		require.NoError(t, wt.Checkout(&CheckoutOptions{}))

		status, err := wt.Status()
		require.NoError(t, err)
		require.True(t, status.IsClean(), status)

		file, err := wt.filesystem.Open("CHANGELOG")
		require.NoError(t, err)

		content, err := io.ReadAll(file)
		require.NoError(t, err)

		return content
	}

	s.Run("autocrlf=true", func() {
		result := runTest(s.T(), "true")
		s.Equal("Initial changelog\r\n", string(result))
	})

	s.Run("autocrlf=input", func() {
		result := runTest(s.T(), "input")
		s.Equal("Initial changelog\n", string(result))
	})
}

func (s *WorktreeSuite) TestFilenameNormalization() {
	if runtime.GOOS == "windows" {
		s.T().Skip("windows paths may contain non utf-8 sequences")
	}

	url := s.GetLocalRepositoryURL(fixtures.Basic().ByTag("worktree").One())

	server, err := PlainClone(s.T().TempDir(), &CloneOptions{URL: url})
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	filename := "페"

	w, err := server.Worktree()
	s.Require().NoError(err)

	writeFile := func(fs billy.Filesystem, path string) {
		s.Require().NoError(util.WriteFile(fs, path, []byte("foo"), 0o755))
	}

	writeFile(w.filesystem, filename)
	origHash, err := w.Add(filename)
	s.NoError(err)
	_, err = w.Commit("foo", &CommitOptions{Author: defaultSignature()})
	s.NoError(err)

	r, err := Clone(memory.NewStorage(), memfs.New(), &CloneOptions{URL: server.wt.Root()})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	w, err = r.Worktree()
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())

	err = w.filesystem.Remove(filename)
	s.NoError(err)

	modFilename := norm.NFKD.String(filename)
	writeFile(w.filesystem, modFilename)

	_, err = w.Add(filename)
	s.NoError(err)
	modHash, err := w.Add(modFilename)
	s.NoError(err)
	// At this point we've got two files with the same content.
	// Hence their hashes must be the same.
	s.True(origHash == modHash)

	status, err = w.Status()
	s.NoError(err)
	// However, their names are different and the work tree is still dirty.
	s.False(status.IsClean())

	// Revert back the deletion of the first file.
	writeFile(w.filesystem, filename)
	_, err = w.Add(filename)
	s.NoError(err)

	status, err = w.Status()
	s.NoError(err)
	// Still dirty - the second file is added.
	s.False(status.IsClean())

	_, err = w.Remove(modFilename)
	s.NoError(err)

	status, err = w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

func (s *WorktreeSuite) TestCheckoutSubmodule() {
	url := "https://github.com/git-fixtures/submodule.git"
	r := NewRepositoryWithEmptyWorktree(fixtures.ByURL(url).One())
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.NoError(err)

	err = w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

func (s *WorktreeSuite) TestCheckoutSubmoduleInitialized() {
	url := "https://github.com/git-fixtures/submodule.git"
	r := s.NewRepository(fixtures.ByURL(url).One())
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.NoError(err)

	sub, err := w.Submodules()
	s.NoError(err)

	err = sub.Update(&SubmoduleUpdateOptions{Init: true})
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

func (s *WorktreeSuite) TestCheckoutRelativePathSubmoduleInitialized() {
	url := "https://github.com/git-fixtures/submodule.git"
	r := s.NewRepository(fixtures.ByURL(url).One())
	defer func() { _ = r.Close() }()

	// modify the .gitmodules from original one
	file, err := r.wt.OpenFile(".gitmodules", os.O_WRONLY|os.O_TRUNC, 0o666)
	s.NoError(err)

	n, err := io.WriteString(file, `[submodule "basic"]
	path = basic
	url = ../basic.git
[submodule "itself"]
	path = itself
	url = ../submodule.git`)
	s.NoError(err)
	s.NotEqual(0, n)

	w, err := r.Worktree()
	s.NoError(err)

	w.Add(".gitmodules")
	w.Commit("test", &CommitOptions{Author: defaultSignature()})

	// test submodule path
	modules, err := w.readGitmodulesFile()
	s.NoError(err)

	s.Equal("../basic.git", modules.Submodules["basic"].URL)
	s.Equal("../submodule.git", modules.Submodules["itself"].URL)

	basicSubmodule, err := w.Submodule("basic")
	s.NoError(err)
	basicRepo, err := basicSubmodule.Repository()
	s.NoError(err)
	defer basicRepo.Close()
	basicRemotes, err := basicRepo.Remotes()
	s.NoError(err)
	s.Equal("https://github.com/git-fixtures/basic.git", basicRemotes[0].Config().URLs[0])

	itselfSubmodule, err := w.Submodule("itself")
	s.NoError(err)
	itselfRepo, err := itselfSubmodule.Repository()
	s.NoError(err)
	defer itselfRepo.Close()
	itselfRemotes, err := itselfRepo.Remotes()
	s.NoError(err)
	s.Equal("https://github.com/git-fixtures/submodule.git", itselfRemotes[0].Config().URLs[0])

	sub, err := w.Submodules()
	s.NoError(err)

	err = sub.Update(&SubmoduleUpdateOptions{Init: true, RecurseSubmodules: DefaultSubmoduleRecursionDepth})
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

func (s *WorktreeSuite) TestCheckoutIndexMem() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	idx, err := s.Repository.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)
	s.Equal("32858aad3c383ed1ff0a0f9bdf231d54a00c9e88", idx.Entries[0].Hash.String())
	s.Equal(".gitignore", idx.Entries[0].Name)
	s.Equal(filemode.Regular, idx.Entries[0].Mode)
	s.False(idx.Entries[0].ModifiedAt.IsZero())
	s.Equal(uint32(189), idx.Entries[0].Size)

	// ctime, dev, inode, uid and gid are not supported on memfs fs
	s.True(idx.Entries[0].CreatedAt.IsZero())
	s.Equal(uint32(0), idx.Entries[0].Dev)
	s.Equal(uint32(0), idx.Entries[0].Inode)
	s.Equal(uint32(0), idx.Entries[0].UID)
	s.Equal(uint32(0), idx.Entries[0].GID)
}

func (s *WorktreeSuite) TestCheckoutIndexOS() {
	fs := s.TemporalFilesystem()

	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	idx, err := s.Repository.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)
	s.Equal("32858aad3c383ed1ff0a0f9bdf231d54a00c9e88", idx.Entries[0].Hash.String())
	s.Equal(".gitignore", idx.Entries[0].Name)
	s.Equal(filemode.Regular, idx.Entries[0].Mode)
	s.False(idx.Entries[0].ModifiedAt.IsZero())
	s.Equal(uint32(189), idx.Entries[0].Size)

	s.False(idx.Entries[0].CreatedAt.IsZero())
	if runtime.GOOS != "windows" {
		s.NotEqual(uint32(0), idx.Entries[0].Dev)
		s.NotEqual(uint32(0), idx.Entries[0].Inode)
		s.NotEqual(uint32(0), idx.Entries[0].UID)
		s.NotEqual(uint32(0), idx.Entries[0].GID)
	}
}

func (s *WorktreeSuite) TestCheckoutBranch() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{
		Branch: "refs/heads/branch",
	})
	s.NoError(err)

	head, err := w.r.Head()
	s.NoError(err)
	s.Equal("refs/heads/branch", head.Name().String())

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

func (s *WorktreeSuite) TestCheckoutBranchUntracked() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	uf, err := w.filesystem.Create("untracked_file")
	s.NoError(err)
	_, err = uf.Write([]byte("don't delete me"))
	s.NoError(err)

	err = w.Checkout(&CheckoutOptions{
		Branch: "refs/heads/branch",
	})
	s.NoError(err)

	head, err := w.r.Head()
	s.NoError(err)
	s.Equal("refs/heads/branch", head.Name().String())

	status, err := w.Status()
	s.NoError(err)
	// The untracked file should still be there, so it's not clean
	s.False(status.IsClean())
	s.True(status.IsUntracked("untracked_file"))
	err = w.filesystem.Remove("untracked_file")
	s.NoError(err)
	status, err = w.Status()
	s.NoError(err)
	// After deleting the untracked file it should now be clean
	s.True(status.IsClean())
}

// TestCheckoutForceUntracked verifies that Checkout with Force:true (HardReset)
// does not delete untracked files, matching real git checkout -f behaviour.
func (s *WorktreeSuite) TestCheckoutForceUntracked() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	// Populate the worktree first.
	err := w.Checkout(&CheckoutOptions{})
	s.Require().NoError(err)

	// Create an untracked file.
	uf, err := w.filesystem.Create("untracked_file")
	s.Require().NoError(err)
	_, err = uf.Write([]byte("don't delete me"))
	s.Require().NoError(err)
	s.Require().NoError(uf.Close())

	// Force checkout (HardReset) — should leave untracked files alone.
	err = w.Checkout(&CheckoutOptions{Force: true})
	s.Require().NoError(err)

	status, err := w.Status()
	s.Require().NoError(err)
	// Untracked file must still be present.
	s.True(status.IsUntracked("untracked_file"), "untracked file was deleted by Force checkout")
}

// TestCheckoutForceSparseUntrackedPreserved verifies that when switching
// SparseCheckoutDirectories with Force:true, tracked files outside the new
// sparse set are removed from disk but untracked files inside those directories
// are preserved — matching real git behaviour (git keeps the untracked file
// and prints a warning).
func (s *WorktreeSuite) TestCheckoutForceSparseUntrackedPreserved() {
	fs := memfs.New()
	r, err := Clone(memory.NewStorage(), fs, &CloneOptions{
		URL:        s.GetBasicLocalRepositoryURL(),
		NoCheckout: true,
	})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.Require().NoError(err)

	// Initial sparse checkout: only the "go" directory.
	s.Require().NoError(w.Checkout(&CheckoutOptions{
		SparseCheckoutDirectories: []string{"go"},
	}))

	// Confirm that at least one tracked file is present inside "go/".
	goFiles, err := fs.ReadDir("go")
	s.Require().NoError(err)
	s.Require().NotEmpty(goFiles, "expected tracked files in go/ after sparse checkout")

	// Create an untracked file inside the soon-to-be-removed sparse directory.
	uf, err := w.filesystem.Create("go/untracked.txt")
	s.Require().NoError(err)
	_, err = uf.Write([]byte("do not delete me"))
	s.Require().NoError(err)
	s.Require().NoError(uf.Close())

	// Force checkout: switch sparse set from "go" to "php".
	// Real git removes tracked "go/" files from the worktree but preserves
	// untracked files (showing a warning). go-git must match this behaviour.
	s.Require().NoError(w.Checkout(&CheckoutOptions{
		Force:                     true,
		SparseCheckoutDirectories: []string{"php"},
	}))

	// Untracked file inside the removed sparse directory must be preserved.
	_, statErr := w.filesystem.Stat("go/untracked.txt")
	s.Require().NoError(statErr, "untracked file inside removed sparse dir was deleted by Force checkout")

	// Tracked files that moved out of the sparse set must be removed from disk.
	firstGoFile := filepath.Join("go", goFiles[0].Name())
	_, statErr = w.filesystem.Stat(firstGoFile)
	s.Require().Error(statErr, "tracked file %q in removed sparse dir should have been removed by Force checkout", firstGoFile)

	// The "php" directory must now be present and populated.
	phpFiles, err := fs.ReadDir("php")
	s.Require().NoError(err)
	s.NotEmpty(phpFiles, "expected php/ files after sparse checkout switch")
}

// TestCheckoutSuccessiveBranchesFromSameCommit verifies that when creating
// and checking out multiple branches from the same base commit, each branch
// gets a clean worktree without files from previous iterations.
// This is a regression test for issue #2124.
func (s *WorktreeSuite) TestCheckoutSuccessiveBranchesFromSameCommit() {
	fs := memfs.New()
	r, err := Clone(memory.NewStorage(), fs, &CloneOptions{
		URL: s.GetBasicLocalRepositoryURL(),
	})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.Require().NoError(err)

	// Record the initial HEAD hash
	head, err := r.Head()
	s.Require().NoError(err)
	baseHash := head.Hash()

	// Helper to create a branch, checkout, add a file, and commit
	createBranchWithFile := func(branchName, fileName string) {
		// Create and set the branch reference to the base hash
		branchRef := plumbing.NewBranchReferenceName(branchName)
		ref := plumbing.NewHashReference(branchRef, baseHash)
		err := r.Storer.SetReference(ref)
		s.Require().NoError(err)

		// Force checkout the branch
		err = w.Checkout(&CheckoutOptions{
			Branch: branchRef,
			Force:  true,
		})
		s.Require().NoError(err)

		// Verify HEAD points to the branch
		head, err := r.Head()
		s.Require().NoError(err)
		s.Equal(branchRef.String(), head.Name().String())
		s.Equal(baseHash, head.Hash())

		// Create and add a file
		f, err := w.Filesystem().Create(fileName)
		s.Require().NoError(err)
		_, err = f.Write([]byte("content of " + fileName))
		s.Require().NoError(err)
		s.Require().NoError(f.Close())

		_, err = w.Add(fileName)
		s.Require().NoError(err)

		_, err = w.Commit("Add "+fileName, &CommitOptions{
			Author: &object.Signature{
				Name:  "Test",
				Email: "test@example.com",
				When:  time.Now(),
			},
		})
		s.Require().NoError(err)
	}

	// Iteration 1: Create branch1 with test1.txt
	createBranchWithFile("branch1", "test1.txt")

	// Verify test1.txt exists
	_, err = w.Filesystem().Stat("test1.txt")
	s.Require().NoError(err, "test1.txt should exist after committing to branch1")

	// Iteration 2: Create branch2 with test2.txt
	// This should start from the base commit, NOT from branch1's commit
	createBranchWithFile("branch2", "test2.txt")

	// Critical assertion: test1.txt should NOT exist in branch2's worktree
	// because branch2 was created from baseHash which doesn't have test1.txt
	_, err = w.Filesystem().Stat("test1.txt")
	s.Require().Error(err, "test1.txt should NOT exist after checking out branch2 (issue #2124)")

	// Verify only test2.txt exists
	_, err = w.Filesystem().Stat("test2.txt")
	s.Require().NoError(err, "test2.txt should exist after committing to branch2")

	// Iteration 3: Create branch3 with test3.txt
	createBranchWithFile("branch3", "test3.txt")

	// Neither test1.txt nor test2.txt should exist
	_, err = w.Filesystem().Stat("test1.txt")
	s.Require().Error(err, "test1.txt should NOT exist in branch3")
	_, err = w.Filesystem().Stat("test2.txt")
	s.Require().Error(err, "test2.txt should NOT exist in branch3")

	// Only test3.txt should exist
	_, err = w.Filesystem().Stat("test3.txt")
	s.Require().NoError(err, "test3.txt should exist after committing to branch3")
}

func (s *WorktreeSuite) TestCheckoutCreateWithHash() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{
		Create: true,
		Branch: "refs/heads/foo",
		Hash:   plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9"),
	})
	s.NoError(err)

	head, err := w.r.Head()
	s.NoError(err)
	s.Equal("refs/heads/foo", head.Name().String())
	s.Equal(plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9"), head.Hash())

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

func (s *WorktreeSuite) TestCheckoutCreate() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{
		Create: true,
		Branch: "refs/heads/foo",
	})
	s.NoError(err)

	head, err := w.r.Head()
	s.NoError(err)
	s.Equal("refs/heads/foo", head.Name().String())
	s.Equal(plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"), head.Hash())

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

func (s *WorktreeSuite) TestCheckoutBranchAndHash() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{
		Branch: "refs/heads/foo",
		Hash:   plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9"),
	})

	s.ErrorIs(err, ErrBranchHashExclusive)
}

func (s *WorktreeSuite) TestCheckoutCreateMissingBranch() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{
		Create: true,
	})

	s.ErrorIs(err, ErrCreateRequiresBranch)
}

func (s *WorktreeSuite) TestCheckoutCreateInvalidBranch() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	for _, name := range []plumbing.ReferenceName{
		"foo",
		"-",
		"-foo",
		"refs/heads//",
		"refs/heads/..",
		"refs/heads/a..b",
		"refs/heads/.",
		// The creation rules, which apply to the shorthand recovered from a
		// refs/heads/ name. Validate accepts both: git clone replicates
		// refs/heads/-foo, and refs/heads/HEAD is a name git will store.
		"refs/heads/-foo",
		"refs/heads/HEAD",
	} {
		err := w.Checkout(&CheckoutOptions{
			Create: true,
			Branch: name,
		})

		s.ErrorIs(err, plumbing.ErrInvalidReferenceName, "branch %q", name)
		s.ErrorContains(err, string(name), "branch %q", name)
	}
}

// A name outside refs/heads/ takes the other arm of validateNewBranch and keeps the
// reference-name rules alone. The creation rules must not reach it: they would
// splice a second "refs/heads/" in front and judge that instead, which accepts
// the one-level spellings Validate exists to refuse.
func (s *WorktreeSuite) TestCheckoutCreateAppliesBranchRulesOnlyToBranches() {
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()),
	}

	// Accepted by check_refname_format and created by git branch -- @.
	s.NoError(w.Checkout(&CheckoutOptions{Create: true, Branch: "refs/heads/@"}))

	// Not a branch, so the shorthand rules do not apply and a leading "-" is
	// only a reference-name question, which Validate answers by accepting it.
	s.NoError(w.Checkout(&CheckoutOptions{Create: true, Branch: "refs/remotes/origin/-x"}))

	// The property this test exists for. A one-level name must keep the
	// reference-name rules: routed through ValidateBranchName instead, it
	// would be spliced to "refs/heads/CONFIG" and accepted, which is exactly
	// the spelling Validate's rule 2 is there to refuse.
	for _, name := range []plumbing.ReferenceName{"CONFIG", "ORIG_HEAD"} {
		err := w.Checkout(&CheckoutOptions{Create: true, Branch: name})
		s.ErrorIs(err, plumbing.ErrInvalidReferenceName, "branch %q", name)
	}
}

func (s *WorktreeSuite) TestCheckoutTag() {
	f := fixtures.ByTag("tags").One()
	r := NewRepositoryWithEmptyWorktree(f)
	defer func() { _ = r.Close() }()
	w, err := r.Worktree()
	s.NoError(err)

	err = w.Checkout(&CheckoutOptions{})
	s.NoError(err)
	head, err := w.r.Head()
	s.NoError(err)
	s.Equal("refs/heads/master", head.Name().String())

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())

	err = w.Checkout(&CheckoutOptions{Branch: "refs/tags/lightweight-tag"})
	s.NoError(err)
	head, err = w.r.Head()
	s.NoError(err)
	s.Equal("HEAD", head.Name().String())
	s.Equal("f7b877701fbf855b44c0a9e86f3fdce2c298b07f", head.Hash().String())

	err = w.Checkout(&CheckoutOptions{Branch: "refs/tags/commit-tag"})
	s.NoError(err)
	head, err = w.r.Head()
	s.NoError(err)
	s.Equal("HEAD", head.Name().String())
	s.Equal("f7b877701fbf855b44c0a9e86f3fdce2c298b07f", head.Hash().String())

	err = w.Checkout(&CheckoutOptions{Branch: "refs/tags/tree-tag"})
	s.NotNil(err)
	head, err = w.r.Head()
	s.NoError(err)
	s.Equal("HEAD", head.Name().String())
}

func (s *WorktreeSuite) TestCheckoutTagHash() {
	f := fixtures.ByTag("tags").One()
	r := NewRepositoryWithEmptyWorktree(f)
	defer func() { _ = r.Close() }()
	w, err := r.Worktree()
	s.NoError(err)

	for _, hash := range []string{
		"b742a2a9fa0afcfa9a6fad080980fbc26b007c69", // annotated tag
		"ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc", // commit tag
		"f7b877701fbf855b44c0a9e86f3fdce2c298b07f", // lightweight tag
	} {
		err = w.Checkout(&CheckoutOptions{
			Hash: plumbing.NewHash(hash),
		})
		s.NoError(err)
		head, err := w.r.Head()
		s.NoError(err)
		s.Equal("HEAD", head.Name().String())

		status, err := w.Status()
		s.NoError(err)
		s.True(status.IsClean())
	}

	for _, hash := range []string{
		"fe6cb94756faa81e5ed9240f9191b833db5f40ae", // blob tag
		"152175bf7e5580299fa1f0ba41ef6474cc043b70", // tree tag
	} {
		err = w.Checkout(&CheckoutOptions{
			Hash: plumbing.NewHash(hash),
		})
		s.NotNil(err)
	}
}

func (s *WorktreeSuite) TestCheckoutBisect() {
	if testing.Short() {
		s.T().Skip("skipping test in short mode.")
	}

	s.testCheckoutBisect("https://github.com/src-d/go-git.git")
}

func (s *WorktreeSuite) TestCheckoutBisectSubmodules() {
	s.testCheckoutBisect("https://github.com/git-fixtures/submodule.git")
}

// TestCheckoutBisect simulates a git bisect going through the git history and
// checking every commit over the previous commit
func (s *WorktreeSuite) testCheckoutBisect(url string) {
	f := fixtures.ByURL(url).One()
	r := NewRepositoryWithEmptyWorktree(f)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.NoError(err)

	iter, err := w.r.Log(&LogOptions{})
	s.NoError(err)

	iter.ForEach(func(commit *object.Commit) error {
		err := w.Checkout(&CheckoutOptions{Hash: commit.Hash})
		s.NoError(err)

		status, err := w.Status()
		s.NoError(err)
		s.True(status.IsClean())

		return nil
	})
}

func (s *WorktreeSuite) TestStatus() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	status, err := w.Status()
	s.NoError(err)

	s.False(status.IsClean())
	s.Len(status, 9)
}

func (s *WorktreeSuite) TestStatusEmpty() {
	fs := memfs.New()
	storage := memory.NewStorage()

	r, err := Init(storage, WithWorkTree(fs))
	defer func() { _ = r.Close() }()
	s.NoError(err)

	w, err := r.Worktree()
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())
	s.NotNil(status)
}

func (s *WorktreeSuite) TestStatusCheckedInBeforeIgnored() {
	fs := memfs.New()
	storage := memory.NewStorage()

	r, err := Init(storage, WithWorkTree(fs))
	defer func() { _ = r.Close() }()
	s.NoError(err)

	w, err := r.Worktree()
	s.NoError(err)

	err = util.WriteFile(fs, "fileToIgnore", []byte("Initial data"), 0o755)
	s.NoError(err)
	_, err = w.Add("fileToIgnore")
	s.NoError(err)

	_, err = w.Commit("Added file that will be ignored later", defaultTestCommitOptions())
	s.NoError(err)

	err = util.WriteFile(fs, ".gitignore", []byte("fileToIgnore\nsecondIgnoredFile"), 0o755)
	s.NoError(err)
	_, err = w.Add(".gitignore")
	s.NoError(err)
	_, err = w.Commit("Added .gitignore", defaultTestCommitOptions())
	s.NoError(err)
	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())
	s.NotNil(status)

	err = util.WriteFile(fs, "secondIgnoredFile", []byte("Should be completely ignored"), 0o755)
	s.NoError(err)
	status = nil
	status, err = w.Status()
	s.NoError(err)
	s.True(status.IsClean())
	s.NotNil(status)

	err = util.WriteFile(fs, "fileToIgnore", []byte("Updated data"), 0o755)
	s.NoError(err)
	status = nil
	status, err = w.Status()
	s.NoError(err)
	s.False(status.IsClean())
	s.NotNil(status)
}

func (s *WorktreeSuite) TestStatusEmptyDirty() {
	fs := memfs.New()
	err := util.WriteFile(fs, "foo", []byte("foo"), 0o755)
	s.NoError(err)

	storage := memory.NewStorage()

	r, err := Init(storage, WithWorkTree(fs))
	defer func() { _ = r.Close() }()
	s.NoError(err)

	w, err := r.Worktree()
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.False(status.IsClean())
	s.Len(status, 1)
}

func (s *WorktreeSuite) TestStatusUnmodified() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	status, err := w.StatusWithOptions(StatusOptions{Strategy: Preload})
	s.NoError(err)
	s.True(status.IsClean())
	s.False(status.IsUntracked("LICENSE"))

	s.Equal(Unmodified, status.File("LICENSE").Staging)
	s.Equal(Unmodified, status.File("LICENSE").Worktree)

	status, err = w.StatusWithOptions(StatusOptions{Strategy: Empty})
	s.NoError(err)
	s.True(status.IsClean())
	s.False(status.IsUntracked("LICENSE"))

	s.Equal(Untracked, status.File("LICENSE").Staging)
	s.Equal(Untracked, status.File("LICENSE").Worktree)
}

func (s *WorktreeSuite) TestResetUnreadableTreePreservesReferences() {
	const (
		targetBranch    = "refs/heads/target"
		newBranch       = "refs/heads/new"
		missingObjectID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		readmePath      = "README"
		readmeContent   = "initial\n"
		siblingPath     = "zsibling"
	)

	tests := []struct {
		name string
		run  func(*Worktree, plumbing.Hash) error
	}{
		{
			name: "checkout hash",
			run: func(w *Worktree, hash plumbing.Hash) error {
				return w.Checkout(&CheckoutOptions{Hash: hash})
			},
		},
		{
			name: "force checkout hash",
			run: func(w *Worktree, hash plumbing.Hash) error {
				return w.Checkout(&CheckoutOptions{Hash: hash, Force: true})
			},
		},
		{
			name: "checkout branch",
			run: func(w *Worktree, _ plumbing.Hash) error {
				return w.Checkout(&CheckoutOptions{Branch: targetBranch, Force: true})
			},
		},
		{
			name: "create branch",
			run: func(w *Worktree, hash plumbing.Hash) error {
				return w.Checkout(&CheckoutOptions{Branch: newBranch, Hash: hash, Create: true, Force: true})
			},
		},
		{
			name: "hard reset",
			run: func(w *Worktree, hash plumbing.Hash) error {
				return w.Reset(&ResetOptions{Commit: hash, Mode: HardReset})
			},
		},
		{
			name: "mixed reset",
			run: func(w *Worktree, hash plumbing.Hash) error {
				return w.Reset(&ResetOptions{Commit: hash, Mode: MixedReset})
			},
		},
		{
			name: "merge reset",
			run: func(w *Worktree, hash plumbing.Hash) error {
				return w.Reset(&ResetOptions{Commit: hash, Mode: MergeReset})
			},
		},
		{
			name: "keep reset",
			run: func(w *Worktree, hash plumbing.Hash) error {
				return w.Reset(&ResetOptions{Commit: hash, Mode: KeepReset})
			},
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			t := s.T()
			fs := memfs.New()
			r, err := Init(memory.NewStorage(), WithWorkTree(fs))
			s.Require().NoError(err)
			t.Cleanup(func() { require.NoError(t, r.Close()) })

			w, err := r.Worktree()
			s.Require().NoError(err)

			err = util.WriteFile(fs, readmePath, []byte(readmeContent), 0o644)
			s.Require().NoError(err)

			_, err = w.Add(readmePath)
			s.Require().NoError(err)

			initialHash, err := w.Commit("initial", &CommitOptions{Author: defaultSignature()})
			s.Require().NoError(err)

			initial, err := r.CommitObject(initialHash)
			s.Require().NoError(err)

			payload := writeBlob(t, r.Storer, []byte("payload\n"))
			target := buildCommitWithEntries(t, r.Storer, initial, initialHash, []object.TreeEntry{
				{Name: "adir", Mode: filemode.Dir, Hash: plumbing.NewHash(missingObjectID)},
				{Name: siblingPath, Mode: filemode.Regular, Hash: payload},
			}, "absent subtree")

			err = r.Storer.SetReference(plumbing.NewHashReference(targetBranch, target.Hash))
			s.Require().NoError(err)

			snapshotReferences := func() map[plumbing.ReferenceName]string {
				t.Helper()

				iter, err := r.Storer.IterReferences()
				s.Require().NoError(err)

				refs := make(map[plumbing.ReferenceName]string)
				err = iter.ForEach(func(ref *plumbing.Reference) error {
					refs[ref.Name()] = ref.String()
					return nil
				})
				s.Require().NoError(err)

				return refs
			}
			beforeRefs := snapshotReferences()
			beforeIndex := snapshotIndex(t, r)

			err = tc.run(w, target.Hash)
			s.Require().ErrorIs(err, plumbing.ErrObjectNotFound)

			s.Equal(beforeRefs, snapshotReferences())
			s.Equal(beforeIndex, snapshotIndex(t, r))

			readme, err := util.ReadFile(fs, readmePath)
			s.Require().NoError(err)
			s.Equal(readmeContent, string(readme))

			_, err = fs.Lstat(siblingPath)
			s.ErrorIs(err, os.ErrNotExist)

			_, err = w.Commit("after failed reset", &CommitOptions{Author: defaultSignature()})
			s.ErrorIs(err, ErrEmptyCommit)

			err = w.Checkout(&CheckoutOptions{Hash: initialHash, Force: true})
			s.Require().NoError(err)

			status, err := w.Status()
			s.Require().NoError(err)
			s.True(status.IsClean())
		})
	}
}

func snapshotIndex(t *testing.T, r *Repository) []byte {
	t.Helper()

	idx, err := r.Storer.Index()
	require.NoError(t, err)

	var buf bytes.Buffer
	err = index.NewEncoder(&buf, crypto.SHA1.New()).Encode(idx)
	require.NoError(t, err)

	return buf.Bytes()
}

func (s *WorktreeSuite) TestReset() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	commit := plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9")

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	branch, err := w.r.Reference(plumbing.Master, false)
	s.NoError(err)
	s.NotEqual(commit, branch.Hash())

	err = w.Reset(&ResetOptions{Mode: MergeReset, Commit: commit})
	s.NoError(err)

	branch, err = w.r.Reference(plumbing.Master, false)
	s.NoError(err)
	s.Equal(commit, branch.Hash())

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

func (s *WorktreeSuite) TestResetWithUntracked() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	commit := plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9")

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	err = util.WriteFile(fs, "foo", nil, 0o755)
	s.NoError(err)

	err = w.Reset(&ResetOptions{Mode: MergeReset, Commit: commit})
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	for file, st := range status {
		if file == "foo" {
			s.Equal(Untracked, st.Worktree)
			s.Equal(Untracked, st.Staging)
			continue
		}
		if st.Worktree != Unmodified || st.Staging != Unmodified {
			s.Fail("file %s not unmodified", file)
		}
	}
}

func (s *WorktreeSuite) TestResetSoft() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	commit := plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9")

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	err = w.Reset(&ResetOptions{Mode: SoftReset, Commit: commit})
	s.NoError(err)

	branch, err := w.r.Reference(plumbing.Master, false)
	s.NoError(err)
	s.Equal(commit, branch.Hash())

	status, err := w.Status()
	s.NoError(err)
	s.False(status.IsClean())
	s.Equal(Added, status.File("CHANGELOG").Staging)
}

func (s *WorktreeSuite) TestResetMixed() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	commit := plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9")

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	err = w.Reset(&ResetOptions{Mode: MixedReset, Commit: commit})
	s.NoError(err)

	branch, err := w.r.Reference(plumbing.Master, false)
	s.NoError(err)
	s.Equal(commit, branch.Hash())

	status, err := w.Status()
	s.NoError(err)
	s.False(status.IsClean())
	s.Equal(Untracked, status.File("CHANGELOG").Staging)
}

func (s *WorktreeSuite) TestResetMerge() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	commitA := plumbing.NewHash("918c48b83bd081e863dbe1b80f8998f058cd8294")
	commitB := plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9")

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	err = w.Reset(&ResetOptions{Mode: MergeReset, Commit: commitA})
	s.NoError(err)

	branch, err := w.r.Reference(plumbing.Master, false)
	s.NoError(err)
	s.Equal(commitA, branch.Hash())

	f, err := fs.Create(".gitignore")
	s.NoError(err)
	_, err = f.Write([]byte("foo"))
	s.NoError(err)
	err = f.Close()
	s.NoError(err)

	err = w.Reset(&ResetOptions{Mode: MergeReset, Commit: commitB})
	s.ErrorIs(err, ErrUnstagedChanges)

	branch, err = w.r.Reference(plumbing.Master, false)
	s.NoError(err)
	s.Equal(commitA, branch.Hash())
}

func (s *WorktreeSuite) TestResetKeep() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	commit := plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9")

	err := w.Checkout(&CheckoutOptions{})
	s.Require().NoError(err)

	// KeepReset with no local changes should succeed and update the worktree.
	err = w.Reset(&ResetOptions{Mode: KeepReset, Commit: commit})
	s.Require().NoError(err)

	branch, err := w.r.Reference(plumbing.Master, false)
	s.NoError(err)
	s.Equal(commit, branch.Hash())

	// CHANGELOG was added in the commit being reset away; it should be gone.
	_, statErr := fs.Stat("CHANGELOG")
	s.Error(statErr, "CHANGELOG should have been removed by KeepReset")
}

// TestResetKeepConflict verifies that KeepReset is aborted when a file that
// would be changed by the reset has local modifications — matching
// git reset --keep behaviour.
func (s *WorktreeSuite) TestResetKeepConflict() {
	tempDir := s.T().TempDir()
	repoDir := filepath.Join(tempDir, "repo")

	// Build a repo with two commits that both touch "tracked.txt".
	r, err := PlainInit(repoDir, false)
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()
	w, err := r.Worktree()
	s.Require().NoError(err)

	commitA := CommitNewFile(s.T(), r, "tracked.txt")

	// Advance to commitB by changing tracked.txt.
	s.Require().NoError(util.WriteFile(w.filesystem, "tracked.txt", []byte("version B"), 0o644))
	_, err = w.Add("tracked.txt")
	s.Require().NoError(err)
	commitB, err := w.Commit("second", &CommitOptions{Author: defaultSignature()})
	s.Require().NoError(err)

	// Go back to commitA cleanly.
	err = w.Reset(&ResetOptions{Mode: HardReset, Commit: commitA})
	s.Require().NoError(err)

	// Make a local (unstaged) modification to tracked.txt, which differs
	// between commitA and commitB.
	s.Require().NoError(util.WriteFile(w.filesystem, "tracked.txt", []byte("local change"), 0o644))

	// KeepReset to commitB should be aborted.
	err = w.Reset(&ResetOptions{Mode: KeepReset, Commit: commitB})
	s.ErrorIs(err, ErrLocalChanges)

	// HEAD must not have moved.
	head, err := r.Head()
	s.NoError(err)
	s.Equal(commitA, head.Hash())
}

// TestResetKeepUntrackedPreserved verifies that KeepReset never deletes
// untracked files, just like real git reset --keep.
func (s *WorktreeSuite) TestResetKeepUntrackedPreserved() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	commit := plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9")

	err := w.Checkout(&CheckoutOptions{})
	s.Require().NoError(err)

	// Create an untracked file.
	s.Require().NoError(util.WriteFile(fs, "untracked.txt", []byte("keep me"), 0o644))

	err = w.Reset(&ResetOptions{Mode: KeepReset, Commit: commit})
	s.Require().NoError(err)

	_, statErr := fs.Stat("untracked.txt")
	s.NoError(statErr, "untracked file was deleted by KeepReset")
}

// TestResetKeepSparselyUntracked verifies that KeepReset with SparseDirs
// removes tracked files outside the new sparse set from disk, writes files
// in the new sparse set, and preserves untracked files in the removed dirs —
// matching real git reset --keep behaviour.
func (s *WorktreeSuite) TestResetKeepSparselyUntracked() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	// Sparse-populate the "go" directory first.
	s.Require().NoError(w.Reset(&ResetOptions{Mode: KeepReset, SparseDirs: []string{"go"}}))

	goFiles, err := fs.ReadDir("go")
	s.Require().NoError(err)
	s.Require().NotEmpty(goFiles, "expected tracked files in go/ after KeepReset with SparseDirs=[go]")

	// Create an untracked file inside the soon-to-be-removed sparse dir.
	s.Require().NoError(util.WriteFile(fs, "go/untracked.txt", []byte("do not delete me"), 0o644))

	// Switch sparse set from "go" to "php" using KeepReset. There are no
	// local modifications to tracked files, so the keep-check must pass.
	s.Require().NoError(w.Reset(&ResetOptions{Mode: KeepReset, SparseDirs: []string{"php"}}))

	// Tracked files in the removed "go" sparse dir must be removed from disk;
	// git always removes SkipWorktree-marked files from the worktree.
	firstGoFile := filepath.Join("go", goFiles[0].Name())
	_, statErr := fs.Stat(firstGoFile)
	s.Require().Error(statErr, "tracked file %q in removed sparse dir should have been removed", firstGoFile)

	// Untracked file in the removed sparse dir must be preserved.
	_, statErr = fs.Stat("go/untracked.txt")
	s.Require().NoError(statErr, "untracked file inside removed sparse dir was deleted by KeepReset")

	// Files in the new sparse dir must now be present.
	phpFiles, err := fs.ReadDir("php")
	s.Require().NoError(err)
	s.NotEmpty(phpFiles, "expected php/ files after KeepReset sparse switch")
}

// TestResetKeepConflictNotOnSparseExcluded verifies that KeepReset does not
// abort when a file that changes between commits is SkipWorktree (i.e. outside
// the current sparse set). Such a file is absent from the worktree and has no
// local modifications, so it must not be counted as a conflict.
func (s *WorktreeSuite) TestResetKeepConflictNotOnSparseExcluded() {
	tempDir := s.T().TempDir()
	repoDir := filepath.Join(tempDir, "repo")

	r, err := PlainInit(repoDir, false)
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()
	w, err := r.Worktree()
	s.Require().NoError(err)

	// commitA: create tracked.txt and subdir/other.txt
	commitA := CommitNewFile(s.T(), r, "tracked.txt")

	// commitB: change tracked.txt (so it appears in the tree-to-tree diff)
	s.Require().NoError(util.WriteFile(w.filesystem, "tracked.txt", []byte("version B"), 0o644))
	_, err = w.Add("tracked.txt")
	s.Require().NoError(err)
	commitB, err := w.Commit("second", &CommitOptions{Author: defaultSignature()})
	s.Require().NoError(err)

	// Go back to commitA and apply a sparse checkout that excludes tracked.txt
	// by resetting with a SparseDirs that doesn't contain it.
	// We use a subdirectory "subdir" that doesn't actually exist in the tree;
	// we skip validation so we can force SkipWorktree onto all files.
	err = w.Reset(&ResetOptions{
		Mode:                    HardReset,
		Commit:                  commitA,
		SparseDirs:              []string{"subdir"},
		SkipSparseDirValidation: true,
	})
	s.Require().NoError(err)

	// Now tracked.txt should be SkipWorktree=true (not on disk). A KeepReset
	// to commitB touches tracked.txt in the tree diff, but since it isn't
	// locally modified (it's sparse-excluded), the check must pass.
	err = w.Reset(&ResetOptions{
		Mode:                    KeepReset,
		Commit:                  commitB,
		SparseDirs:              []string{"subdir"},
		SkipSparseDirValidation: true,
	})
	s.Require().NoError(err)

	head, err := r.Head()
	s.Require().NoError(err)
	s.Equal(commitB, head.Hash(), "HEAD should advance to commitB")
}

// TestResetKeepSparseConflict verifies that KeepReset is aborted when a change
// in SparseDirs would remove a currently-on-disk tracked file that has local
// modifications — matching git reset --keep behaviour.
func (s *WorktreeSuite) TestResetKeepSparseConflict() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	// Sparse-populate the "go" directory so its tracked files are on disk.
	s.Require().NoError(w.Reset(&ResetOptions{Mode: KeepReset, SparseDirs: []string{"go"}}))

	// Find a tracked file inside go/ to dirty.
	goFiles, err := fs.ReadDir("go")
	s.Require().NoError(err)
	s.Require().NotEmpty(goFiles, "expected tracked files in go/ after sparse reset")

	dirtyFile := filepath.Join("go", goFiles[0].Name())
	s.Require().NoError(util.WriteFile(fs, dirtyFile, []byte("local modification"), 0o644))

	// Switching SparseDirs from "go" to "php" (same commit) would remove
	// dirty go/ files from disk — KeepReset must refuse.
	err = w.Reset(&ResetOptions{Mode: KeepReset, SparseDirs: []string{"php"}})
	s.ErrorIs(err, ErrLocalChanges, "KeepReset should abort when SparseDirs removal would discard local mods")
}

// TestResetKeepUntrackedOverwrite verifies that KeepReset is aborted when an
// untracked file exists at a path that the target commit would write — matching
// git reset --keep behaviour (would otherwise silently overwrite the file).
func (s *WorktreeSuite) TestResetKeepUntrackedOverwrite() {
	tempDir := s.T().TempDir()
	repoDir := filepath.Join(tempDir, "repo")

	r, err := PlainInit(repoDir, false)
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()
	w, err := r.Worktree()
	s.Require().NoError(err)

	// commitA: only tracked.txt exists.
	commitA := CommitNewFile(s.T(), r, "tracked.txt")

	// commitB: add new.txt alongside tracked.txt.
	s.Require().NoError(util.WriteFile(w.filesystem, "new.txt", []byte("tracked content"), 0o644))
	_, err = w.Add("new.txt")
	s.Require().NoError(err)
	commitB, err := w.Commit("add new.txt", &CommitOptions{Author: defaultSignature()})
	s.Require().NoError(err)

	// Go back to commitA so new.txt is absent from the worktree.
	err = w.Reset(&ResetOptions{Mode: HardReset, Commit: commitA})
	s.Require().NoError(err)

	// Place an untracked file at the path that commitB will insert.
	s.Require().NoError(util.WriteFile(w.filesystem, "new.txt", []byte("untracked content"), 0o644))

	// KeepReset to commitB must abort because new.txt would be overwritten.
	err = w.Reset(&ResetOptions{Mode: KeepReset, Commit: commitB})
	s.ErrorIs(err, ErrLocalChanges, "KeepReset should abort when an untracked file would be overwritten")

	// HEAD must not have moved.
	head, err := r.Head()
	s.NoError(err)
	s.Equal(commitA, head.Hash())
}

func (s *WorktreeSuite) TestResetHardRecoversFromUnreadableHEADTree() {
	const (
		readmePath       = "README"
		initialContent   = "initial\n"
		directoryName    = "dir"
		childPath        = directoryName + "/child"
		stagedPath       = "staged"
		untrackedPath    = "untracked"
		untrackedContent = "keep\n"
	)

	tests := []struct {
		name          string
		missingRoot   bool
		forceCheckout bool
	}{
		{name: "subtree/reset"},
		{name: "subtree/force checkout", forceCheckout: true},
		{name: "root/reset", missingRoot: true},
		{name: "root/force checkout", missingRoot: true, forceCheckout: true},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			t := s.T()
			st := memory.NewStorage()
			fs := memfs.New()
			r, err := Init(st, WithWorkTree(fs))
			s.Require().NoError(err)
			t.Cleanup(func() { require.NoError(t, r.Close()) })

			w, err := r.Worktree()
			s.Require().NoError(err)

			err = util.WriteFile(fs, readmePath, []byte(initialContent), 0o644)
			s.Require().NoError(err)

			_, err = w.Add(readmePath)
			s.Require().NoError(err)

			target, err := w.Commit("initial", &CommitOptions{Author: defaultSignature()})
			s.Require().NoError(err)

			err = util.WriteFile(fs, readmePath, []byte("changed\n"), 0o644)
			s.Require().NoError(err)

			err = util.WriteFile(fs, childPath, []byte("tracked\n"), 0o644)
			s.Require().NoError(err)

			_, err = w.Add(".")
			s.Require().NoError(err)

			current, err := w.Commit("with subtree", &CommitOptions{Author: defaultSignature()})
			s.Require().NoError(err)

			commit, err := r.CommitObject(current)
			s.Require().NoError(err)

			tree, err := commit.Tree()
			s.Require().NoError(err)

			entry, err := tree.FindEntry(directoryName)
			s.Require().NoError(err)

			err = util.WriteFile(fs, stagedPath, []byte("staged\n"), 0o644)
			s.Require().NoError(err)

			_, err = w.Add(stagedPath)
			s.Require().NoError(err)

			err = util.WriteFile(fs, untrackedPath, []byte(untrackedContent), 0o644)
			s.Require().NoError(err)

			missingHash := entry.Hash
			if tc.missingRoot {
				missingHash = tree.Hash
			}
			delete(st.Objects, missingHash)
			delete(st.Trees, missingHash)

			for range 2 {
				if tc.forceCheckout {
					err = w.Checkout(&CheckoutOptions{Hash: target, Force: true})
				} else {
					err = w.Reset(&ResetOptions{Commit: target, Mode: HardReset})
				}
				s.Require().NoError(err)

				head, err := r.Head()
				s.Require().NoError(err)
				s.Equal(target, head.Hash())

				idx, err := st.Index()
				s.Require().NoError(err)
				s.Require().Len(idx.Entries, 1)
				s.Equal(readmePath, idx.Entries[0].Name)

				data, err := util.ReadFile(fs, readmePath)
				s.Require().NoError(err)
				s.Equal(initialContent, string(data))

				for _, path := range []string{childPath, stagedPath} {
					_, err := fs.Lstat(path)
					s.ErrorIs(err, os.ErrNotExist, "path: %s", path)
				}

				data, err = util.ReadFile(fs, untrackedPath)
				s.Require().NoError(err)
				s.Equal(untrackedContent, string(data))

				status, err := w.Status()
				s.Require().NoError(err)
				s.Require().Len(status, 1)
				s.Equal(Untracked, status.File(untrackedPath).Worktree)
			}
		})
	}
}

func (s *WorktreeSuite) TestResetHard() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	commit := plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9")

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	f, err := fs.Create(".gitignore")
	s.NoError(err)
	_, err = f.Write([]byte("foo"))
	s.NoError(err)
	err = f.Close()
	s.NoError(err)

	err = w.Reset(&ResetOptions{Mode: HardReset, Commit: commit})
	s.NoError(err)

	branch, err := w.r.Reference(plumbing.Master, false)
	s.NoError(err)
	s.Equal(commit, branch.Hash())
}

func (s *WorktreeSuite) TestResetHardSubFolders() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	err = fs.MkdirAll("dir", os.ModePerm)
	s.NoError(err)
	tf, err := fs.Create("dir/testfile.txt")
	s.NoError(err)
	_, err = tf.Write([]byte("testfile content"))
	s.NoError(err)
	err = tf.Close()
	s.NoError(err)
	_, err = w.Add("dir/testfile.txt")
	s.NoError(err)
	_, err = w.Commit("testcommit", &CommitOptions{Author: &object.Signature{Name: "name", Email: "email"}})
	s.NoError(err)

	err = fs.Remove("dir/testfile.txt")
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.False(status.IsClean())

	err = w.Reset(&ResetOptions{Files: []string{"./dir/testfile.txt"}, Mode: HardReset})
	s.NoError(err)

	status, err = w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

func (s *WorktreeSuite) TestResetHardWithGitIgnore() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	tf, err := fs.Create("newTestFile.txt")
	s.NoError(err)
	_, err = tf.Write([]byte("testfile content"))
	s.NoError(err)
	err = tf.Close()
	s.NoError(err)
	_, err = w.Add("newTestFile.txt")
	s.NoError(err)
	_, err = w.Commit("testcommit", &CommitOptions{Author: &object.Signature{Name: "name", Email: "email"}})
	s.NoError(err)

	err = fs.Remove("newTestFile.txt")
	s.NoError(err)
	f, err := fs.Create(".gitignore")
	s.NoError(err)
	_, err = f.Write([]byte("foo\n"))
	s.NoError(err)
	_, err = f.Write([]byte("newTestFile.txt\n"))
	s.NoError(err)
	err = f.Close()
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.False(status.IsClean())

	err = w.Reset(&ResetOptions{Mode: HardReset})
	s.NoError(err)

	status, err = w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

// TestResetHardTrackedFileInIgnoredDir covers the case the IgnoreScope
// optimization actually targets: a tracked file living inside a gitignored
// directory. The walker must descend into the directory because trackedDirs
// records it as containing tracked descendants, so the Delete-on-disk shows
// up as a change and HardReset restores the file.
func (s *WorktreeSuite) TestResetHardTrackedFileInIgnoredDir() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	err = fs.MkdirAll("vendor", os.ModePerm)
	s.NoError(err)
	tf, err := fs.Create("vendor/keep.txt")
	s.NoError(err)
	_, err = tf.Write([]byte("tracked content"))
	s.NoError(err)
	err = tf.Close()
	s.NoError(err)
	_, err = w.Add("vendor/keep.txt")
	s.NoError(err)

	gi, err := fs.Create(".gitignore")
	s.NoError(err)
	_, err = gi.Write([]byte("vendor/\n"))
	s.NoError(err)
	err = gi.Close()
	s.NoError(err)
	_, err = w.Add(".gitignore")
	s.NoError(err)

	_, err = w.Commit("testcommit", &CommitOptions{Author: &object.Signature{Name: "name", Email: "email"}})
	s.NoError(err)

	err = fs.Remove("vendor/keep.txt")
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.False(status.IsClean())

	err = w.Reset(&ResetOptions{Mode: HardReset})
	s.NoError(err)

	status, err = w.Status()
	s.NoError(err)
	s.True(status.IsClean())

	got, err := util.ReadFile(fs, "vendor/keep.txt")
	s.NoError(err)
	s.Equal("tracked content", string(got))
}

// TestResetHardModifiedTrackedFileWithGitIgnore complements
// TestResetHardWithGitIgnore by exercising modification (not deletion) of a
// tracked file whose name is gitignored. The pre-#2048 post-walk filter
// would have dropped this Modify action; with the noder-based matcher,
// tracked entries are preserved regardless of ignore rules.
func (s *WorktreeSuite) TestResetHardModifiedTrackedFileWithGitIgnore() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	tf, err := fs.Create("tracked.txt")
	s.NoError(err)
	_, err = tf.Write([]byte("v1"))
	s.NoError(err)
	err = tf.Close()
	s.NoError(err)
	_, err = w.Add("tracked.txt")
	s.NoError(err)

	gi, err := fs.Create(".gitignore")
	s.NoError(err)
	_, err = gi.Write([]byte("tracked.txt\n"))
	s.NoError(err)
	err = gi.Close()
	s.NoError(err)
	_, err = w.Add(".gitignore")
	s.NoError(err)

	_, err = w.Commit("testcommit", &CommitOptions{Author: &object.Signature{Name: "name", Email: "email"}})
	s.NoError(err)

	err = util.WriteFile(fs, "tracked.txt", []byte("v2 dirty"), 0o644)
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.False(status.IsClean())

	err = w.Reset(&ResetOptions{Mode: HardReset})
	s.NoError(err)

	status, err = w.Status()
	s.NoError(err)
	s.True(status.IsClean())

	got, err := util.ReadFile(fs, "tracked.txt")
	s.NoError(err)
	s.Equal("v1", string(got))
}

// TestMergeResetRemovesTrackedFileInIgnoredDir is the regression test for
// the case Copilot flagged on this PR. resetIndex runs immediately before
// resetWorktree and removes paths from the index, so a tracked path inside
// a gitignored directory that is being removed by the reset would no
// longer be in idxMap. If the noder's IgnoreScope were engaged here, it
// would prune the path during the walk and the Delete action needed to
// remove the file from disk would never be emitted. resetWorktree must
// keep excludeIgnoredChanges=false so MergeReset still cleans the file up.
func (s *WorktreeSuite) TestMergeResetRemovesTrackedFileInIgnoredDir() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	gi, err := fs.Create(".gitignore")
	s.NoError(err)
	_, err = gi.Write([]byte("vendor/\n"))
	s.NoError(err)
	err = gi.Close()
	s.NoError(err)
	_, err = w.Add(".gitignore")
	s.NoError(err)

	err = fs.MkdirAll("vendor", os.ModePerm)
	s.NoError(err)
	tf, err := fs.Create("vendor/keep.txt")
	s.NoError(err)
	_, err = tf.Write([]byte("tracked content"))
	s.NoError(err)
	err = tf.Close()
	s.NoError(err)
	_, err = w.Add("vendor/keep.txt")
	s.NoError(err)
	withFile, err := w.Commit("with file", &CommitOptions{Author: &object.Signature{Name: "name", Email: "email"}})
	s.NoError(err)

	_, err = w.Remove("vendor/keep.txt")
	s.NoError(err)
	withoutFile, err := w.Commit("without file", &CommitOptions{Author: &object.Signature{Name: "name", Email: "email"}})
	s.NoError(err)

	// HardReset back to "with file" so the tracked, gitignored path is on disk.
	err = w.Reset(&ResetOptions{Mode: HardReset, Commit: withFile})
	s.NoError(err)
	_, err = fs.Stat("vendor/keep.txt")
	s.NoError(err)

	// MergeReset to "without file" must remove the path even though the
	// directory matches an ignore rule.
	err = w.Reset(&ResetOptions{Mode: MergeReset, Commit: withoutFile})
	s.NoError(err)
	_, err = fs.Stat("vendor/keep.txt")
	s.True(os.IsNotExist(err), "vendor/keep.txt must be removed after MergeReset, got err=%v", err)
}

func (s *WorktreeSuite) TestResetSparsely() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	sparseResetDirs := []string{"php"}

	err := w.Reset(&ResetOptions{Mode: HardReset, SparseDirs: sparseResetDirs})
	s.NoError(err)

	files, err := fs.ReadDir("/")
	s.NoError(err)
	s.Len(files, 1)
	s.Equal("php", files[0].Name())

	files, err = fs.ReadDir("/php")
	s.NoError(err)
	s.Len(files, 1)
	s.Equal("crappy.php", files[0].Name())
}

func (s *WorktreeSuite) TestResetSparselyInvalidDir() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	tests := []struct {
		name    string
		opts    ResetOptions
		wantErr bool
	}{
		{
			name:    "non existent directory",
			opts:    ResetOptions{SparseDirs: []string{"non-existent"}},
			wantErr: true,
		},
		{
			name:    "exists but is not directory",
			opts:    ResetOptions{SparseDirs: []string{"php/crappy.php"}},
			wantErr: true,
		},
		{
			name:    "skip validation for non existent directory",
			opts:    ResetOptions{SparseDirs: []string{"non-existent"}, SkipSparseDirValidation: true},
			wantErr: false,
		},
	}

	for _, test := range tests {
		s.Run(test.name, func() {
			err := w.Reset(&test.opts)
			if test.wantErr {
				s.Require().ErrorIs(err, ErrSparseResetDirectoryNotFound)
				return
			}
			s.Require().NoError(err)
		})
	}
}

func snapshotSubtree(t *testing.T, fs billy.Filesystem, root string) map[string]string {
	t.Helper()

	snapshot := map[string]string{}

	var walk func(string)
	walk = func(p string) {
		fi, err := fs.Lstat(p)
		require.NoError(t, err)

		if !fi.IsDir() {
			data, err := util.ReadFile(fs, p)
			require.NoError(t, err)
			snapshot[p] = string(data)
			return
		}

		snapshot[p+"/"] = ""
		children, err := fs.ReadDir(p)
		require.NoError(t, err)
		for _, child := range children {
			walk(path.Join(p, child.Name()))
		}
	}
	walk(root)

	return snapshot
}

func TestRemovalPreservesNonemptyDirectories(t *testing.T) {
	t.Parallel()

	for _, backend := range []string{"memfs", "osfs"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()

			raw := memfs.New()
			if backend == "osfs" {
				raw = osfs.New(t.TempDir())
			}
			wrapped := newWorktreeFilesystem(raw, true, false)

			for name, content := range map[string]string{
				"sub/.git":         "gitdir: ../.git/modules/sub\n",
				"sub/a.txt":        "tracked",
				"sub/dirty.txt":    "uncommitted",
				"sub/nested/b.txt": "nested",
			} {
				require.NoError(t, util.WriteFile(raw, name, []byte(content), 0o644))
			}

			expected := map[string]string{
				"sub/":             "",
				"sub/.git":         "gitdir: ../.git/modules/sub\n",
				"sub/a.txt":        "tracked",
				"sub/dirty.txt":    "uncommitted",
				"sub/nested/":      "",
				"sub/nested/b.txt": "nested",
			}
			require.Equal(t, expected, snapshotSubtree(t, raw, "sub"))
			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, "sub", filemode.Submodule))
			require.Equal(t, expected, snapshotSubtree(t, raw, "sub"))

			require.NoError(t, util.WriteFile(raw, "p/q/only.txt", []byte("remove"), 0o644))
			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, "p/q/only.txt", filemode.Regular))
			_, err := raw.Lstat("p")
			require.ErrorIs(t, err, os.ErrNotExist)

			// An empty submodule worktree is what rmdir takes.
			require.NoError(t, raw.MkdirAll("empty", 0o755))
			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, "empty", filemode.Submodule))
			_, err = raw.Lstat("empty")
			require.ErrorIs(t, err, os.ErrNotExist)

			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, "missing", filemode.Regular))

			require.NoError(t, util.WriteFile(raw, "tracked.txt/precious", []byte("keep"), 0o644))
			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, "tracked.txt", filemode.Regular))
			require.Equal(t, map[string]string{
				"tracked.txt/":         "",
				"tracked.txt/precious": "keep",
			}, snapshotSubtree(t, raw, "tracked.txt"))
		})
	}
}

// stubReadDirFS answers ReadDir of dir with err instead of its contents, for
// the first call only when once is set. Both shapes leave a directory that a
// removal will refuse: one written to between the check and that removal, and
// one whose entries cannot be read at all.
type stubReadDirFS struct {
	billy.Filesystem

	dir  string
	err  error
	once bool
	hits int
}

func (f *stubReadDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == f.dir && (!f.once || f.hits == 0) {
		f.hits++
		return nil, f.err
	}

	return f.Filesystem.ReadDir(name)
}

// A directory a removal leaves behind is kept, whether it is the name being
// removed or one above it, and whether it was found empty and then written to
// or never read at all. The removal fails with an error no backend spells the
// same way, and upstream Git warns where rmdir fails and carries on.
func TestRemovalKeepsDirectoriesItCannotRemove(t *testing.T) {
	t.Parallel()

	full := map[string]string{
		"sub/":         "",
		"sub/gone.txt": "gone",
		"sub/keep.txt": "keep",
	}
	kept := map[string]string{
		"sub/":         "",
		"sub/keep.txt": "keep",
	}

	for _, test := range []struct {
		name     string
		target   string
		readDir  error
		once     bool
		expected map[string]string
	}{
		{name: "filled directory", target: "sub", once: true, expected: full},
		{name: "filled parent", target: "sub/gone.txt", once: true, expected: kept},
		{name: "unreadable directory", target: "sub", readDir: os.ErrPermission, expected: full},
		{name: "unreadable parent", target: "sub/gone.txt", readDir: os.ErrPermission, expected: kept},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			raw := memfs.New()
			for name, content := range map[string]string{
				"sub/gone.txt": "gone",
				"sub/keep.txt": "keep",
			} {
				require.NoError(t, util.WriteFile(raw, name, []byte(content), 0o644))
			}

			stub := &stubReadDirFS{Filesystem: raw, dir: "sub", err: test.readDir, once: test.once}
			require.NoError(t, rmEntryAndDirsIfEmpty(newWorktreeFilesystem(stub, true, false), test.target, unknownMode))

			require.Positive(t, stub.hits, "sub was never read")
			require.Equal(t, test.expected, snapshotSubtree(t, raw, "sub"))
		})
	}
}

func TestRemovalRefusesDotGitAliases(t *testing.T) {
	t.Parallel()

	for _, backend := range []string{"memfs", "osfs"} {
		for _, name := range []string{".git", "a/.git/b", "sub/.GIT", "sub/git~1"} {
			for _, directory := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/refuse/%q/directory=%t", backend, name, directory), func(t *testing.T) {
					t.Parallel()

					raw := memfs.New()
					if backend == "osfs" {
						raw = osfs.New(t.TempDir())
					}

					p := name
					if directory {
						p += "/inner.txt"
					}
					require.NoError(t, util.WriteFile(raw, p, []byte("keep"), 0o644))

					before := snapshotSubtree(t, raw, name)
					require.Error(t, rmEntryAndDirsIfEmpty(newWorktreeFilesystem(raw, true, false), name, unknownMode))
					require.Equal(t, before, snapshotSubtree(t, raw, name))
				})
			}
		}
	}
}

// Git preserves a removed submodule's worktree even when it contains local changes.
func TestResetPreservesSubmoduleDirectory(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}

	for _, implementation := range []string{"go-git", "git"} {
		t.Run(implementation, func(t *testing.T) {
			t.Parallel()

			gitRun := func(dir string, args ...string) string {
				t.Helper()
				overrides := []string{
					"-c", "protocol.file.allow=always",
					"-c", "submodule.recurse=false",
					"-C", dir,
				}
				out, err := gitenv.CommandContext(t.Context(), "git", append(overrides, args...)...).CombinedOutput()
				require.NoError(t, err, "git %q: %s", args, out)
				return strings.TrimSpace(string(out))
			}

			root := t.TempDir()
			source, parent := filepath.Join(root, "source"), filepath.Join(root, "parent")
			for _, dir := range []string{source, parent} {
				require.NoError(t, os.Mkdir(dir, 0o755))
				gitRun(dir, "init", "-q")
			}

			write := func(dir, name, content string) {
				t.Helper()
				p := filepath.Join(dir, filepath.FromSlash(name))
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
				require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
			}

			write(source, "a.txt", "tracked\n")
			write(source, "nested/b.txt", "nested\n")
			gitRun(source, "add", ".")
			gitRun(source, "commit", "-qm", "source")

			write(parent, "safe.txt", "keep\n")
			gitRun(parent, "add", ".")
			gitRun(parent, "commit", "-qm", "base")
			base := plumbing.NewHash(gitRun(parent, "rev-parse", "HEAD"))

			gitRun(parent, "submodule", "add", "-q", source, "sub")
			write(parent, "removed.txt", "remove\n")
			gitRun(parent, "add", ".")
			gitRun(parent, "commit", "-qm", "submodule")

			write(parent, "sub/a.txt", "dirty tracked\n")
			write(parent, "sub/dirty.txt", "untracked work\n")
			write(parent, "sub/nested/extra.txt", "nested untracked\n")
			require.Equal(t, "true",
				gitRun(filepath.Join(parent, "sub"), "rev-parse", "--is-inside-work-tree"))

			raw := osfs.New(parent)
			before := snapshotSubtree(t, raw, "sub")
			require.Len(t, before, 7)

			r, err := PlainOpen(parent)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, r.Close()) })
			w, err := r.Worktree()
			require.NoError(t, err)

			if implementation == "git" {
				gitRun(parent, "reset", "--hard", base.String())
			} else {
				require.NoError(t, w.Reset(&ResetOptions{Mode: HardReset, Commit: base}))
			}

			require.Equal(t, before, snapshotSubtree(t, raw, "sub"))
			for _, name := range []string{"removed.txt", ".gitmodules"} {
				_, err := raw.Lstat(name)
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			require.Equal(t, base.String(), gitRun(parent, "rev-parse", "HEAD"))
			require.Equal(t, "safe.txt", gitRun(parent, "ls-files"))
		})
	}
}

func TestRemovalPreservesLeadingSymlink(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"link/file.txt", "link/nested/file.txt", "dangling/file.txt"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			raw := memfs.New()
			require.NoError(t, util.WriteFile(raw, "target/file.txt", []byte("keep"), 0o644))
			require.NoError(t, util.WriteFile(raw, "target/nested/file.txt", []byte("nested"), 0o644))
			require.NoError(t, raw.Symlink("target", "link"))
			require.NoError(t, raw.Symlink("missing", "dangling"))
			before := snapshotSubtree(t, raw, "target")
			wrapped := newWorktreeFilesystem(raw, true, false)

			require.ErrorIs(t, wrapped.Remove(name), errLeadingSymlink)
			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, name, unknownMode))
			require.Equal(t, before, snapshotSubtree(t, raw, "target"))
			for link, target := range map[string]string{"link": "target", "dangling": "missing"} {
				got, err := raw.Readlink(link)
				require.NoError(t, err)
				require.Equal(t, target, got)
			}
		})
	}
}

func TestResetPreservesLeadingSymlink(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}

	for _, implementation := range []string{"go-git", "git"} {
		t.Run(implementation, func(t *testing.T) {
			t.Parallel()

			// Git 2.32 fixed unlink_entry following leading symlinks
			// when removing entries (upstream commit fab78a0c3d).
			if implementation == "git" && !gitAtLeast(t, 2, 32, 0) {
				t.Skip("Git 2.32 or newer is required for symlink-safe removal")
			}

			gitRun := func(dir string, args ...string) string {
				t.Helper()
				out, err := gitenv.CommandContext(t.Context(), "git",
					append([]string{"-C", dir}, args...)...).CombinedOutput()
				require.NoError(t, err, "git %q: %s", args, out)
				return strings.TrimSpace(string(out))
			}

			root := t.TempDir()
			repo, outside := filepath.Join(root, "repo"), filepath.Join(root, "outside")
			require.NoError(t, os.Mkdir(repo, 0o755))
			require.NoError(t, os.Mkdir(outside, 0o755))
			require.NoError(t, os.WriteFile(
				filepath.Join(outside, "file.txt"), []byte("outside\n"), 0o644,
			))

			gitRun(repo, "init", "-q")
			require.NoError(t, os.WriteFile(
				filepath.Join(repo, "safe.txt"), []byte("keep\n"), 0o644,
			))
			gitRun(repo, "add", ".")
			gitRun(repo, "commit", "-qm", "base")
			base := plumbing.NewHash(gitRun(repo, "rev-parse", "HEAD"))

			require.NoError(t, os.Mkdir(filepath.Join(repo, "dir"), 0o755))
			require.NoError(t, os.WriteFile(
				filepath.Join(repo, "dir", "file.txt"), []byte("tracked\n"), 0o644,
			))
			gitRun(repo, "add", ".")
			gitRun(repo, "commit", "-qm", "adds dir")

			// Replace the tracked directory with a symlink out of the tree,
			// so removing dir/file.txt would have to follow it.
			require.NoError(t, os.RemoveAll(filepath.Join(repo, "dir")))
			if err := os.Symlink(outside, filepath.Join(repo, "dir")); err != nil {
				if isSymlinkWindowsNonAdmin(err) {
					t.Skipf("symlink creation requires elevated privileges: %v", err)
				}
				require.NoError(t, err)
			}

			if implementation == "git" {
				gitRun(repo, "reset", "--hard", base.String())
			} else {
				r, err := PlainOpen(repo)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, r.Close()) })
				w, err := r.Worktree()
				require.NoError(t, err)
				require.NoError(t, w.Reset(&ResetOptions{Mode: HardReset, Commit: base}))
			}

			require.Equal(t, base.String(), gitRun(repo, "rev-parse", "HEAD"))

			fi, err := os.Lstat(filepath.Join(repo, "dir"))
			require.NoError(t, err)
			require.NotZero(t, fi.Mode()&os.ModeSymlink, "the symlink was replaced")
			target, err := os.Readlink(filepath.Join(repo, "dir"))
			require.NoError(t, err)
			require.Equal(t, outside, target)
			require.Equal(t, "safe.txt", gitRun(repo, "ls-files"))

			entries, err := os.ReadDir(outside)
			require.NoError(t, err)
			require.Len(t, entries, 1, "the symlink was followed")
			require.Equal(t, "file.txt", entries[0].Name())
			content, err := os.ReadFile(filepath.Join(outside, "file.txt"))
			require.NoError(t, err)
			require.Equal(t, "outside\n", string(content))
		})
	}
}

func (s *WorktreeSuite) TestStatusAfterCheckout() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.True(status.IsClean())
}

func (s *WorktreeSuite) TestStatusAfterSparseCheckout() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{
		SparseCheckoutDirectories: []string{"php"},
		Force:                     true,
	})
	s.Require().NoError(err)

	status, err := w.Status()
	s.Require().NoError(err)
	s.True(status.IsClean(), status)
}

func (s *WorktreeSuite) TestStatusModified() {
	fs := s.TemporalFilesystem()

	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	f, err := fs.Create(".gitignore")
	s.NoError(err)
	_, err = f.Write([]byte("foo"))
	s.NoError(err)
	err = f.Close()
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.False(status.IsClean())
	s.Equal(Modified, status.File(".gitignore").Worktree)
}

func (s *WorktreeSuite) TestStatusIgnored() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	w.Checkout(&CheckoutOptions{})

	fs.MkdirAll("another", os.ModePerm)
	f, _ := fs.Create("another/file")
	f.Close()
	fs.MkdirAll("vendor/github.com", os.ModePerm)
	f, _ = fs.Create("vendor/github.com/file")
	f.Close()
	fs.MkdirAll("vendor/gopkg.in", os.ModePerm)
	f, _ = fs.Create("vendor/gopkg.in/file")
	f.Close()

	status, _ := w.Status()
	s.Len(status, 3)
	_, ok := status["another/file"]
	s.True(ok)
	_, ok = status["vendor/github.com/file"]
	s.True(ok)
	_, ok = status["vendor/gopkg.in/file"]
	s.True(ok)

	f, _ = fs.Create(".gitignore")
	f.Write([]byte("vendor/g*/"))
	f.Close()
	f, _ = fs.Create("vendor/.gitignore")
	f.Write([]byte("!github.com/\n"))
	f.Close()

	status, _ = w.Status()
	s.Len(status, 4)
	_, ok = status[".gitignore"]
	s.True(ok)
	_, ok = status["another/file"]
	s.True(ok)
	_, ok = status["vendor/.gitignore"]
	s.True(ok)
	_, ok = status["vendor/github.com/file"]
	s.True(ok)
}

func (s *WorktreeSuite) TestStatusUntracked() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	f, err := w.filesystem.Create("foo")
	s.NoError(err)
	s.Nil(f.Close())

	status, err := w.Status()
	s.NoError(err)
	s.Equal(Untracked, status.File("foo").Staging)
	s.Equal(Untracked, status.File("foo").Worktree)
}

func (s *WorktreeSuite) TestStatusDeleted() {
	fs := s.TemporalFilesystem()

	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	err = fs.Remove(".gitignore")
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.False(status.IsClean())
	s.Equal(Deleted, status.File(".gitignore").Worktree)
}

func (s *WorktreeSuite) TestStatusFileMode() {
	runTest := func(t *testing.T, fileMode bool) string {
		fs := memfs.New()
		r, err := Init(memory.NewStorage(), WithWorkTree(fs))
		defer func() { _ = r.Close() }()
		require.NoError(t, err)

		w, err := r.Worktree()
		require.NoError(t, err)

		cfg, err := r.Config()
		require.NoError(t, err)

		cfg.Core.FileMode = fileMode
		err = r.SetConfig(cfg)
		require.NoError(t, err)

		err = util.WriteFile(fs, "run.bash", []byte("#!/bin/bash\n"), 0o0755)
		require.NoError(t, err)

		_, err = w.Add("run.bash")
		require.NoError(t, err)

		_, err = w.Commit("Add an executable", defaultTestCommitOptions())
		require.NoError(t, err)

		err = util.RemoveAll(fs, "run.bash")
		require.NoError(t, err)

		err = util.WriteFile(fs, "run.bash", []byte("#!/bin/bash\n"), 0o0644)
		require.NoError(t, err)

		s, err := w.Status()
		require.NoError(t, err)

		return s.String()
	}

	s.Run("filemode=true", func() {
		result := runTest(s.T(), true)
		s.Equal(" M run.bash\n", result)
	})

	s.Run("filemode=false", func() {
		result := runTest(s.T(), false)
		s.Equal("", result)
	})
}

func (s *WorktreeSuite) TestSubmodule() {
	fs, err := fixtures.ByTag("submodule").One().Worktree()
	s.Require().NoError(err)
	gitdir, err := fs.Chroot(GitDirName)
	s.Require().NoError(err)

	r, err := Open(filesystem.NewStorage(gitdir, cache.NewObjectLRUDefault()), fs)
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.Require().NoError(err)

	m, err := w.Submodule("basic")
	s.NoError(err)

	s.Equal("basic", m.Config().Name)
}

func (s *WorktreeSuite) TestSubmodules() {
	r := s.NewRepository(fixtures.ByTag("submodule").One())
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.Require().NoError(err)

	l, err := w.Submodules()
	s.NoError(err)

	s.Len(l, 2)
}

func (s *WorktreeSuite) TestSubmodules_URLResolution() {
	tests := []struct {
		name       string
		originURL  string
		gitmodules string
		expected   map[string]string
	}{
		{
			name:      "HTTPS origin with relative URL",
			originURL: "https://github.com/user/parent-repo.git",
			gitmodules: `[submodule "relative"]
	path = relative
	url = ../relative-repo.git`,
			expected: map[string]string{
				"relative": "https://github.com/user/relative-repo.git",
			},
		},
		{
			name:      "SSH origin with relative URL",
			originURL: "git@github.com:user/parent-repo.git",
			gitmodules: `[submodule "relative"]
	path = relative
	url = ../relative-repo.git`,
			expected: map[string]string{
				"relative": "git@github.com:user/relative-repo.git",
			},
		},
		{
			name:      "HTTPS origin with mixed relative and absolute URLs",
			originURL: "https://github.com/user/parent-repo.git",
			gitmodules: `[submodule "relative"]
	path = relative
	url = ../relative-repo.git
[submodule "absolute"]
	path = absolute
	url = https://github.com/other/absolute-repo.git`,
			expected: map[string]string{
				"relative": "https://github.com/user/relative-repo.git",
				"absolute": "https://github.com/other/absolute-repo.git",
			},
		},
		{
			name:      "file protocol with relative URL",
			originURL: "file:///home/user/parent-repo.git",
			gitmodules: `[submodule "relative"]
	path = relative
	url = ../relative-repo.git`,
			expected: map[string]string{
				"relative": "file:///home/user/relative-repo.git",
			},
		},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			fs := memfs.New()
			r, err := Init(memory.NewStorage(), WithWorkTree(fs))
			defer func() { _ = r.Close() }()
			s.NoError(err)

			_, err = r.CreateRemote(&config.RemoteConfig{
				Name: "origin",
				URLs: []string{tc.originURL},
			})
			s.NoError(err)

			w, err := r.Worktree()
			s.NoError(err)

			err = util.WriteFile(fs, ".gitmodules", []byte(tc.gitmodules), 0o644)
			s.NoError(err)

			submodules, err := w.Submodules()
			s.NoError(err)
			s.Len(submodules, len(tc.expected))

			submoduleMap := make(map[string]*Submodule)
			for _, sub := range submodules {
				submoduleMap[sub.Config().Name] = sub
			}

			for name, expectedURL := range tc.expected {
				sub := submoduleMap[name]
				s.NotNil(sub, "submodule %s should exist", name)
				s.Equal(expectedURL, sub.Config().URL)
			}
		})
	}
}

func TestResolveModuleURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		originURL string
		moduleURL string
		want      string
		wantErr   error
	}{
		{
			originURL: "https://github/user/repo1",
			moduleURL: "../repo2",
			want:      "https://github/user/repo2",
		},
		{
			originURL: "https://github/user/repo1",
			moduleURL: "https://github/user/repo3",
			want:      "https://github/user/repo3",
		},
		{
			originURL: "ssh://git@github.com:22/user/repo1.git",
			moduleURL: "../repo2.git",
			want:      "ssh://git@github.com:22/user/repo2.git",
		},
		{
			originURL: "ssh://git@github.com:22/user/repo1.git",
			moduleURL: "ssh://git@github.com:22/user/repo3.git",
			want:      "ssh://git@github.com:22/user/repo3.git",
		},
		{
			// `2222:` is path, not a port — the SCP-like form has none
			// — so it is joined and written back out as path.
			originURL: "git@github.com:2222:user/repo1.git",
			moduleURL: "../repo2.git",
			want:      "git@github.com:2222:user/repo2.git",
		},
		{
			originURL: "git@github.com:user/repo1.git",
			moduleURL: "../repo2.git",
			want:      "git@github.com:user/repo2.git",
		},
		{
			// A userless origin must not grow an `@`, which would make
			// the rebuilt URL name the host `@github.com`.
			originURL: "github.com:user/repo1.git",
			moduleURL: "../repo2.git",
			want:      "github.com:user/repo2.git",
		},
		{
			// The literal host keeps its brackets, so the rebuilt URL
			// parses back to the same host and path.
			originURL: "git@[fe80::1]:user/repo1.git",
			moduleURL: "../repo2.git",
			want:      "git@[fe80::1]:user/repo2.git",
		},
		{
			originURL: "git@github.com:user/repo1.git",
			moduleURL: "git@github.com:user/repo3.git",
			want:      "git@github.com:user/repo3.git",
		},
		{
			originURL: "file://git/user/repo1.git",
			moduleURL: "../repo2.git",
			want:      "file://git/user/repo2.git",
		},
		{
			originURL: "file://git/user/repo1.git",
			moduleURL: "file://git/user/repo3.git",
			want:      "file://git/user/repo3.git",
		},
		{
			originURL: "/git/user/repo1.git",
			moduleURL: "../repo2.git",
			want:      "/git/user/repo2.git",
		},
		{
			originURL: "/git/user/repo1.git",
			moduleURL: "/git/user/repo3.git",
			want:      "/git/user/repo3.git",
		},
		{
			originURL: "",
			moduleURL: "../repo2/.git",
			want:      "../repo2/.git",
		},
	}
	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			got, err := resolveModuleURL(tc.originURL, tc.moduleURL)
			if tc.wantErr == nil {
				assert.NoError(t, err)
				assert.Equal(t, tc.want, got)
			} else {
				assert.Empty(t, got)
				assert.ErrorIs(t, err, tc.wantErr)
			}
		})
	}
}

func (s *WorktreeSuite) TestAddUntracked() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = util.WriteFile(w.filesystem, "foo", []byte("FOO"), 0o755)
	s.NoError(err)

	hash, err := w.Add("foo")
	s.Equal("d96c7efbfec2814ae0301ad054dc8d9fc416c9b5", hash.String())
	s.NoError(err)

	idx, err = w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 10)

	e, err := idx.Entry("foo")
	s.NoError(err)
	s.Equal(hash, e.Hash)
	s.Equal(filemode.Executable, e.Mode)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 1)

	file := status.File("foo")
	s.Equal(Added, file.Staging)
	s.Equal(Unmodified, file.Worktree)

	obj, err := w.r.Storer.EncodedObject(plumbing.BlobObject, hash)
	s.NoError(err)
	s.NotNil(obj)
	s.Equal(int64(3), obj.Size())
}

func (s *WorktreeSuite) TestAddAbsolutePath() {
	dir := s.T().TempDir()

	r, err := PlainInit(dir, false)
	s.NoError(err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	s.NoError(err)

	err = util.WriteFile(w.filesystem, "foo.txt", []byte("FOO"), 0o644)
	s.NoError(err)

	absPath := filepath.Join(dir, "foo.txt")
	_, err = w.Add(absPath)
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)

	_, err = idx.Entry("foo.txt")
	s.NoError(err)

	_, err = idx.Entry(absPath)
	s.Error(err)

	status, err := w.Status()
	s.NoError(err)

	file := status.File("foo.txt")
	s.Equal(Added, file.Staging)
	s.Equal(Unmodified, file.Worktree)
}

func (s *WorktreeSuite) TestAddCRLF() {
	runTest := func(t *testing.T, autoCRLF string) (result []byte) {
		r := NewRepositoryWithEmptyWorktree(fixtures.Basic().One())
		defer func() { _ = r.Close() }()

		cfg, err := r.Config()
		require.NoError(t, err)
		cfg.Core.AutoCRLF = autoCRLF
		require.NoError(t, r.SetConfig(cfg))

		wt, err := r.Worktree()
		require.NoError(t, err)

		err = util.WriteFile(wt.filesystem, "foo", []byte("FOO\r\n"), 0o755)
		require.NoError(t, err)

		h, err := wt.Add("foo")
		require.NoError(t, err)

		obj, err := r.Storer.EncodedObject(plumbing.BlobObject, h)
		require.NoError(t, err)
		require.NotNil(t, obj)

		reader, err := obj.Reader()
		require.NoError(t, err)
		defer reader.Close()

		content, err := io.ReadAll(reader)
		s.Require().NoError(err)

		return content
	}

	s.Run("autocrlf=true", func() {
		result := runTest(s.T(), "true")
		s.Equal("FOO\n", string(result))
	})

	s.Run("autocrlf=input", func() {
		result := runTest(s.T(), "input")
		s.Equal("FOO\n", string(result))
	})
}

func (s *WorktreeSuite) TestIgnored() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	w.Excludes = make([]gitignore.Pattern, 0)
	w.Excludes = append(w.Excludes, gitignore.ParsePattern("foo", nil))

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = util.WriteFile(w.filesystem, "foo", []byte("FOO"), 0o755)
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 0)

	file := status.File("foo")
	s.Equal(Untracked, file.Staging)
	s.Equal(Untracked, file.Worktree)
}

func (s *WorktreeSuite) TestExcludedNoGitignore() {
	f := fixtures.ByTag("empty").One()
	r := s.NewRepository(f)
	defer func() { _ = r.Close() }()

	fs := memfs.New()
	w := &Worktree{
		r:          r,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	_, err := fs.Open(".gitignore")
	s.ErrorIs(err, os.ErrNotExist)

	w.Excludes = make([]gitignore.Pattern, 0)
	w.Excludes = append(w.Excludes, gitignore.ParsePattern("foo", nil))

	err = util.WriteFile(w.filesystem, "foo", []byte("FOO"), 0o755)
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 0)

	file := status.File("foo")
	s.Equal(Untracked, file.Staging)
	s.Equal(Untracked, file.Worktree)
}

func (s *WorktreeSuite) TestAddModified() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = util.WriteFile(w.filesystem, "LICENSE", []byte("FOO"), 0o644)
	s.NoError(err)

	hash, err := w.Add("LICENSE")
	s.NoError(err)
	s.Equal("d96c7efbfec2814ae0301ad054dc8d9fc416c9b5", hash.String())

	idx, err = w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	e, err := idx.Entry("LICENSE")
	s.NoError(err)
	s.Equal(hash, e.Hash)
	s.Equal(filemode.Regular, e.Mode)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 1)

	file := status.File("LICENSE")
	s.Equal(Modified, file.Staging)
	s.Equal(Unmodified, file.Worktree)
}

func (s *WorktreeSuite) TestAddUnmodified() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	hash, err := w.Add("LICENSE")
	s.Equal("c192bd6a24ea1ab01d78686e417c8bdc7c3d197f", hash.String())
	s.NoError(err)
}

func (s *WorktreeSuite) TestAddRemoved() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = w.filesystem.Remove("LICENSE")
	s.NoError(err)

	hash, err := w.Add("LICENSE")
	s.NoError(err)
	s.Equal("c192bd6a24ea1ab01d78686e417c8bdc7c3d197f", hash.String())

	e, err := idx.Entry("LICENSE")
	s.NoError(err)
	s.Equal(hash, e.Hash)
	s.Equal(filemode.Regular, e.Mode)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 1)

	file := status.File("LICENSE")
	s.Equal(Deleted, file.Staging)
}

func (s *WorktreeSuite) testAddRemovedInDirectory(addPath string, expectedJSONStatus StatusCode) {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = w.filesystem.Remove("go/example.go")
	s.NoError(err)

	err = w.filesystem.Remove("json/short.json")
	s.NoError(err)

	hash, err := w.Add(addPath)
	s.NoError(err)
	s.True(hash.IsZero())

	e, err := idx.Entry("go/example.go")
	s.NoError(err)
	s.Equal(plumbing.NewHash("880cd14280f4b9b6ed3986d6671f907d7cc2a198"), e.Hash)
	s.Equal(filemode.Regular, e.Mode)

	e, err = idx.Entry("json/short.json")
	s.NoError(err)
	s.Equal(plumbing.NewHash("c8f1d8c61f9da76f4cb49fd86322b6e685dba956"), e.Hash)
	s.Equal(filemode.Regular, e.Mode)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 2)

	file := status.File("go/example.go")
	s.Equal(Deleted, file.Staging)

	file = status.File("json/short.json")
	s.Equal(expectedJSONStatus, file.Staging)
}

func (s *WorktreeSuite) TestAddRemovedInDirectory() {
	s.testAddRemovedInDirectory("go", Unmodified)
}

func (s *WorktreeSuite) TestAddRemovedInDirectoryWithTrailingSlash() {
	s.testAddRemovedInDirectory("go/", Unmodified)
}

func (s *WorktreeSuite) TestAddRemovedInDirectoryDot() {
	s.testAddRemovedInDirectory(".", Deleted)
}

func (s *WorktreeSuite) TestAddSymlink() {
	dir := s.T().TempDir()

	r, err := PlainInit(dir, false)
	s.NoError(err)
	defer func() { _ = r.Close() }()
	err = util.WriteFile(r.wt, "foo", []byte("qux"), 0o644)
	s.NoError(err)
	err = r.wt.Symlink("foo", "bar")
	s.NoError(err)

	w, err := r.Worktree()
	s.NoError(err)
	h, err := w.Add("foo")
	s.NoError(err)
	s.NotEqual(plumbing.NewHash("19102815663d23f8b75a47e7a01965dcdc96468c"), h)

	h, err = w.Add("bar")
	s.NoError(err)
	s.Equal(plumbing.NewHash("19102815663d23f8b75a47e7a01965dcdc96468c"), h)

	obj, err := w.r.Storer.EncodedObject(plumbing.BlobObject, h)
	s.NoError(err)
	s.NotNil(obj)
	s.Equal(int64(3), obj.Size())
}

func (s *WorktreeSuite) TestAddDirectory() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = util.WriteFile(w.filesystem, "qux/foo", []byte("FOO"), 0o755)
	s.NoError(err)
	err = util.WriteFile(w.filesystem, "qux/baz/bar", []byte("BAR"), 0o755)
	s.NoError(err)

	h, err := w.Add("qux")
	s.NoError(err)
	s.True(h.IsZero())

	idx, err = w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 11)

	e, err := idx.Entry("qux/foo")
	s.NoError(err)
	s.Equal(filemode.Executable, e.Mode)

	e, err = idx.Entry("qux/baz/bar")
	s.NoError(err)
	s.Equal(filemode.Executable, e.Mode)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 2)

	file := status.File("qux/foo")
	s.Equal(Added, file.Staging)
	s.Equal(Unmodified, file.Worktree)

	file = status.File("qux/baz/bar")
	s.Equal(Added, file.Staging)
	s.Equal(Unmodified, file.Worktree)
}

func (s *WorktreeSuite) TestAddDirectoryErrorNotFound() {
	r, _ := Init(memory.NewStorage(), WithWorkTree(memfs.New()))
	defer func() { _ = r.Close() }()
	w, _ := r.Worktree()

	h, err := w.Add("foo")
	s.NotNil(err)
	s.True(h.IsZero())
}

func (s *WorktreeSuite) TestAddAll() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = util.WriteFile(w.filesystem, "file1", []byte("file1"), 0o644)
	s.NoError(err)

	err = util.WriteFile(w.filesystem, "file2", []byte("file2"), 0o644)
	s.NoError(err)

	err = util.WriteFile(w.filesystem, "file3", []byte("ignore me"), 0o644)
	s.NoError(err)

	w.Excludes = make([]gitignore.Pattern, 0)
	w.Excludes = append(w.Excludes, gitignore.ParsePattern("file3", nil))

	err = w.AddWithOptions(&AddOptions{All: true})
	s.NoError(err)

	idx, err = w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 11)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 2)

	file1 := status.File("file1")
	s.Equal(Added, file1.Staging)
	file2 := status.File("file2")
	s.Equal(Added, file2.Staging)
	file3 := status.File("file3")
	s.Equal(Untracked, file3.Staging)
	s.Equal(Untracked, file3.Worktree)
}

func (s *WorktreeSuite) TestAddGlob() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = util.WriteFile(w.filesystem, "qux/qux", []byte("QUX"), 0o755)
	s.NoError(err)
	err = util.WriteFile(w.filesystem, "qux/baz", []byte("BAZ"), 0o755)
	s.NoError(err)
	err = util.WriteFile(w.filesystem, "qux/bar/baz", []byte("BAZ"), 0o755)
	s.NoError(err)

	err = w.AddWithOptions(&AddOptions{Glob: w.filesystem.Join("qux", "b*")})
	s.NoError(err)

	idx, err = w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 11)

	e, err := idx.Entry("qux/baz")
	s.NoError(err)
	s.Equal(filemode.Executable, e.Mode)

	e, err = idx.Entry("qux/bar/baz")
	s.NoError(err)
	s.Equal(filemode.Executable, e.Mode)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 3)

	file := status.File("qux/qux")
	s.Equal(Untracked, file.Staging)
	s.Equal(Untracked, file.Worktree)

	file = status.File("qux/baz")
	s.Equal(Added, file.Staging)
	s.Equal(Unmodified, file.Worktree)

	file = status.File("qux/bar/baz")
	s.Equal(Added, file.Staging)
	s.Equal(Unmodified, file.Worktree)
}

func (s *WorktreeSuite) TestAddFilenameStartingWithDot() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = util.WriteFile(w.filesystem, "qux", []byte("QUX"), 0o755)
	s.NoError(err)
	err = util.WriteFile(w.filesystem, "baz", []byte("BAZ"), 0o755)
	s.NoError(err)
	err = util.WriteFile(w.filesystem, "foo/bar/baz", []byte("BAZ"), 0o755)
	s.NoError(err)

	_, err = w.Add("./qux")
	s.NoError(err)

	_, err = w.Add("./baz")
	s.NoError(err)

	_, err = w.Add("foo/bar/../bar/./baz")
	s.NoError(err)

	idx, err = w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 12)

	e, err := idx.Entry("qux")
	s.NoError(err)
	s.Equal(filemode.Executable, e.Mode)

	e, err = idx.Entry("baz")
	s.NoError(err)
	s.Equal(filemode.Executable, e.Mode)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 3)

	file := status.File("qux")
	s.Equal(Added, file.Staging)
	s.Equal(Unmodified, file.Worktree)

	file = status.File("baz")
	s.Equal(Added, file.Staging)
	s.Equal(Unmodified, file.Worktree)

	file = status.File("foo/bar/baz")
	s.Equal(Added, file.Staging)
	s.Equal(Unmodified, file.Worktree)
}

func (s *WorktreeSuite) TestAddGlobErrorNoMatches() {
	r, _ := Init(memory.NewStorage(), WithWorkTree(memfs.New()))
	defer func() { _ = r.Close() }()
	w, _ := r.Worktree()

	err := w.AddGlob("foo")
	s.ErrorIs(err, ErrGlobNoMatches)
}

func (s *WorktreeSuite) testAddSkipStatus(filePath string, expectedEntries int, expectedStaging StatusCode) {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = util.WriteFile(w.filesystem, filePath, []byte("file1"), 0o644)
	s.NoError(err)

	err = w.AddWithOptions(&AddOptions{Path: filePath, SkipStatus: true})
	s.NoError(err)

	idx, err = w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, expectedEntries)

	e, err := idx.Entry(filePath)
	s.NoError(err)
	s.Equal(filemode.Regular, e.Mode)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 1)

	file := status.File(filePath)
	s.Equal(expectedStaging, file.Staging)
	s.Equal(Unmodified, file.Worktree)
}

func (s *WorktreeSuite) TestAddSkipStatusAddedPath() {
	s.testAddSkipStatus("file1", 10, Added)
}

func (s *WorktreeSuite) TestAddSkipStatusModifiedPath() {
	s.testAddSkipStatus("LICENSE", 9, Modified)
}

func (s *WorktreeSuite) TestAddSkipStatusNonModifiedPath() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = w.AddWithOptions(&AddOptions{Path: "LICENSE", SkipStatus: true})
	s.NoError(err)

	idx, err = w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	e, err := idx.Entry("LICENSE")
	s.NoError(err)
	s.Equal(filemode.Regular, e.Mode)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 0)

	file := status.File("LICENSE")
	s.Equal(Untracked, file.Staging)
	s.Equal(Untracked, file.Worktree)
}

func (s *WorktreeSuite) TestAddSkipStatusWithIgnoredPath() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	idx, err := w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 9)

	err = util.WriteFile(fs, ".gitignore", []byte("fileToIgnore\n"), 0o755)
	s.NoError(err)
	_, err = w.Add(".gitignore")
	s.NoError(err)
	_, err = w.Commit("Added .gitignore", defaultTestCommitOptions())
	s.NoError(err)

	err = util.WriteFile(fs, "fileToIgnore", []byte("file to ignore"), 0o644)
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 0)

	file := status.File("fileToIgnore")
	s.Equal(Untracked, file.Staging)
	s.Equal(Untracked, file.Worktree)

	err = w.AddWithOptions(&AddOptions{Path: "fileToIgnore", SkipStatus: true})
	s.NoError(err)

	idx, err = w.r.Storer.Index()
	s.NoError(err)
	s.Len(idx.Entries, 10)

	e, err := idx.Entry("fileToIgnore")
	s.NoError(err)
	s.Equal(filemode.Regular, e.Mode)

	status, err = w.Status()
	s.NoError(err)
	s.Len(status, 1)

	file = status.File("fileToIgnore")
	s.Equal(Added, file.Staging)
	s.Equal(Unmodified, file.Worktree)
}

func (s *WorktreeSuite) TestRemove() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	hash, err := w.Remove("LICENSE")
	s.Equal("c192bd6a24ea1ab01d78686e417c8bdc7c3d197f", hash.String())
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 1)
	s.Equal(Deleted, status.File("LICENSE").Staging)
}

func (s *WorktreeSuite) TestRemoveNotExistentEntry() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	hash, err := w.Remove("not-exists")
	s.True(hash.IsZero())
	s.NotNil(err)
}

func (s *WorktreeSuite) TestRemoveDirectory() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	hash, err := w.Remove("json")
	s.True(hash.IsZero())
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 2)
	s.Equal(Deleted, status.File("json/long.json").Staging)
	s.Equal(Deleted, status.File("json/short.json").Staging)

	_, err = w.filesystem.Stat("json")
	s.True(os.IsNotExist(err))
}

func (s *WorktreeSuite) TestRemoveDirectoryUntracked() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	err = util.WriteFile(w.filesystem, "json/foo", []byte("FOO"), 0o755)
	s.NoError(err)

	hash, err := w.Remove("json")
	s.True(hash.IsZero())
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 3)
	s.Equal(Deleted, status.File("json/long.json").Staging)
	s.Equal(Deleted, status.File("json/short.json").Staging)
	s.Equal(Untracked, status.File("json/foo").Staging)

	_, err = w.filesystem.Stat("json")
	s.NoError(err)
}

func (s *WorktreeSuite) TestRemoveDeletedFromWorktree() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	err = fs.Remove("LICENSE")
	s.NoError(err)

	hash, err := w.Remove("LICENSE")
	s.Equal("c192bd6a24ea1ab01d78686e417c8bdc7c3d197f", hash.String())
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 1)
	s.Equal(Deleted, status.File("LICENSE").Staging)
}

func (s *WorktreeSuite) TestRemoveGlob() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	err = w.RemoveGlob(w.filesystem.Join("json", "l*"))
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 1)
	s.Equal(Deleted, status.File("json/long.json").Staging)
}

func (s *WorktreeSuite) TestRemoveGlobDirectory() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	err = w.RemoveGlob("js*")
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 2)
	s.Equal(Deleted, status.File("json/short.json").Staging)
	s.Equal(Deleted, status.File("json/long.json").Staging)

	_, err = w.filesystem.Stat("json")
	s.True(os.IsNotExist(err))
}

func (s *WorktreeSuite) TestRemoveGlobDirectoryDeleted() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	err = fs.Remove("json/short.json")
	s.NoError(err)

	err = util.WriteFile(w.filesystem, "json/foo", []byte("FOO"), 0o755)
	s.NoError(err)

	err = w.RemoveGlob("js*")
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 3)
	s.Equal(Deleted, status.File("json/short.json").Staging)
	s.Equal(Deleted, status.File("json/long.json").Staging)
}

func (s *WorktreeSuite) TestRemoveGlobRootFile() {
	fs := memfs.New()
	r, err := Init(memory.NewStorage(), WithWorkTree(fs))
	s.NoError(err)

	err = util.WriteFile(fs, "README", []byte("hello"), 0o644)
	s.NoError(err)

	w, err := r.Worktree()
	s.NoError(err)

	_, err = w.Add("README")
	s.NoError(err)

	err = w.RemoveGlob("*")
	s.NoError(err)

	_, err = fs.Stat("README")
	s.True(os.IsNotExist(err))
}

func (s *WorktreeSuite) TestMove() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	hash, err := w.Move("LICENSE", "foo")
	s.Equal("c192bd6a24ea1ab01d78686e417c8bdc7c3d197f", hash.String())
	s.NoError(err)

	status, err := w.Status()
	s.NoError(err)
	s.Len(status, 2)
	s.Equal(Deleted, status.File("LICENSE").Staging)
	s.Equal(Added, status.File("foo").Staging)
}

func (s *WorktreeSuite) TestMoveNotExistentEntry() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	hash, err := w.Move("not-exists", "foo")
	s.True(hash.IsZero())
	s.NotNil(err)
}

func (s *WorktreeSuite) TestMoveToExistent() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{Force: true})
	s.NoError(err)

	hash, err := w.Move(".gitignore", "LICENSE")
	s.True(hash.IsZero())
	s.ErrorIs(err, ErrDestinationExists)
}

func (s *WorktreeSuite) TestClean() {
	fs, err := fixtures.ByTag("dirty").One().Worktree(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(err)

	// Open the repo.
	fs, err = fs.Chroot("repo")
	s.NoError(err)
	r, err := PlainOpen(fs.Root())
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	wt, err := r.Worktree()
	s.NoError(err)

	// Status before cleaning.
	status, err := wt.Status()
	s.NoError(err)
	s.Len(status, 2)

	err = wt.Clean(&CleanOptions{})
	s.NoError(err)

	// Status after cleaning.
	status, err = wt.Status()
	s.NoError(err)

	s.Len(status, 1)

	fi, err := fs.Lstat("pkgA")
	s.NoError(err)
	s.True(fi.IsDir())

	// Clean with Dir: true.
	err = wt.Clean(&CleanOptions{Dir: true})
	s.NoError(err)

	status, err = wt.Status()
	s.NoError(err)

	s.Len(status, 0)

	// An empty dir should be deleted, as well.
	_, err = fs.Lstat("pkgA")
	s.ErrorIs(err, os.ErrNotExist)
}

func (s *WorktreeSuite) TestCleanBare() {
	storer := memory.NewStorage()

	r, err := Init(storer)
	s.NoError(err)
	s.NotNil(r)

	wtfs := memfs.New()

	err = wtfs.MkdirAll("worktree", os.ModePerm)
	s.NoError(err)

	wtfs, err = wtfs.Chroot("worktree")
	s.NoError(err)

	_ = r.Close()
	r, err = Open(storer, wtfs)
	s.NoError(err)
	defer func() { _ = r.Close() }()

	wt, err := r.Worktree()
	s.NoError(err)

	_, err = wt.filesystem.Lstat(".")
	s.NoError(err)

	// Clean with Dir: true.
	err = wt.Clean(&CleanOptions{Dir: true})
	s.NoError(err)

	// Root worktree directory must remain after cleaning
	_, err = wt.filesystem.Lstat(".")
	s.NoError(err)
}

func TestAlternatesRepo(t *testing.T) {
	t.Parallel()
	fs, err := fixtures.ByTag("alternates").One().Worktree()
	require.NoError(t, err)

	// Open 1st repo.
	rep1fs, err := fs.Chroot("rep1")
	assert.NoError(t, err)
	d, _ := rep1fs.Chroot(GitDirName)
	rep1, err := Open(filesystem.NewStorage(d, cache.NewObjectLRUDefault()), nil)
	require.NoError(t, err)
	defer func() { _ = rep1.Close() }()

	// Open 2nd repo.
	rep2fs, err := fs.Chroot("rep2")
	assert.NoError(t, err)
	d, _ = rep2fs.Chroot(GitDirName)
	storer := filesystem.NewStorageWithOptions(d,
		cache.NewObjectLRUDefault(), filesystem.Options{
			AlternatesFS: fs,
		})
	rep2, err := Open(storer, rep2fs)
	require.NoError(t, err)
	defer func() { _ = rep2.Close() }()

	// Get the HEAD commit from the main repo.
	h, err := rep1.Head()
	assert.NoError(t, err)
	commit1, err := rep1.CommitObject(h.Hash())
	assert.NoError(t, err)

	// Get the HEAD commit from the shared repo.
	h, err = rep2.Head()
	assert.NoError(t, err)
	commit2, err := rep2.CommitObject(h.Hash())
	assert.NoError(t, err)

	assert.Equal(t, commit1.String(), commit2.String())
}

func (s *WorktreeSuite) TestGrep() {
	cases := []struct {
		name           string
		options        GrepOptions
		wantResult     []GrepResult
		dontWantResult []GrepResult
		wantError      error
	}{
		{
			name: "basic word match",
			options: GrepOptions{
				Patterns: []*regexp.Regexp{regexp.MustCompile("import")},
			},
			wantResult: []GrepResult{
				{
					FileName:   "go/example.go",
					LineNumber: 3,
					Content:    "import (",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
				{
					FileName:   "vendor/foo.go",
					LineNumber: 3,
					Content:    "import \"fmt\"",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
			},
		}, {
			name: "case insensitive match",
			options: GrepOptions{
				Patterns: []*regexp.Regexp{regexp.MustCompile(`(?i)IMport`)},
			},
			wantResult: []GrepResult{
				{
					FileName:   "go/example.go",
					LineNumber: 3,
					Content:    "import (",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
				{
					FileName:   "vendor/foo.go",
					LineNumber: 3,
					Content:    "import \"fmt\"",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
			},
		}, {
			name: "invert match",
			options: GrepOptions{
				Patterns:    []*regexp.Regexp{regexp.MustCompile("import")},
				InvertMatch: true,
			},
			dontWantResult: []GrepResult{
				{
					FileName:   "go/example.go",
					LineNumber: 3,
					Content:    "import (",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
				{
					FileName:   "vendor/foo.go",
					LineNumber: 3,
					Content:    "import \"fmt\"",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
			},
		}, {
			name: "match at a given commit hash",
			options: GrepOptions{
				Patterns:   []*regexp.Regexp{regexp.MustCompile("The MIT License")},
				CommitHash: plumbing.NewHash("b029517f6300c2da0f4b651b8642506cd6aaf45d"),
			},
			wantResult: []GrepResult{
				{
					FileName:   "LICENSE",
					LineNumber: 1,
					Content:    "The MIT License (MIT)",
					TreeName:   "b029517f6300c2da0f4b651b8642506cd6aaf45d",
				},
			},
			dontWantResult: []GrepResult{
				{
					FileName:   "go/example.go",
					LineNumber: 3,
					Content:    "import (",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
			},
		}, {
			name: "match for a given pathspec",
			options: GrepOptions{
				Patterns:  []*regexp.Regexp{regexp.MustCompile("import")},
				PathSpecs: []*regexp.Regexp{regexp.MustCompile("go/")},
			},
			wantResult: []GrepResult{
				{
					FileName:   "go/example.go",
					LineNumber: 3,
					Content:    "import (",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
			},
			dontWantResult: []GrepResult{
				{
					FileName:   "vendor/foo.go",
					LineNumber: 3,
					Content:    "import \"fmt\"",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
			},
		}, {
			name: "match at a given reference name",
			options: GrepOptions{
				Patterns:      []*regexp.Regexp{regexp.MustCompile("import")},
				ReferenceName: "refs/heads/master",
			},
			wantResult: []GrepResult{
				{
					FileName:   "go/example.go",
					LineNumber: 3,
					Content:    "import (",
					TreeName:   "refs/heads/master",
				},
			},
		}, {
			name: "ambiguous options",
			options: GrepOptions{
				Patterns:      []*regexp.Regexp{regexp.MustCompile("import")},
				CommitHash:    plumbing.NewHash("2d55a722f3c3ecc36da919dfd8b6de38352f3507"),
				ReferenceName: "somereferencename",
			},
			wantError: ErrHashOrReference,
		}, {
			name: "multiple patterns",
			options: GrepOptions{
				Patterns: []*regexp.Regexp{
					regexp.MustCompile("import"),
					regexp.MustCompile("License"),
				},
			},
			wantResult: []GrepResult{
				{
					FileName:   "go/example.go",
					LineNumber: 3,
					Content:    "import (",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
				{
					FileName:   "vendor/foo.go",
					LineNumber: 3,
					Content:    "import \"fmt\"",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
				{
					FileName:   "LICENSE",
					LineNumber: 1,
					Content:    "The MIT License (MIT)",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
			},
		}, {
			name: "multiple pathspecs",
			options: GrepOptions{
				Patterns: []*regexp.Regexp{regexp.MustCompile("import")},
				PathSpecs: []*regexp.Regexp{
					regexp.MustCompile("go/"),
					regexp.MustCompile("vendor/"),
				},
			},
			wantResult: []GrepResult{
				{
					FileName:   "go/example.go",
					LineNumber: 3,
					Content:    "import (",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
				{
					FileName:   "vendor/foo.go",
					LineNumber: 3,
					Content:    "import \"fmt\"",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
			},
		},
	}

	url := s.GetLocalRepositoryURL(fixtures.Basic().ByTag("worktree").One())

	server, err := Clone(memory.NewStorage(), memfs.New(), &CloneOptions{URL: url})
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	w, err := server.Worktree()
	s.Require().NoError(err)

	for _, tc := range cases {
		gr, err := w.Grep(&tc.options)
		if tc.wantError != nil {
			s.ErrorIs(err, tc.wantError)
		} else {
			s.NoError(err)
		}

		// Iterate through the results and check if the wanted result is present
		// in the got result.
		for _, wantResult := range tc.wantResult {
			if !slices.Contains(gr, wantResult) {
				s.T().Errorf("unexpected grep results for %q, expected result to contain: %v", tc.name, wantResult)
			}
		}

		// Iterate through the results and check if the not wanted result is
		// present in the got result.
		for _, dontWantResult := range tc.dontWantResult {
			if slices.Contains(gr, dontWantResult) {
				s.T().Errorf("unexpected grep results for %q, expected result to NOT contain: %v", tc.name, dontWantResult)
			}
		}
	}
}

func (s *WorktreeSuite) TestGrepBare() {
	cases := []struct {
		name           string
		options        GrepOptions
		wantResult     []GrepResult
		dontWantResult []GrepResult
		wantError      error
	}{
		{
			name: "basic word match",
			options: GrepOptions{
				Patterns:   []*regexp.Regexp{regexp.MustCompile("import")},
				CommitHash: plumbing.ZeroHash,
			},
			wantResult: []GrepResult{
				{
					FileName:   "go/example.go",
					LineNumber: 3,
					Content:    "import (",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
				{
					FileName:   "vendor/foo.go",
					LineNumber: 3,
					Content:    "import \"fmt\"",
					TreeName:   "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
				},
			},
		},
	}

	url := s.GetLocalRepositoryURL(fixtures.Basic().ByTag("worktree").One())

	r, err := Clone(memory.NewStorage(), nil, &CloneOptions{URL: url, Bare: true})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	for _, tc := range cases {
		gr, err := r.Grep(&tc.options)
		if tc.wantError != nil {
			s.ErrorIs(err, tc.wantError)
		} else {
			s.NoError(err)
		}

		// Iterate through the results and check if the wanted result is present
		// in the got result.
		for _, wantResult := range tc.wantResult {
			if !slices.Contains(gr, wantResult) {
				s.T().Errorf("unexpected grep results for %q, expected result to contain: %v", tc.name, wantResult)
			}
		}

		// Iterate through the results and check if the not wanted result is
		// present in the got result.
		for _, dontWantResult := range tc.dontWantResult {
			if slices.Contains(gr, dontWantResult) {
				s.T().Errorf("unexpected grep results for %q, expected result to NOT contain: %v", tc.name, dontWantResult)
			}
		}
	}
}

func (s *WorktreeSuite) TestResetLingeringDirectories() {
	dir := s.T().TempDir()

	commitOpts := &CommitOptions{Author: &object.Signature{
		Name:  "foo",
		Email: "foo@foo.foo",
		When:  time.Now(),
	}}

	repo, err := PlainInit(dir, false)
	s.NoError(err)
	defer func() { _ = repo.Close() }()

	w, err := repo.Worktree()
	s.NoError(err)

	os.WriteFile(filepath.Join(dir, "README"), []byte("placeholder"), 0o644)

	_, err = w.Add(".")
	s.NoError(err)

	initialHash, err := w.Commit("Initial commit", commitOpts)
	s.NoError(err)

	os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755)
	os.WriteFile(filepath.Join(dir, "a", "b", "1"), []byte("1"), 0o644)

	_, err = w.Add(".")
	s.NoError(err)

	_, err = w.Commit("Add file in nested sub-directories", commitOpts)
	s.NoError(err)

	// reset to initial commit, which should remove a/b/1, a/b, and a
	err = w.Reset(&ResetOptions{
		Commit: initialHash,
		Mode:   HardReset,
	})
	s.NoError(err)

	_, err = os.Stat(filepath.Join(dir, "a", "b", "1"))
	s.True(errors.Is(err, os.ErrNotExist))

	_, err = os.Stat(filepath.Join(dir, "a", "b"))
	s.True(errors.Is(err, os.ErrNotExist))

	_, err = os.Stat(filepath.Join(dir, "a"))
	s.True(errors.Is(err, os.ErrNotExist))
}

func (s *WorktreeSuite) TestAddAndCommit() {
	expectedFiles := 2

	dir := s.T().TempDir()

	repo, err := PlainInit(dir, false)
	s.NoError(err)
	defer func() { _ = repo.Close() }()

	w, err := repo.Worktree()
	s.NoError(err)

	os.WriteFile(filepath.Join(dir, "foo"), []byte("bar"), 0o644)
	os.WriteFile(filepath.Join(dir, "bar"), []byte("foo"), 0o644)

	_, err = w.Add(".")
	s.NoError(err)

	_, err = w.Commit("Test Add And Commit", &CommitOptions{Author: &object.Signature{
		Name:  "foo",
		Email: "foo@foo.foo",
		When:  time.Now(),
	}})
	s.NoError(err)

	iter, err := w.r.Log(&LogOptions{})
	s.NoError(err)

	filesFound := 0
	err = iter.ForEach(func(c *object.Commit) error {
		files, err := c.Files()
		if err != nil {
			return err
		}

		err = files.ForEach(func(*object.File) error {
			filesFound++
			return nil
		})
		return err
	})
	s.NoError(err)
	s.Equal(expectedFiles, filesFound)
}

func (s *WorktreeSuite) TestAddAndCommitEmpty() {
	dir := s.T().TempDir()

	repo, err := PlainInit(dir, false)
	s.NoError(err)
	defer func() { _ = repo.Close() }()

	w, err := repo.Worktree()
	s.NoError(err)

	_, err = w.Add(".")
	s.NoError(err)

	_, err = w.Commit("Test Add And Commit", &CommitOptions{Author: &object.Signature{
		Name:  "foo",
		Email: "foo@foo.foo",
		When:  time.Now(),
	}})
	s.ErrorIs(err, ErrEmptyCommit)
}

func (s *WorktreeSuite) TestLinkedWorktree() {
	fs, err := fixtures.ByTag("linked-worktree").One().Worktree(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(err)

	// Open main repo.
	{
		fs, err := fs.Chroot("main")
		s.Require().NoError(err)
		repo, err := PlainOpenWithOptions(fs.Root(), nil)
		s.Require().NoError(err)
		defer func() { _ = repo.Close() }()

		wt, err := repo.Worktree()
		s.NoError(err)

		status, err := wt.Status()
		s.NoError(err)
		s.Len(status, 2) // 2 files

		head, err := repo.Head()
		s.NoError(err)
		s.Equal("refs/heads/master", string(head.Name()))
	}

	// Open linked-worktree #1.
	{
		fs, err := fs.Chroot("linked-worktree-1")
		s.Require().NoError(err)
		repo, err := PlainOpenWithOptions(fs.Root(), nil)
		s.Require().NoError(err)
		defer func() { _ = repo.Close() }()

		wt, err := repo.Worktree()
		s.NoError(err)

		status, err := wt.Status()
		s.NoError(err)
		s.Len(status, 3) // 3 files

		_, ok := status["linked-worktree-1-unique-file.txt"]
		s.True(ok)

		head, err := repo.Head()
		s.NoError(err)
		s.Equal("refs/heads/linked-worktree-1", string(head.Name()))
	}

	// Open linked-worktree #2.
	{
		fs, err := fs.Chroot("linked-worktree-2")
		s.Require().NoError(err)
		repo, err := PlainOpenWithOptions(fs.Root(), nil)
		s.Require().NoError(err)
		defer func() { _ = repo.Close() }()

		wt, err := repo.Worktree()
		s.NoError(err)

		status, err := wt.Status()
		s.NoError(err)
		s.Len(status, 3) // 3 files

		_, ok := status["linked-worktree-2-unique-file.txt"]
		s.True(ok)

		head, err := repo.Head()
		s.NoError(err)
		s.Equal("refs/heads/branch-with-different-name", string(head.Name()))
	}

	// Open linked-worktree #2.
	{
		fs, err := fs.Chroot("linked-worktree-invalid-commondir")
		s.Require().NoError(err)
		_, err = PlainOpenWithOptions(fs.Root(), nil)
		s.ErrorIs(err, ErrRepositoryIncomplete)
	}
}

func TestTreeContainsDirs(t *testing.T) {
	t.Parallel()
	buildTree := func() *object.Tree {
		tree := &object.Tree{
			Entries: []object.TreeEntry{
				{Name: "foo", Mode: filemode.Dir},
				{Name: "bar", Mode: filemode.Dir},
				{Name: "baz", Mode: filemode.Dir},
				{Name: "this-is-regular", Mode: filemode.Regular},
			},
		}

		sort.Sort(object.TreeEntrySorter(tree.Entries))
		return tree
	}

	tests := []struct {
		name     string
		dirs     []string
		expected bool
	}{
		{
			name:     "example",
			dirs:     []string{"foo", "baz"},
			expected: true,
		},
		{
			name:     "empty directories",
			dirs:     []string{},
			expected: false,
		},
		{
			name:     "non existent directory",
			dirs:     []string{"foobarbaz"},
			expected: false,
		},
		{
			name:     "exists but is not directory",
			dirs:     []string{"this-is-regular"},
			expected: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.expected, treeContainsDirs(buildTree(), test.dirs))
		})
	}
}

var statusCodeNames = map[StatusCode]string{
	Unmodified:         "Unmodified",
	Untracked:          "Untracked",
	Modified:           "Modified",
	Added:              "Added",
	Deleted:            "Deleted",
	Renamed:            "Renamed",
	Copied:             "Copied",
	UpdatedButUnmerged: "UpdatedButUnmerged",
}

func setupForRestore(s *WorktreeSuite) (fs billy.Filesystem, w *Worktree, names []string) {
	fs = memfs.New()
	w = &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	err := w.Checkout(&CheckoutOptions{})
	s.NoError(err)

	names = []string{"foo", "CHANGELOG", "LICENSE", "binary.jpg"}
	verifyStatus(s, "Checkout", w, names, []FileStatus{
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Untracked, Staging: Untracked},
	})

	// Touch of bunch of files including create a new file and delete an existing file
	for _, name := range names {
		err = util.WriteFile(fs, name, []byte("Foo Bar"), 0o755)
		s.NoError(err)
	}
	err = util.RemoveAll(fs, names[3])
	s.NoError(err)

	// Confirm the status after doing the edits without staging anything
	verifyStatus(s, "Edits", w, names, []FileStatus{
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Modified, Staging: Unmodified},
		{Worktree: Modified, Staging: Unmodified},
		{Worktree: Deleted, Staging: Unmodified},
	})

	// Stage all files and verify the updated status
	for _, name := range names {
		_, err = w.Add(name)
		s.NoError(err)
	}
	verifyStatus(s, "Staged", w, names, []FileStatus{
		{Worktree: Unmodified, Staging: Added},
		{Worktree: Unmodified, Staging: Modified},
		{Worktree: Unmodified, Staging: Modified},
		{Worktree: Unmodified, Staging: Deleted},
	})

	// Add secondary changes to a file to make sure we only restore the staged file
	err = util.WriteFile(fs, names[1], []byte("Foo Bar:11"), 0o755)
	s.NoError(err)
	err = util.WriteFile(fs, names[2], []byte("Foo Bar:22"), 0o755)
	s.NoError(err)

	verifyStatus(s, "Secondary Edits", w, names, []FileStatus{
		{Worktree: Unmodified, Staging: Added},
		{Worktree: Modified, Staging: Modified},
		{Worktree: Modified, Staging: Modified},
		{Worktree: Unmodified, Staging: Deleted},
	})

	return fs, w, names
}

func verifyStatus(s *WorktreeSuite, marker string, w *Worktree, files []string, statuses []FileStatus) {
	s.Len(statuses, len(files))

	status, err := w.Status()
	s.NoError(err)

	for i, file := range files {
		current := status.File(file)
		expected := statuses[i]
		s.Equal(expected.Worktree, current.Worktree, fmt.Sprintf("%s - [%d] : %s Worktree %s != %s", marker, i, file, statusCodeNames[current.Worktree], statusCodeNames[expected.Worktree]))
		s.Equal(expected.Staging, current.Staging, fmt.Sprintf("%s - [%d] : %s Staging %s != %s", marker, i, file, statusCodeNames[current.Staging], statusCodeNames[expected.Staging]))
	}
}

func (s *WorktreeSuite) TestRestoreStaged() {
	fs, w, names := setupForRestore(s)

	// Attempt without files should throw an error like the git restore --staged
	opts := RestoreOptions{Staged: true}
	err := w.Restore(&opts)
	s.ErrorIs(err, ErrNoRestorePaths)

	// Restore Staged files in 2 groups and confirm status
	opts.Files = []string{names[0], "./" + names[1]}
	err = w.Restore(&opts)
	s.NoError(err)
	verifyStatus(s, "Restored First", w, names, []FileStatus{
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Modified, Staging: Unmodified},
		{Worktree: Modified, Staging: Modified},
		{Worktree: Unmodified, Staging: Deleted},
	})

	// Make sure the restore didn't overwrite our secondary changes
	contents, err := util.ReadFile(fs, names[1])
	s.NoError(err)
	s.Equal("Foo Bar:11", string(contents))

	opts.Files = []string{"./" + names[2], names[3]}
	err = w.Restore(&opts)
	s.NoError(err)
	verifyStatus(s, "Restored Second", w, names, []FileStatus{
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Modified, Staging: Unmodified},
		{Worktree: Modified, Staging: Unmodified},
		{Worktree: Deleted, Staging: Unmodified},
	})

	// Make sure the restore didn't overwrite our secondary changes
	contents, err = util.ReadFile(fs, names[2])
	s.NoError(err)
	s.Equal("Foo Bar:22", string(contents))
}

func (s *WorktreeSuite) TestRestoreWorktree() {
	_, w, names := setupForRestore(s)

	// Attempt without files should throw an error like the git restore
	opts := RestoreOptions{}
	err := w.Restore(&opts)
	s.ErrorIs(err, ErrNoRestorePaths)

	opts.Files = []string{names[0], names[1]}
	err = w.Restore(&opts)
	s.ErrorIs(err, ErrRestoreWorktreeOnlyNotSupported)
}

func (s *WorktreeSuite) TestRestoreBoth() {
	_, w, names := setupForRestore(s)

	// Attempt without files should throw an error like the git restore --staged --worktree
	opts := RestoreOptions{Staged: true, Worktree: true}
	err := w.Restore(&opts)
	s.ErrorIs(err, ErrNoRestorePaths)

	// Restore Staged files in 2 groups and confirm status
	opts.Files = []string{names[0], names[1]}
	err = w.Restore(&opts)
	s.NoError(err)
	verifyStatus(s, "Restored First", w, names, []FileStatus{
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Modified, Staging: Modified},
		{Worktree: Unmodified, Staging: Deleted},
	})

	opts.Files = []string{names[2], names[3]}
	err = w.Restore(&opts)
	s.NoError(err)
	verifyStatus(s, "Restored Second", w, names, []FileStatus{
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Untracked, Staging: Untracked},
		{Worktree: Untracked, Staging: Untracked},
	})
}

// failingRemoveFS fails Remove of one name while failing is set.
type failingRemoveFS struct {
	billy.Filesystem
	name    string
	failing bool
}

func (f *failingRemoveFS) Remove(name string) error {
	if f.failing && name == f.name {
		return errors.New("injected remove failure")
	}
	return f.Filesystem.Remove(name)
}

// A hard reset that fails to remove a path the target drops leaves the index
// as it was, so a retry finds the path again and removes it. Writing the
// index first would have recorded the target, and the retry would have
// nothing left to delete.
func TestHardResetRetryRemovesWhatAFailedResetCouldNot(t *testing.T) {
	t.Parallel()

	fs := &failingRemoveFS{Filesystem: memfs.New(), name: "b"}
	r, err := Init(memory.NewStorage(), WithWorkTree(fs))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

	require.NoError(t, util.WriteFile(fs, "a", []byte("a"), 0o644))
	_, err = w.Add("a")
	require.NoError(t, err)
	target, err := w.Commit("a", &CommitOptions{Author: sig})
	require.NoError(t, err)

	require.NoError(t, util.WriteFile(fs, "b", []byte("b"), 0o644))
	_, err = w.Add("b")
	require.NoError(t, err)
	_, err = w.Commit("b", &CommitOptions{Author: sig})
	require.NoError(t, err)

	fs.failing = true
	require.Error(t, w.Reset(&ResetOptions{Commit: target, Mode: HardReset}))
	idx, err := r.Storer.Index()
	require.NoError(t, err)
	_, err = idx.Entry("b")
	require.NoError(t, err, "the failed reset already dropped b from the index")

	fs.failing = false
	require.NoError(t, w.Reset(&ResetOptions{Commit: target, Mode: HardReset}))
	_, err = fs.Lstat("b")
	require.ErrorIs(t, err, os.ErrNotExist)
}

// A hard reset removes a staged path the target lacks as a single entry, as
// Git does: a staged gitlink's directory, or a directory that replaced a
// staged file, keeps its contents.
func TestHardResetKeepsContentsOfStagedOnlyDirectories(t *testing.T) {
	t.Parallel()

	fs := memfs.New()
	r, err := Init(memory.NewStorage(), WithWorkTree(fs))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

	require.NoError(t, util.WriteFile(fs, "a", []byte("a"), 0o644))
	_, err = w.Add("a")
	require.NoError(t, err)
	head, err := w.Commit("a", &CommitOptions{Author: sig})
	require.NoError(t, err)

	// Stage a gitlink and a file that HEAD does not have.
	require.NoError(t, util.WriteFile(fs, "f", []byte("f"), 0o644))
	_, err = w.Add("f")
	require.NoError(t, err)
	idx, err := r.Storer.Index()
	require.NoError(t, err)
	idx.Entries = append(idx.Entries, &index.Entry{
		Name: "sub",
		Mode: filemode.Submodule,
		Hash: plumbing.NewHash("1111111111111111111111111111111111111111"),
	})
	require.NoError(t, r.Storer.SetIndex(idx))

	// The gitlink's directory holds a file, and the staged file has been
	// replaced by a directory.
	require.NoError(t, util.WriteFile(fs, "sub/keep.txt", []byte("keep"), 0o644))
	require.NoError(t, fs.Remove("f"))
	require.NoError(t, util.WriteFile(fs, "f/keep.txt", []byte("keep"), 0o644))

	require.NoError(t, w.Reset(&ResetOptions{Commit: head, Mode: HardReset}))
	for _, name := range []string{"sub/keep.txt", "f/keep.txt"} {
		body, err := util.ReadFile(fs, name)
		require.NoError(t, err, name)
		require.Equal(t, "keep", string(body), name)
	}
}

// A hard reset or forced checkout to a commit whose tree names an invalid
// path fails before it changes anything, as Git's unpack_trees checks
// every path with verify_path first: a tracked file the target drops keeps
// its local edit, and the index and HEAD stay where they were.
func TestHardResetInvalidTargetPathKeepsWorktree(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{".git/config", "../config", "a/b"} {
		for _, op := range []string{"reset", "checkout"} {
			t.Run(bad+"/"+op, func(t *testing.T) {
				t.Parallel()

				fs := memfs.New()
				s := memory.NewStorage()
				r, err := Init(s, WithWorkTree(fs))
				require.NoError(t, err)
				w, err := r.Worktree()
				require.NoError(t, err)
				sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

				require.NoError(t, util.WriteFile(fs, "f", []byte("f"), 0o644))
				_, err = w.Add("f")
				require.NoError(t, err)
				head, err := w.Commit("f", &CommitOptions{Author: sig})
				require.NoError(t, err)
				require.NoError(t, util.WriteFile(fs, "f", []byte("edited"), 0o644))

				blob := writeBlob(t, s, []byte("x"))
				var entries []object.TreeEntry
				if dir, file, ok := strings.Cut(bad, "/"); ok && bad != "a/b" {
					sub := storeRawTree(t, s, []object.TreeEntry{{Name: file, Mode: filemode.Regular, Hash: blob}})
					entries = []object.TreeEntry{{Name: dir, Mode: filemode.Dir, Hash: sub}}
				} else {
					entries = []object.TreeEntry{{Name: bad, Mode: filemode.Regular, Hash: blob}}
				}
				tree := storeRawTree(t, s, entries)
				target := storeCommit(t, s, &object.Commit{Author: *sig, Committer: *sig, Message: "bad\n", TreeHash: tree, ParentHashes: []plumbing.Hash{head}})

				if op == "reset" {
					err = w.Reset(&ResetOptions{Commit: target, Mode: HardReset})
				} else {
					err = w.Checkout(&CheckoutOptions{Hash: target, Force: true})
				}
				require.Error(t, err)

				body, err := util.ReadFile(fs, "f")
				require.NoError(t, err, "f was removed")
				require.Equal(t, "edited", string(body))
				ref, err := r.Head()
				require.NoError(t, err)
				require.Equal(t, head, ref.Hash())
				idx, err := s.Index()
				require.NoError(t, err)
				_, err = idx.Entry("f")
				require.NoError(t, err, "f left the index")
			})
		}
	}
}

// failingCreateFS fails to create one file while failing is set.
type failingCreateFS struct {
	billy.Filesystem
	name    string
	failing bool
}

func (f *failingCreateFS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	if f.failing && name == f.name && flag&os.O_CREATE != 0 {
		return nil, errors.New("injected create failure")
	}
	return f.Filesystem.OpenFile(name, flag, perm)
}

func (f *failingCreateFS) Create(name string) (billy.File, error) {
	return f.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

// A hard reset whose file write fails leaves the index and HEAD as they
// were, as Git writes the index only once the worktree is updated, so the
// reset can be run again.
func TestHardResetWriteFailureKeepsIndexAndHEAD(t *testing.T) {
	t.Parallel()

	fs := &failingCreateFS{Filesystem: memfs.New(), name: "b"}
	s := memory.NewStorage()
	r, err := Init(s, WithWorkTree(fs))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

	require.NoError(t, util.WriteFile(fs, "a", []byte("a"), 0o644))
	_, err = w.Add("a")
	require.NoError(t, err)
	first, err := w.Commit("a", &CommitOptions{Author: sig})
	require.NoError(t, err)
	require.NoError(t, util.WriteFile(fs, "b", []byte("b"), 0o644))
	_, err = w.Add("b")
	require.NoError(t, err)
	second, err := w.Commit("b", &CommitOptions{Author: sig})
	require.NoError(t, err)
	require.NoError(t, w.Reset(&ResetOptions{Commit: first, Mode: HardReset}))

	// A non-force checkout, which resets with MergeReset, and Pull fail
	// the same way, and leave the index and HEAD as they were too.
	fs.failing = true
	require.Error(t, w.Checkout(&CheckoutOptions{Hash: second}))
	ref, err := r.Head()
	require.NoError(t, err)
	require.Equal(t, first, ref.Hash())
	idx, err := s.Index()
	require.NoError(t, err)
	_, err = idx.Entry("b")
	require.ErrorIs(t, err, index.ErrEntryNotFound, "the checkout stored the target index")

	require.Error(t, w.Reset(&ResetOptions{Commit: second, Mode: HardReset}))
	ref, err = r.Head()
	require.NoError(t, err)
	require.Equal(t, first, ref.Hash())
	idx, err = s.Index()
	require.NoError(t, err)
	_, err = idx.Entry("b")
	require.ErrorIs(t, err, index.ErrEntryNotFound, "the index already holds the target")

	fs.failing = false
	require.NoError(t, w.Reset(&ResetOptions{Commit: second, Mode: HardReset}))
	body, err := util.ReadFile(fs, "b")
	require.NoError(t, err)
	require.Equal(t, "b", string(body))
}

// storeCommit writes commit to s and returns its hash.
func storeCommit(t *testing.T, s storer.Storer, commit *object.Commit) plumbing.Hash {
	t.Helper()

	obj := s.NewEncodedObject()
	require.NoError(t, commit.Encode(obj))
	hash, err := s.SetEncodedObject(obj)
	require.NoError(t, err)
	return hash
}

// A checkout moves HEAD to the branch it checks out and leaves the branch
// it leaves where it was, whether or not it forces.
func TestCheckoutLeavesTheBranchItLeaves(t *testing.T) {
	t.Parallel()

	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%t", force), func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			r, err := Init(memory.NewStorage(), WithWorkTree(fs))
			require.NoError(t, err)
			w, err := r.Worktree()
			require.NoError(t, err)
			sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

			require.NoError(t, util.WriteFile(fs, "a", []byte("a"), 0o644))
			_, err = w.Add("a")
			require.NoError(t, err)
			first, err := w.Commit("a", &CommitOptions{Author: sig})
			require.NoError(t, err)
			head, err := r.Head()
			require.NoError(t, err)
			require.NoError(t, r.Storer.SetReference(plumbing.NewHashReference("refs/heads/other", first)))

			require.NoError(t, util.WriteFile(fs, "b", []byte("b"), 0o644))
			_, err = w.Add("b")
			require.NoError(t, err)
			second, err := w.Commit("b", &CommitOptions{Author: sig})
			require.NoError(t, err)

			require.NoError(t, w.Checkout(&CheckoutOptions{Branch: "refs/heads/other", Force: force}))
			left, err := r.Reference(head.Name(), false)
			require.NoError(t, err)
			require.Equal(t, second, left.Hash(), "the branch checked out from moved")
			now, err := r.Head()
			require.NoError(t, err)
			require.Equal(t, plumbing.ReferenceName("refs/heads/other"), now.Name())
			require.Equal(t, first, now.Hash())
		})
	}
}

// A hard reset restricted to some files leaves every other path alone,
// including a staged file the target does not have.
func TestHardResetWithFilesKeepsOtherStagedFiles(t *testing.T) {
	t.Parallel()

	fs := memfs.New()
	r, err := Init(memory.NewStorage(), WithWorkTree(fs))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

	require.NoError(t, util.WriteFile(fs, "a", []byte("a"), 0o644))
	_, err = w.Add("a")
	require.NoError(t, err)
	_, err = w.Commit("a", &CommitOptions{Author: sig})
	require.NoError(t, err)

	require.NoError(t, util.WriteFile(fs, "a", []byte("edited"), 0o644))
	require.NoError(t, util.WriteFile(fs, "new", []byte("new"), 0o644))
	_, err = w.Add("new")
	require.NoError(t, err)

	require.NoError(t, w.Restore(&RestoreOptions{Staged: true, Worktree: true, Files: []string{"a"}}))
	body, err := util.ReadFile(fs, "a")
	require.NoError(t, err)
	require.Equal(t, "a", string(body))
	body, err = util.ReadFile(fs, "new")
	require.NoError(t, err, "the staged file outside Files was removed")
	require.Equal(t, "new", string(body))
}

// A hard reset that fails to write leaves every stored index entry as it
// was, the hashes of entries it changed and the skip-worktree flags it set
// for SparseDirs included: the index it builds is a copy.
func TestHardResetWriteFailureLeavesStoredEntries(t *testing.T) {
	t.Parallel()

	for _, sparse := range []bool{false, true} {
		t.Run(fmt.Sprintf("sparse=%t", sparse), func(t *testing.T) {
			t.Parallel()

			fs := &failingCreateFS{Filesystem: memfs.New(), name: "a"}
			s := memory.NewStorage()
			r, err := Init(s, WithWorkTree(fs))
			require.NoError(t, err)
			w, err := r.Worktree()
			require.NoError(t, err)
			sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

			for _, n := range []string{"a", "b", "c", "d"} {
				require.NoError(t, util.WriteFile(fs, n, []byte(n), 0o644))
				_, err = w.Add(n)
				require.NoError(t, err)
			}
			target, err := w.Commit("abcd", &CommitOptions{Author: sig})
			require.NoError(t, err)
			require.NoError(t, util.WriteFile(fs, "a", []byte("A"), 0o644))
			_, err = w.Add("a")
			require.NoError(t, err)
			_, err = w.Commit("A", &CommitOptions{Author: sig})
			require.NoError(t, err)

			before, err := s.Index()
			require.NoError(t, err)
			want := map[string]index.Entry{}
			for _, e := range before.Entries {
				want[e.Name] = *e
			}

			opts := &ResetOptions{Commit: target, Mode: HardReset}
			if sparse {
				opts.SparseDirs = []string{"a"}
				opts.SkipSparseDirValidation = true
			}
			fs.failing = true
			require.Error(t, w.Reset(opts))

			after, err := s.Index()
			require.NoError(t, err)
			require.Len(t, after.Entries, len(want))
			for _, e := range after.Entries {
				w := want[e.Name]
				require.Equal(t, w.Hash, e.Hash, "entry %s changed", e.Name)
				require.Equal(t, w.SkipWorktree, e.SkipWorktree, "entry %s changed", e.Name)
			}
		})
	}
}

// TestRemovalHonoursTheEntryMode covers the two worktree shapes that separate
// the removals: a directory at a regular entry, which unlink refuses, and a
// file at a gitlink, which rmdir refuses. Git warns and continues in both
// places, so both must survive. unknownMode selects neither removal and keeps
// only what both refuse.
func TestRemovalHonoursTheEntryMode(t *testing.T) {
	t.Parallel()

	for _, backend := range []string{"memfs", "osfs"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()

			raw := memfs.New()
			if backend == "osfs" {
				raw = osfs.New(t.TempDir())
			}
			wrapped := newWorktreeFilesystem(raw, true, false)

			require.NoError(t, raw.MkdirAll("regular-entry", 0o755))
			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, "regular-entry", filemode.Regular))
			fi, err := raw.Lstat("regular-entry")
			require.NoError(t, err, "unlink must not take a directory")
			require.True(t, fi.IsDir())

			require.NoError(t, util.WriteFile(raw, "gitlink-entry", []byte("keep"), 0o644))
			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, "gitlink-entry", filemode.Submodule))
			require.Equal(t, map[string]string{
				"gitlink-entry": "keep",
			}, snapshotSubtree(t, raw, "gitlink-entry"), "rmdir must not take a file")

			// A symlink is a non-directory, so unlink takes it.
			require.NoError(t, raw.Symlink("elsewhere", "link"))
			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, "link", filemode.Symlink))
			_, err = raw.Lstat("link")
			require.ErrorIs(t, err, os.ErrNotExist)

			// Both shapes go without a mode to select a removal.
			require.NoError(t, raw.MkdirAll("no-mode-dir", 0o755))
			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, "no-mode-dir", unknownMode))
			_, err = raw.Lstat("no-mode-dir")
			require.ErrorIs(t, err, os.ErrNotExist)

			require.NoError(t, util.WriteFile(raw, "no-mode-file", []byte("go"), 0o644))
			require.NoError(t, rmEntryAndDirsIfEmpty(wrapped, "no-mode-file", unknownMode))
			_, err = raw.Lstat("no-mode-file")
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// TestResetHardHonoursTheRemovedEntryMode drives the two mode-dependent
// removals through a reset --hard, which reads the mode from the index entry
// it removes. Both shapes are ones a user can leave
// in a worktree: a submodule directory replaced by a file, and a tracked file
// replaced by a directory. Git's remove_or_warn refuses each of them, so the
// reset must leave both in place.
func TestResetHardHonoursTheRemovedEntryMode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		mode filemode.FileMode
		// directory is the shape standing in the worktree at the entry's
		// path, in place of what mode describes.
		directory bool
	}{
		{name: "file at a gitlink", mode: filemode.Submodule},
		{name: "directory at a regular entry", mode: filemode.Regular, directory: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const name = "entry"

			s := memory.NewStorage()
			wt := memfs.New()
			r, err := Init(s, WithWorkTree(wt))
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.Close() })

			// A gitlink names a commit in another repository, so its hash
			// need not resolve here. A blob's must.
			target := plumbing.NewHash("0123456789012345678901234567890123456789")
			if tc.mode != filemode.Submodule {
				target = writeBlob(t, s, []byte("tracked\n"))
			}
			fromTree := storeRawTree(t, s, []object.TreeEntry{{Name: name, Mode: tc.mode, Hash: target}})
			toTree := storeRawTree(t, s, nil)

			sig := defaultSignature()
			from := storeCommit(t, s, &object.Commit{Author: *sig, Committer: *sig, Message: "carries the entry\n", TreeHash: fromTree})
			to := storeCommit(t, s, &object.Commit{
				Author: *sig, Committer: *sig, Message: "drops the entry\n",
				TreeHash: toTree, ParentHashes: []plumbing.Hash{from},
			})

			head, err := r.Reference(plumbing.HEAD, false)
			require.NoError(t, err)
			require.NoError(t, s.SetReference(plumbing.NewHashReference(head.Target(), from)))

			// Stage the entry, so the hard reset has an index entry to
			// remove.
			w, err := r.Worktree()
			require.NoError(t, err)
			require.NoError(t, w.Reset(&ResetOptions{Mode: MixedReset, Commit: from}))
			idx, err := s.Index()
			require.NoError(t, err)
			e, err := idx.Entry(name)
			require.NoError(t, err)
			require.Equal(t, tc.mode, e.Mode)

			if tc.directory {
				require.NoError(t, wt.MkdirAll(name, 0o755))
			} else {
				require.NoError(t, util.WriteFile(wt, name, []byte("user data\n"), 0o644))
			}

			require.NoError(t, w.Reset(&ResetOptions{Mode: HardReset, Commit: to}))

			fi, err := wt.Lstat(name)
			require.NoError(t, err, "the reset must leave %q in place", name)
			require.Equal(t, tc.directory, fi.IsDir(), "the reset must not change the shape at %q", name)
			if !tc.directory {
				body, err := util.ReadFile(wt, name)
				require.NoError(t, err)
				require.Equal(t, "user data\n", string(body))
			}
		})
	}
}

// A hard reset removes an entry by the mode of the index entry it removes,
// as Git's unlink_entry does: a file staged where HEAD has a gitlink is
// unlinked, though HEAD's gitlink mode would select rmdir and keep it.
func TestHardResetRemovesByTheIndexEntryMode(t *testing.T) {
	t.Parallel()

	fs := memfs.New()
	s := memory.NewStorage()
	r, err := Init(s, WithWorkTree(fs))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

	require.NoError(t, util.WriteFile(fs, "a", []byte("a"), 0o644))
	_, err = w.Add("a")
	require.NoError(t, err)
	target, err := w.Commit("a", &CommitOptions{Author: sig})
	require.NoError(t, err)

	idx, err := s.Index()
	require.NoError(t, err)
	a, err := idx.Entry("a")
	require.NoError(t, err)
	tree := storeRawTree(t, s, []object.TreeEntry{
		{Name: "a", Mode: filemode.Regular, Hash: a.Hash},
		{Name: "sub", Mode: filemode.Submodule, Hash: plumbing.NewHash("1111111111111111111111111111111111111111")},
	})
	withGitlink := storeCommit(t, s, &object.Commit{Author: *sig, Committer: *sig, Message: "sub\n", TreeHash: tree, ParentHashes: []plumbing.Hash{target}})
	head, err := r.Head()
	require.NoError(t, err)
	require.NoError(t, s.SetReference(plumbing.NewHashReference(head.Name(), withGitlink)))

	require.NoError(t, util.WriteFile(fs, "sub", []byte("staged"), 0o644))
	_, err = w.Add("sub")
	require.NoError(t, err)

	require.NoError(t, w.Reset(&ResetOptions{Commit: target, Mode: HardReset}))
	_, err = fs.Lstat("sub")
	require.ErrorIs(t, err, os.ErrNotExist)
}

// A skip-worktree gitlink is removed by its own mode, so a file standing at
// its path is kept, as rmdir refuses it.
func TestHardResetSkipWorktreeKeepsFileAtGitlink(t *testing.T) {
	t.Parallel()

	fs := memfs.New()
	s := memory.NewStorage()
	r, err := Init(s, WithWorkTree(fs))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

	require.NoError(t, util.WriteFile(fs, "a", []byte("a"), 0o644))
	_, err = w.Add("a")
	require.NoError(t, err)
	first, err := w.Commit("a", &CommitOptions{Author: sig})
	require.NoError(t, err)
	idx, err := s.Index()
	require.NoError(t, err)
	a, err := idx.Entry("a")
	require.NoError(t, err)
	tree := storeRawTree(t, s, []object.TreeEntry{
		{Name: "a", Mode: filemode.Regular, Hash: a.Hash},
		{Name: "sub", Mode: filemode.Submodule, Hash: plumbing.NewHash("1111111111111111111111111111111111111111")},
	})
	commit := storeCommit(t, s, &object.Commit{Author: *sig, Committer: *sig, Message: "sub\n", TreeHash: tree, ParentHashes: []plumbing.Hash{first}})

	require.NoError(t, w.Reset(&ResetOptions{Commit: commit, Mode: MixedReset}))
	idx, err = s.Index()
	require.NoError(t, err)
	e, err := idx.Entry("sub")
	require.NoError(t, err)
	e.SkipWorktree = true
	require.NoError(t, s.SetIndex(idx))
	require.NoError(t, util.WriteFile(fs, "sub", []byte("user"), 0o644))

	require.NoError(t, w.Reset(&ResetOptions{Commit: commit, Mode: HardReset}))
	body, err := util.ReadFile(fs, "sub")
	require.NoError(t, err, "the file at the gitlink was removed")
	require.Equal(t, "user", string(body))
}

// A conflict is removed by the mode of its lowest stage, as Git drops an
// unmerged path to that stage before a hard reset, whatever order the
// stages have in the index. Here the base stage is a regular file and both
// sides a gitlink, so the file standing at the path is unlinked, where a
// gitlink's rmdir would keep it.
func TestHardResetRemovesAConflictByItsLowestStage(t *testing.T) {
	t.Parallel()

	fs := memfs.New()
	s := memory.NewStorage()
	r, err := Init(s, WithWorkTree(fs))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

	require.NoError(t, util.WriteFile(fs, "a", []byte("a"), 0o644))
	_, err = w.Add("a")
	require.NoError(t, err)
	target, err := w.Commit("a", &CommitOptions{Author: sig})
	require.NoError(t, err)

	idx, err := s.Index()
	require.NoError(t, err)
	gitlink := plumbing.NewHash("1111111111111111111111111111111111111111")
	base := writeBlob(t, s, []byte("base\n"))
	// Neither the first nor the last stage listed is the lowest.
	idx.Entries = append(idx.Entries,
		&index.Entry{Name: "c", Stage: index.OurMode, Mode: filemode.Submodule, Hash: gitlink},
		&index.Entry{Name: "c", Stage: index.AncestorMode, Mode: filemode.Regular, Hash: base},
		&index.Entry{Name: "c", Stage: index.TheirMode, Mode: filemode.Submodule, Hash: gitlink},
	)
	require.NoError(t, s.SetIndex(idx))
	require.NoError(t, util.WriteFile(fs, "c", []byte("user"), 0o644))

	require.NoError(t, w.Reset(&ResetOptions{Commit: target, Mode: HardReset}))
	_, err = fs.Lstat("c")
	require.ErrorIs(t, err, os.ErrNotExist)
}

// A merge reset removes an entry by the mode of the index entry it removes,
// so a file standing where an uninitialised submodule's gitlink is tracked
// is kept, as rmdir refuses it. The status of an uninitialised submodule
// reports its expected hash, which the file hashes as, so the reset is not
// refused for unstaged changes.
func TestMergeResetKeepsFileAtUninitialisedGitlink(t *testing.T) {
	t.Parallel()

	fs := memfs.New()
	s := memory.NewStorage()
	r, err := Init(s, WithWorkTree(fs))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

	const gitlink = "1111111111111111111111111111111111111111"
	modules := "[submodule \"sub\"]\n\tpath = sub\n\turl = https://example.com/sub.git\n"
	modulesBlob := writeBlob(t, s, []byte(modules))
	withGitlink := storeCommit(t, s, &object.Commit{
		Author: *sig, Committer: *sig, Message: "adds sub\n",
		TreeHash: storeRawTree(t, s, []object.TreeEntry{
			{Name: ".gitmodules", Mode: filemode.Regular, Hash: modulesBlob},
			{Name: "sub", Mode: filemode.Submodule, Hash: plumbing.NewHash(gitlink)},
		}),
	})
	withoutGitlink := storeCommit(t, s, &object.Commit{
		Author: *sig, Committer: *sig, Message: "drops sub\n",
		TreeHash: storeRawTree(t, s, []object.TreeEntry{
			{Name: ".gitmodules", Mode: filemode.Regular, Hash: modulesBlob},
		}),
		ParentHashes: []plumbing.Hash{withGitlink},
	})

	head, err := r.Reference(plumbing.HEAD, false)
	require.NoError(t, err)
	require.NoError(t, s.SetReference(plumbing.NewHashReference(head.Target(), withGitlink)))
	require.NoError(t, util.WriteFile(fs, ".gitmodules", []byte(modules), 0o644))
	require.NoError(t, w.Reset(&ResetOptions{Mode: MixedReset, Commit: withGitlink}))
	require.NoError(t, util.WriteFile(fs, "sub", []byte("user data\n"), 0o644))

	require.NoError(t, w.Reset(&ResetOptions{Mode: MergeReset, Commit: withoutGitlink}))

	body, err := util.ReadFile(fs, "sub")
	require.NoError(t, err, "the file at the gitlink was removed")
	require.Equal(t, "user data\n", string(body))
}

// TestStatusAndCleanWithDotGitAliases checks that an untracked file or
// directory named like a .git alias, which Git reports and removes like any
// other, is listed by Status, file by file, and removed by Clean with every
// other untracked file. Only .git is skipped, and under core.ignorecase
// .git in any case, as Git's fspathcmp compares it: on a case-insensitive
// filesystem ".GIT" may be the repository's own directory. Clean also
// skips it with the setting unset. memfs is case-sensitive, so every
// setting is exercised on every host.
func TestStatusAndCleanWithDotGitAliases(t *testing.T) {
	t.Parallel()

	for _, name := range []string{".GIT", "dir/.Git"} {
		for _, ignoreCase := range []config.OptBool{config.OptBoolUnset, config.OptBoolFalse, config.OptBoolTrue} {
			t.Run(fmt.Sprintf("%s/ignorecase=%s", name, ignoreCase), func(t *testing.T) {
				t.Parallel()

				fs := memfs.New()
				r, err := Init(memory.NewStorage(), WithWorkTree(fs))
				require.NoError(t, err)
				cfg, err := r.Config()
				require.NoError(t, err)
				cfg.Core.IgnoreCase = ignoreCase
				require.NoError(t, r.SetConfig(cfg))
				w, err := r.Worktree()
				require.NoError(t, err)
				untracked := name + "/HEAD"
				require.NoError(t, util.WriteFile(fs, untracked, []byte("x"), 0o644))
				// An empty directory, as a repository holds, which Clean
				// removes unless it skips the whole directory.
				empty := name + "/refs/tags"
				require.NoError(t, fs.MkdirAll(empty, 0o755))

				// Status follows Git, which skips .GIT only under
				// core.ignorecase.
				status, err := w.Status()
				require.NoError(t, err)
				if ignoreCase.IsTrue() {
					require.Empty(t, status)
				} else {
					require.Equal(t, Status{untracked: &FileStatus{Staging: Untracked, Worktree: Untracked}}, status)
				}

				// Clean also leaves .GIT alone with the setting unset,
				// as go-git's init never writes it.
				require.NoError(t, w.Clean(&CleanOptions{Dir: true}))
				for _, p := range []string{untracked, empty} {
					_, err = fs.Stat(p)
					if ignoreCase != config.OptBoolFalse {
						require.NoError(t, err, "Clean removed %q", p)
					} else {
						require.ErrorIs(t, err, os.ErrNotExist, "Clean left %q", p)
					}
				}
			})
		}
	}

	for _, name := range []string{"git~1", "GIT~1", "dir/git~1"} {
		for _, dir := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/directory=%t", name, dir), func(t *testing.T) {
				t.Parallel()

				fs := memfs.New()
				r, err := Init(memory.NewStorage(), WithWorkTree(fs))
				require.NoError(t, err)
				w, err := r.Worktree()
				require.NoError(t, err)
				untracked := name
				if dir {
					untracked = name + "/f"
				}
				require.NoError(t, util.WriteFile(fs, untracked, []byte("x"), 0o644))
				require.NoError(t, util.WriteFile(fs, "z", []byte("x"), 0o644))

				status, err := w.Status()
				require.NoError(t, err)
				require.True(t, status.IsUntracked(untracked), "status: %v", status)

				require.NoError(t, w.Clean(&CleanOptions{Dir: true}))
				for _, p := range []string{untracked, "z"} {
					_, err = fs.Stat(p)
					require.ErrorIs(t, err, os.ErrNotExist, "Clean left %q", p)
				}
			})
		}
	}
}

// On a case-insensitive filesystem a repository whose directory is spelled
// ".GIT" opens, and Clean must never remove it, whatever core.ignorecase
// says: go-git's init does not write the setting, and with it false Git
// itself would remove the directory. Status follows Git and lists its files
// unless core.ignorecase is true.
func TestCleanKeepsRepositorySpelledInOtherCase(t *testing.T) {
	t.Parallel()

	probe := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(probe, "probe"), nil, 0o644))
	if _, err := os.Stat(filepath.Join(probe, "PROBE")); err != nil {
		t.Skip("the filesystem is case-sensitive")
	}

	for _, ignoreCase := range []config.OptBool{config.OptBoolUnset, config.OptBoolFalse, config.OptBoolTrue} {
		t.Run("ignorecase="+ignoreCase.String(), func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			_, err := PlainInit(dir, false)
			require.NoError(t, err)
			require.NoError(t, os.Rename(filepath.Join(dir, ".git"), filepath.Join(dir, ".GIT")))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked"), []byte("x"), 0o644))

			r, err := PlainOpen(dir)
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.Close() })
			cfg, err := r.Config()
			require.NoError(t, err)
			cfg.Core.IgnoreCase = ignoreCase
			require.NoError(t, r.SetConfig(cfg))
			w, err := r.Worktree()
			require.NoError(t, err)

			status, err := w.Status()
			require.NoError(t, err)
			require.True(t, status.IsUntracked("untracked"))
			if ignoreCase.IsTrue() {
				require.Len(t, status, 1)
			}

			require.NoError(t, w.Clean(&CleanOptions{Dir: true}))
			_, err = os.Stat(filepath.Join(dir, ".GIT", "HEAD"))
			require.NoError(t, err, "Clean removed the repository")
			_, err = os.Stat(filepath.Join(dir, "untracked"))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// Clean must never remove the storer's Git directory, even where its name
// is not .git and the name rules would not skip it. This runs on any host:
// the storage is opened on the directory directly, so a case-sensitive
// filesystem stands in for a case-insensitive one where .GIT is the
// repository. With core.ignorecase false only the identity check protects
// it.
func TestCleanKeepsStorerGitDir(t *testing.T) {
	t.Parallel()

	for _, gitDir := range []string{".GIT", "repo.git"} {
		for _, ignoreCase := range []config.OptBool{config.OptBoolUnset, config.OptBoolFalse, config.OptBoolTrue} {
			t.Run(gitDir+"/ignorecase="+ignoreCase.String(), func(t *testing.T) {
				t.Parallel()

				dir := t.TempDir()
				st := filesystem.NewStorage(osfs.New(filepath.Join(dir, gitDir)), cache.NewObjectLRUDefault())
				// Init with a worktree would write a .git file, which a
				// case-insensitive filesystem cannot hold beside .GIT.
				_, err := Init(st)
				require.NoError(t, err)
				r, err := Open(st, osfs.New(dir))
				require.NoError(t, err)
				t.Cleanup(func() { _ = r.Close() })
				cfg, err := r.Config()
				require.NoError(t, err)
				cfg.Core.IgnoreCase = ignoreCase
				require.NoError(t, r.SetConfig(cfg))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked"), []byte("x"), 0o644))

				w, err := r.Worktree()
				require.NoError(t, err)
				require.NoError(t, w.Clean(&CleanOptions{Dir: true}))

				_, err = os.Stat(filepath.Join(dir, gitDir, "HEAD"))
				require.NoError(t, err, "Clean removed the repository")
				_, err = os.Stat(filepath.Join(dir, "untracked"))
				require.ErrorIs(t, err, os.ErrNotExist)
			})
		}
	}
}

// For a linked worktree, the storer's own Git directory is the private one
// below worktrees/, and the common directory must be kept too. Here the
// common directory sits inside the worktree under a name no rule skips,
// so only the identity check keeps it, on any host.
func TestCleanKeepsLinkedWorktreeCommonDir(t *testing.T) {
	t.Parallel()

	for _, commonName := range []string{".GIT", "store.git"} {
		t.Run(commonName, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			common := filepath.Join(dir, commonName)
			_, err := Init(filesystem.NewStorage(osfs.New(common), cache.NewObjectLRUDefault()))
			require.NoError(t, err)
			private := filepath.Join(common, "worktrees", "wt")
			require.NoError(t, os.MkdirAll(private, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(private, "HEAD"), []byte("ref: refs/heads/master\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(private, "commondir"), []byte("../..\n"), 0o644))

			st := filesystem.NewStorage(
				dotgit.NewRepositoryFilesystem(osfs.New(private), osfs.New(common)),
				cache.NewObjectLRUDefault(),
			)
			r, err := Open(st, osfs.New(dir))
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.Close() })
			cfg, err := r.Config()
			require.NoError(t, err)
			cfg.Core.IgnoreCase = config.OptBoolFalse
			require.NoError(t, r.SetConfig(cfg))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked"), []byte("x"), 0o644))

			w, err := r.Worktree()
			require.NoError(t, err)
			require.NoError(t, w.Clean(&CleanOptions{Dir: true}))

			for _, p := range []string{filepath.Join(common, "HEAD"), filepath.Join(common, "objects"), filepath.Join(private, "HEAD")} {
				_, err = os.Stat(p)
				require.NoError(t, err, "Clean removed %q", p)
			}
			_, err = os.Stat(filepath.Join(dir, "untracked"))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// foldGitFS shows a directory with the given spelling also as .git to
// Lstat, as a case-insensitive or HFS+ filesystem does.
type foldGitFS struct {
	billy.Filesystem
	spelling string
}

func (f foldGitFS) Lstat(p string) (os.FileInfo, error) {
	if filepath.Base(p) == ".git" {
		p = filepath.Join(filepath.Dir(p), f.spelling)
	}
	return f.Filesystem.Lstat(p)
}

// Git keeps a nested repository spelled .GIT, or .g<U+200C>it on HFS+, as
// it is the same directory as .git, even with core.ignorecase false.
// Clean must not empty it.
func TestCleanKeepsNestedGitDirCaseVariant(t *testing.T) {
	t.Parallel()

	for _, spelling := range []string{".GIT", ".g\u200cit"} {
		t.Run(spelling, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			r, err := Init(memory.NewStorage(), WithWorkTree(foldGitFS{osfs.New(dir), spelling}))
			require.NoError(t, err)
			cfg, err := r.Config()
			require.NoError(t, err)
			cfg.Core.IgnoreCase = config.OptBoolFalse
			require.NoError(t, r.SetConfig(cfg))
			nested := filepath.Join(dir, "sub", spelling)
			require.NoError(t, os.MkdirAll(nested, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(nested, "HEAD"), []byte("ref: refs/heads/master\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked"), []byte("x"), 0o644))

			w, err := r.Worktree()
			require.NoError(t, err)
			require.NoError(t, w.Clean(&CleanOptions{Dir: true}))

			_, err = os.Stat(filepath.Join(nested, "HEAD"))
			require.NoError(t, err, "Clean emptied the nested repository")
			_, err = os.Stat(filepath.Join(dir, "untracked"))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// swapDirFS replaces dir with a symlink right after the swapAt-th listing
// of it, as a local process racing Clean could, and records every removal.
type swapDirFS struct {
	billy.Filesystem
	dir     string
	swapAt  int
	reads   int
	listed  []string // listings after the swap
	removed []string
}

func (f *swapDirFS) ReadDir(p string) ([]fs.DirEntry, error) {
	if f.swapAt != 0 && f.reads >= f.swapAt {
		f.listed = append(f.listed, p)
	}
	entries, err := f.Filesystem.ReadDir(p)
	if err != nil || p != f.dir {
		return entries, err
	}
	f.reads++
	if f.reads == f.swapAt {
		if err := util.RemoveAll(f.Filesystem, f.dir); err != nil {
			return nil, err
		}
		if err := f.Symlink("/outside", f.dir); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func (f *swapDirFS) Remove(p string) error {
	f.removed = append(f.removed, p)
	return f.Filesystem.Remove(p)
}

// Clean lists and removes through the worktree's own filesystem, so it
// must refuse a removal through a symlink as the worktree filesystem does:
// a directory swapped for a link after Clean listed it must not be
// followed to the link's target, neither for an untracked file below it
// nor for an empty directory below it.
func TestCleanRefusesRemovalThroughSwappedSymlink(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		create func(billy.Filesystem) error
		target string
	}{
		{
			name:   "file",
			create: func(fs billy.Filesystem) error { return util.WriteFile(fs, "dir/f", []byte("x"), 0o644) },
			target: "dir/f",
		},
		{
			name:   "empty directory",
			create: func(fs billy.Filesystem) error { return fs.MkdirAll("dir/sub", 0o755) },
			target: "dir/sub",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sfs := &swapDirFS{Filesystem: memfs.New(), dir: "dir"}
			r, err := Init(memory.NewStorage(), WithWorkTree(sfs))
			require.NoError(t, err)
			w, err := r.Worktree()
			require.NoError(t, err)
			require.NoError(t, tc.create(sfs))
			// The link's target holds the same layout, so a removal
			// that follows the link finds something to remove there.
			require.NoError(t, util.WriteFile(sfs, "/outside/f", []byte("x"), 0o644))
			require.NoError(t, sfs.MkdirAll("/outside/sub", 0o755))

			// Clean runs Status first, then lists dir once more itself.
			_, err = w.Status()
			require.NoError(t, err)
			sfs.swapAt = 2*sfs.reads + 1

			err = w.Clean(&CleanOptions{Dir: true})
			require.ErrorIs(t, err, errLeadingSymlink)
			require.NotContains(t, sfs.removed, tc.target)
			require.NotContains(t, sfs.listed, tc.target, "Clean listed a directory through the link")

			fi, err := sfs.Lstat("dir")
			require.NoError(t, err)
			require.NotZero(t, fi.Mode()&os.ModeSymlink)
		})
	}
}

// skipWorktreeRepo returns a repository whose HEAD holds a and s, with s
// flagged SkipWorktree in the index and its path holding disk, or absent
// when disk is nil, and the commits a reset can target: one that drops s,
// one that modifies it, and one that makes it a directory, s/x.
func skipWorktreeRepo(t *testing.T, disk []byte) (r *Repository, fs billy.Filesystem, targets map[string]plumbing.Hash) {
	t.Helper()

	fs = memfs.New()
	s := memory.NewStorage()
	r, err := Init(s, WithWorkTree(fs))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}

	for _, n := range []string{"a", "s"} {
		require.NoError(t, util.WriteFile(fs, n, []byte(n), 0o644))
		_, err = w.Add(n)
		require.NoError(t, err)
	}
	head, err := w.Commit("as", &CommitOptions{Author: sig})
	require.NoError(t, err)

	idx, err := s.Index()
	require.NoError(t, err)
	a, err := idx.Entry("a")
	require.NoError(t, err)
	e, err := idx.Entry("s")
	require.NoError(t, err)
	e.SkipWorktree = true
	require.NoError(t, s.SetIndex(idx))
	require.NoError(t, fs.Remove("s"))
	if disk != nil {
		require.NoError(t, util.WriteFile(fs, "s", disk, 0o644))
	}

	commit := func(entries ...object.TreeEntry) plumbing.Hash {
		entries = append([]object.TreeEntry{{Name: "a", Mode: filemode.Regular, Hash: a.Hash}}, entries...)
		return storeCommit(t, s, &object.Commit{Author: *sig, Committer: *sig, Message: "t\n", TreeHash: storeRawTree(t, s, entries), ParentHashes: []plumbing.Hash{head}})
	}
	s2 := writeBlob(t, s, []byte("s2"))
	x := writeBlob(t, s, []byte("x"))
	targets = map[string]plumbing.Hash{
		"drop":   commit(),
		"modify": commit(object.TreeEntry{Name: "s", Mode: filemode.Regular, Hash: s2}),
		"dir":    commit(object.TreeEntry{Name: "s", Mode: filemode.Dir, Hash: storeRawTree(t, s, []object.TreeEntry{{Name: "x", Mode: filemode.Regular, Hash: x}})}),
	}
	return r, fs, targets
}

// skipWorktreeOps are the ways a reset reaches a commit.
var skipWorktreeOps = map[string]func(w *Worktree, h plumbing.Hash) error{
	"hard":     func(w *Worktree, h plumbing.Hash) error { return w.Reset(&ResetOptions{Commit: h, Mode: HardReset}) },
	"keep":     func(w *Worktree, h plumbing.Hash) error { return w.Reset(&ResetOptions{Commit: h, Mode: KeepReset}) },
	"merge":    func(w *Worktree, h plumbing.Hash) error { return w.Reset(&ResetOptions{Commit: h, Mode: MergeReset}) },
	"checkout": func(w *Worktree, h plumbing.Hash) error { return w.Checkout(&CheckoutOptions{Hash: h}) },
	"forced":   func(w *Worktree, h plumbing.Hash) error { return w.Checkout(&CheckoutOptions{Hash: h, Force: true}) },
}

// A reset that changes or removes a skip-worktree entry whose path holds
// something else than the entry records refuses, in every mode, before it
// writes anything: the user's content is not discarded.
func TestResetRefusesToChangeAModifiedSkipWorktreePath(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"drop", "modify", "dir"} {
		for op, run := range skipWorktreeOps {
			t.Run(target+"/"+op, func(t *testing.T) {
				t.Parallel()

				r, fs, targets := skipWorktreeRepo(t, []byte("user"))
				w, err := r.Worktree()
				require.NoError(t, err)
				head, err := r.Head()
				require.NoError(t, err)
				before, err := r.Storer.Index()
				require.NoError(t, err)
				want := len(before.Entries)

				err = run(w, targets[target])
				require.ErrorIs(t, err, ErrLocalChanges)

				body, err := util.ReadFile(fs, "s")
				require.NoError(t, err)
				require.Equal(t, "user", string(body))
				now, err := r.Head()
				require.NoError(t, err)
				require.Equal(t, head.Hash(), now.Hash())
				idx, err := r.Storer.Index()
				require.NoError(t, err)
				require.Len(t, idx.Entries, want)
				e, err := idx.Entry("s")
				require.NoError(t, err)
				require.True(t, e.SkipWorktree)
			})
		}
	}
}

// A skip-worktree entry whose path holds what it records is updated like
// any tracked path, and one whose path is absent is changed in the index
// alone. Either way the entry keeps its flag.
func TestResetUpdatesSkipWorktreeEntries(t *testing.T) {
	t.Parallel()

	for _, present := range []bool{false, true} {
		for _, target := range []string{"drop", "modify", "dir"} {
			for op, run := range skipWorktreeOps {
				t.Run(fmt.Sprintf("present=%t/%s/%s", present, target, op), func(t *testing.T) {
					t.Parallel()

					var disk []byte
					if present {
						disk = []byte("s")
					}
					r, fs, targets := skipWorktreeRepo(t, disk)
					w, err := r.Worktree()
					require.NoError(t, err)
					require.NoError(t, run(w, targets[target]))
					commit, err := r.CommitObject(targets[target])
					require.NoError(t, err)
					tree, err := commit.Tree()
					require.NoError(t, err)

					idx, err := r.Storer.Index()
					require.NoError(t, err)
					e, err := idx.Entry("s")
					body, readErr := util.ReadFile(fs, "s")
					switch target {
					case "drop":
						require.ErrorIs(t, err, index.ErrEntryNotFound)
						require.ErrorIs(t, readErr, os.ErrNotExist)
					case "dir":
						require.ErrorIs(t, err, index.ErrEntryNotFound)
						x, err := idx.Entry("s/x")
						require.NoError(t, err)
						require.False(t, x.SkipWorktree)
						body, err := util.ReadFile(fs, "s/x")
						require.NoError(t, err)
						require.Equal(t, "x", string(body))
					default:
						require.NoError(t, err)
						require.True(t, e.SkipWorktree)
						want, err := tree.FindEntry("s")
						require.NoError(t, err)
						require.Equal(t, want.Hash, e.Hash, "the index was not brought to the target")
						if present {
							require.NoError(t, readErr)
							require.Equal(t, "s2", string(body))
							// An entry without the stat data of the file
							// it wrote makes `git status` report a change.
							require.Equal(t, uint32(len(body)), e.Size)
							require.False(t, e.ModifiedAt.IsZero())
						} else {
							require.ErrorIs(t, readErr, os.ErrNotExist)
						}
					}
				})
			}
		}
	}
}

// A keep reset to the commit HEAD is on changes no path, so a
// skip-worktree entry staged differently from HEAD is brought to HEAD in
// the index alone: whatever its path holds stays, and is not refused,
// though it is not what the entry records.
func TestKeepResetLeavesSkipWorktreePathsOfTheTargetAlone(t *testing.T) {
	t.Parallel()

	for _, disk := range []string{"staged", "other"} {
		t.Run(disk, func(t *testing.T) {
			t.Parallel()

			r, fs, _ := skipWorktreeRepo(t, nil)
			w, err := r.Worktree()
			require.NoError(t, err)
			idx, err := r.Storer.Index()
			require.NoError(t, err)
			e, err := idx.Entry("s")
			require.NoError(t, err)
			headHash := e.Hash
			e.Hash = writeBlob(t, r.Storer, []byte("staged"))
			require.NoError(t, r.Storer.SetIndex(idx))
			require.NoError(t, util.WriteFile(fs, "s", []byte(disk), 0o644))
			head, err := r.Head()
			require.NoError(t, err)

			require.NoError(t, w.Reset(&ResetOptions{Commit: head.Hash(), Mode: KeepReset}))

			body, err := util.ReadFile(fs, "s")
			require.NoError(t, err)
			require.Equal(t, disk, string(body))
			idx, err = r.Storer.Index()
			require.NoError(t, err)
			e, err = idx.Entry("s")
			require.NoError(t, err)
			require.Equal(t, headHash, e.Hash)
			require.True(t, e.SkipWorktree)
		})
	}
}

// A mixed reset brings a skip-worktree entry to the target in the index
// alone, whatever its path holds, as it does any entry.
func TestResetMixedBringsSkipWorktreeEntryToTarget(t *testing.T) {
	t.Parallel()

	r, fs, targets := skipWorktreeRepo(t, []byte("user"))
	w, err := r.Worktree()
	require.NoError(t, err)
	require.NoError(t, w.Reset(&ResetOptions{Commit: targets["modify"], Mode: MixedReset}))

	idx, err := r.Storer.Index()
	require.NoError(t, err)
	e, err := idx.Entry("s")
	require.NoError(t, err)
	require.True(t, e.SkipWorktree)
	commit, err := r.CommitObject(targets["modify"])
	require.NoError(t, err)
	tree, err := commit.Tree()
	require.NoError(t, err)
	want, err := tree.FindEntry("s")
	require.NoError(t, err)
	require.Equal(t, want.Hash, e.Hash)
	body, err := util.ReadFile(fs, "s")
	require.NoError(t, err)
	require.Equal(t, "user", string(body))
}

// A reset restricted to files neither checks nor changes a skip-worktree
// entry outside them.
func TestResetFilesLeavesOtherSkipWorktreeEntries(t *testing.T) {
	t.Parallel()

	r, fs, targets := skipWorktreeRepo(t, []byte("user"))
	w, err := r.Worktree()
	require.NoError(t, err)
	before, err := r.Storer.Index()
	require.NoError(t, err)
	old, err := before.Entry("s")
	require.NoError(t, err)
	oldHash := old.Hash

	require.NoError(t, w.Reset(&ResetOptions{Commit: targets["modify"], Mode: HardReset, Files: []string{"a"}}))

	idx, err := r.Storer.Index()
	require.NoError(t, err)
	e, err := idx.Entry("s")
	require.NoError(t, err)
	require.Equal(t, oldHash, e.Hash)
	body, err := util.ReadFile(fs, "s")
	require.NoError(t, err)
	require.Equal(t, "user", string(body))
}

// skipWorktreeEntryRepo returns a repository with the worktree wt whose HEAD
// and index hold a and the entries from, with the entry skip flagged
// SkipWorktree, and a commit holding a and the entries to. build writes
// the entries' objects to s and returns them. Only a is on disk: the
// caller lays down what the other paths hold.
func skipWorktreeEntryRepo(t *testing.T, wt billy.Filesystem, skip string, build func(s storer.Storer) (from, to []object.TreeEntry)) (r *Repository, target plumbing.Hash) {
	t.Helper()

	s := memory.NewStorage()
	r, err := Init(s, WithWorkTree(wt))
	require.NoError(t, err)
	sig := defaultSignature()
	from, to := build(s)
	a := object.TreeEntry{Name: "a", Mode: filemode.Regular, Hash: writeBlob(t, s, []byte("a"))}
	tree := func(entries []object.TreeEntry) plumbing.Hash {
		return storeRawTree(t, s, append([]object.TreeEntry{a}, entries...))
	}
	head := storeCommit(t, s, &object.Commit{Author: *sig, Committer: *sig, Message: "from\n", TreeHash: tree(from)})
	target = storeCommit(t, s, &object.Commit{Author: *sig, Committer: *sig, Message: "to\n", TreeHash: tree(to), ParentHashes: []plumbing.Hash{head}})

	ref, err := r.Reference(plumbing.HEAD, false)
	require.NoError(t, err)
	require.NoError(t, s.SetReference(plumbing.NewHashReference(ref.Target(), head)))
	w, err := r.Worktree()
	require.NoError(t, err)
	require.NoError(t, w.Reset(&ResetOptions{Commit: head, Mode: MixedReset}))
	idx, err := s.Index()
	require.NoError(t, err)
	e, err := idx.Entry(skip)
	require.NoError(t, err)
	e.SkipWorktree = true
	require.NoError(t, s.SetIndex(idx))
	require.NoError(t, util.WriteFile(wt, "a", []byte("a"), 0o644))
	return r, target
}

// entry returns a tree entry for name with mode, holding content.
func entry(t *testing.T, s storer.Storer, name string, mode filemode.FileMode, content string) object.TreeEntry {
	t.Helper()
	return object.TreeEntry{Name: name, Mode: mode, Hash: writeBlob(t, s, []byte(content))}
}

// gitlink returns a gitlink entry for name naming the commit h, which need
// not exist here.
func gitlink(name, h string) object.TreeEntry {
	return object.TreeEntry{Name: name, Mode: filemode.Submodule, Hash: plumbing.NewHash(strings.Repeat(h, 40))}
}

// A skip-worktree symlink whose link holds its recorded target is updated
// like any tracked symlink.
func TestResetUpdatesSkipWorktreeSymlink(t *testing.T) {
	t.Parallel()

	for op, run := range skipWorktreeOps {
		t.Run(op, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			r, target := skipWorktreeEntryRepo(t, fs, "s", func(s storer.Storer) (from, to []object.TreeEntry) {
				return []object.TreeEntry{entry(t, s, "s", filemode.Symlink, "one")},
					[]object.TreeEntry{entry(t, s, "s", filemode.Symlink, "two")}
			})
			require.NoError(t, fs.Symlink("one", "s"))

			w, err := r.Worktree()
			require.NoError(t, err)
			require.NoError(t, run(w, target))
			link, err := fs.Readlink("s")
			require.NoError(t, err)
			require.Equal(t, "two", link)
		})
	}
}

// What stands at a skip-worktree entry's path must be of the entry's type
// to be up to date: a directory, or a symlink whose target text is the
// entry's contents, is refused like a modified file.
func TestResetRefusesSkipWorktreePathOfAnotherType(t *testing.T) {
	t.Parallel()

	for _, shape := range []string{"directory", "symlink"} {
		for op, run := range skipWorktreeOps {
			t.Run(shape+"/"+op, func(t *testing.T) {
				t.Parallel()

				r, fs, targets := skipWorktreeRepo(t, nil)
				if shape == "directory" {
					require.NoError(t, util.WriteFile(fs, "s/user", []byte("user"), 0o644))
				} else {
					require.NoError(t, fs.Symlink("s", "s"))
				}
				w, err := r.Worktree()
				require.NoError(t, err)
				require.ErrorIs(t, run(w, targets["modify"]), ErrLocalChanges)
			})
		}
	}
}

// A regular file whose contents are a skip-worktree symlink's target text
// is not that symlink, and is refused like a modified file.
func TestResetRefusesFileAtSkipWorktreeSymlink(t *testing.T) {
	t.Parallel()

	for op, run := range skipWorktreeOps {
		t.Run(op, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			r, target := skipWorktreeEntryRepo(t, fs, "s", func(s storer.Storer) (from, to []object.TreeEntry) {
				return []object.TreeEntry{entry(t, s, "s", filemode.Symlink, "one")}, nil
			})
			require.NoError(t, util.WriteFile(fs, "s", []byte("one"), 0o644))

			w, err := r.Worktree()
			require.NoError(t, err)
			require.ErrorIs(t, run(w, target), ErrLocalChanges)
			body, err := util.ReadFile(fs, "s")
			require.NoError(t, err)
			require.Equal(t, "one", string(body))
		})
	}
}

// With core.fileMode set, a skip-worktree file whose executable bit differs
// from its entry's mode is not up to date.
func TestResetRefusesSkipWorktreeFileOfAnotherMode(t *testing.T) {
	t.Parallel()

	for op, run := range skipWorktreeOps {
		t.Run(op, func(t *testing.T) {
			t.Parallel()

			r, fs, targets := skipWorktreeRepo(t, nil)
			cfg, err := r.Config()
			require.NoError(t, err)
			cfg.Core.FileMode = true
			require.NoError(t, r.Storer.SetConfig(cfg))
			require.NoError(t, util.WriteFile(fs, "s", []byte("s"), 0o755))

			w, err := r.Worktree()
			require.NoError(t, err)
			require.ErrorIs(t, run(w, targets["drop"]), ErrLocalChanges)
		})
	}
}

// A target that only makes a skip-worktree file executable gives the file
// whose path holds its recorded content the new mode.
func TestResetUpdatesSkipWorktreeFileMode(t *testing.T) {
	t.Parallel()

	for op, run := range skipWorktreeOps {
		t.Run(op, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			r, target := skipWorktreeEntryRepo(t, fs, "s", func(s storer.Storer) (from, to []object.TreeEntry) {
				return []object.TreeEntry{entry(t, s, "s", filemode.Regular, "s")},
					[]object.TreeEntry{entry(t, s, "s", filemode.Executable, "s")}
			})
			require.NoError(t, util.WriteFile(fs, "s", []byte("s"), 0o644))

			w, err := r.Worktree()
			require.NoError(t, err)
			require.NoError(t, run(w, target))
			fi, err := fs.Lstat("s")
			require.NoError(t, err)
			require.NotZero(t, fi.Mode()&0o100, "mode %v", fi.Mode())
		})
	}
}

// A skip-worktree gitlink is up to date whatever its directory holds, as a
// submodule may be out of sync with the index, when the target keeps a
// gitlink there or drops it: the index is brought to the target and the
// submodule's files are kept.
func TestResetUpdatesSkipWorktreeGitlink(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"bump", "drop"} {
		for op, run := range skipWorktreeOps {
			t.Run(target+"/"+op, func(t *testing.T) {
				t.Parallel()

				to := gitlink("m", "2")
				fs := memfs.New()
				r, h := skipWorktreeEntryRepo(t, fs, "m", func(storer.Storer) (_, _ []object.TreeEntry) {
					if target == "drop" {
						return []object.TreeEntry{gitlink("m", "1")}, nil
					}
					return []object.TreeEntry{gitlink("m", "1")}, []object.TreeEntry{to}
				})
				require.NoError(t, util.WriteFile(fs, "m/user", []byte("user"), 0o644))

				w, err := r.Worktree()
				require.NoError(t, err)
				require.NoError(t, run(w, h))

				body, err := util.ReadFile(fs, "m/user")
				require.NoError(t, err)
				require.Equal(t, "user", string(body))
				idx, err := r.Storer.Index()
				require.NoError(t, err)
				e, err := idx.Entry("m")
				if target == "drop" {
					require.ErrorIs(t, err, index.ErrEntryNotFound)
					return
				}
				require.NoError(t, err)
				require.True(t, e.SkipWorktree)
				require.Equal(t, to.Hash, e.Hash)
			})
		}
	}
}

// A target that puts a file or a tree where a skip-worktree gitlink is
// refuses, in every mode and before anything is written, unless the
// gitlink's path is an empty directory: whatever else stands there is the
// user's.
func TestResetRefusesToReplaceSkipWorktreeGitlink(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		to   func(t *testing.T, s storer.Storer) object.TreeEntry
		disk func(t *testing.T, fs billy.Filesystem)
	}{
		{
			name: "file over a file",
			to: func(t *testing.T, s storer.Storer) object.TreeEntry {
				return entry(t, s, "m", filemode.Regular, "target")
			},
			disk: func(t *testing.T, fs billy.Filesystem) {
				require.NoError(t, util.WriteFile(fs, "m", []byte("user"), 0o644))
			},
		},
		{
			name: "file over a populated directory",
			to: func(t *testing.T, s storer.Storer) object.TreeEntry {
				return entry(t, s, "m", filemode.Regular, "target")
			},
			disk: func(t *testing.T, fs billy.Filesystem) {
				require.NoError(t, util.WriteFile(fs, "m/user", []byte("user"), 0o644))
			},
		},
		{
			name: "tree over its own file",
			to: func(t *testing.T, s storer.Storer) object.TreeEntry {
				return object.TreeEntry{Name: "m", Mode: filemode.Dir, Hash: storeRawTree(t, s, []object.TreeEntry{entry(t, s, "user", filemode.Regular, "target")})}
			},
			disk: func(t *testing.T, fs billy.Filesystem) {
				require.NoError(t, util.WriteFile(fs, "m/user", []byte("user"), 0o644))
			},
		},
	} {
		for op, run := range skipWorktreeOps {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				t.Parallel()

				fs := memfs.New()
				r, h := skipWorktreeEntryRepo(t, fs, "m", func(s storer.Storer) (from, to []object.TreeEntry) {
					// The target drops k too, so a reset that removed
					// anything before refusing would remove it.
					return []object.TreeEntry{entry(t, s, "k", filemode.Regular, "k"), gitlink("m", "1")},
						[]object.TreeEntry{tc.to(t, s)}
				})
				require.NoError(t, util.WriteFile(fs, "k", []byte("k"), 0o644))
				tc.disk(t, fs)
				before, err := r.Storer.Index()
				require.NoError(t, err)
				want := len(before.Entries)

				w, err := r.Worktree()
				require.NoError(t, err)
				require.ErrorIs(t, run(w, h), ErrLocalChanges)

				path := "m"
				if _, err := fs.Lstat("m/user"); err == nil {
					path = "m/user"
				}
				body, err := util.ReadFile(fs, path)
				require.NoError(t, err)
				require.Equal(t, "user", string(body))
				_, err = fs.Lstat("k")
				require.NoError(t, err, "the reset removed a file before refusing")
				idx, err := r.Storer.Index()
				require.NoError(t, err)
				require.Len(t, idx.Entries, want)
			})
		}
	}
}

// A skip-worktree gitlink whose path is an empty directory, as go-git
// leaves an unpopulated submodule, is replaced by the file the target puts
// there.
func TestResetReplacesEmptySkipWorktreeGitlink(t *testing.T) {
	t.Parallel()

	for op, run := range skipWorktreeOps {
		t.Run(op, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			r, h := skipWorktreeEntryRepo(t, fs, "m", func(s storer.Storer) (from, to []object.TreeEntry) {
				return []object.TreeEntry{gitlink("m", "1")}, []object.TreeEntry{entry(t, s, "m", filemode.Regular, "target")}
			})
			require.NoError(t, fs.MkdirAll("m", 0o755))

			w, err := r.Worktree()
			require.NoError(t, err)
			require.NoError(t, run(w, h))
			body, err := util.ReadFile(fs, "m")
			require.NoError(t, err)
			require.Equal(t, "target", string(body))
		})
	}
}

// A skip-worktree file whose path holds its recorded content is replaced
// by a directory when the target turns it into a gitlink.
func TestResetTurnsSkipWorktreeFileIntoGitlink(t *testing.T) {
	t.Parallel()

	for op, run := range skipWorktreeOps {
		t.Run(op, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			r, h := skipWorktreeEntryRepo(t, fs, "s", func(s storer.Storer) (from, to []object.TreeEntry) {
				return []object.TreeEntry{entry(t, s, "s", filemode.Regular, "s")}, []object.TreeEntry{gitlink("s", "2")}
			})
			require.NoError(t, util.WriteFile(fs, "s", []byte("s"), 0o644))

			w, err := r.Worktree()
			require.NoError(t, err)
			require.NoError(t, run(w, h))

			fi, err := fs.Lstat("s")
			require.NoError(t, err)
			require.True(t, fi.IsDir())
			idx, err := r.Storer.Index()
			require.NoError(t, err)
			e, err := idx.Entry("s")
			require.NoError(t, err)
			require.Equal(t, filemode.Submodule, e.Mode)
		})
	}
}

// With core.autocrlf, a skip-worktree file holds its recorded content when
// it hashes to its blob as written, or, for a blob without CRLF, once its
// CRLF line endings are converted, and only for a path its attributes do
// not mark as binary or not text.
func TestResetSkipWorktreeFileWithAutoCRLF(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, blob, disk string
		// attributes is the worktree's .gitattributes.
		attributes string
		upToDate   bool
	}{
		{name: "CRLF checkout of an LF blob", blob: "x\n", disk: "x\r\n", upToDate: true},
		{name: "CRLF blob as written", blob: "x\r\n", disk: "x\r\n", upToDate: true},
		{name: "LF file for a CRLF blob", blob: "x\r\n", disk: "x\n"},
		{name: "CRLF file at a -text path", blob: "x\n", disk: "x\r\n", attributes: "s -text\n"},
		{name: "CRLF file at a binary path", blob: "x\n", disk: "x\r\n", attributes: "s binary\n"},
		{name: "CRLF file at a -crlf path", blob: "x\n", disk: "x\r\n", attributes: "s -crlf\n"},
		{name: "CRLF file at a -text path after text=auto", blob: "x\n", disk: "x\r\n", attributes: "* text=auto\ns -text -diff\n"},
		{name: "CRLF file at an LFS path", blob: "x\n", disk: "x\r\n", attributes: "* text=auto\ns filter=lfs diff=lfs merge=lfs -text\n"},
		{name: "CRLF file at a text path", blob: "x\n", disk: "x\r\n", attributes: "s binary\ns text\n", upToDate: true},
	} {
		for op, run := range skipWorktreeOps {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				t.Parallel()

				fs := memfs.New()
				r, h := skipWorktreeEntryRepo(t, fs, "s", func(s storer.Storer) (from, to []object.TreeEntry) {
					return []object.TreeEntry{entry(t, s, "s", filemode.Regular, tc.blob)},
						[]object.TreeEntry{entry(t, s, "s", filemode.Regular, "y\n")}
				})
				cfg, err := r.Config()
				require.NoError(t, err)
				cfg.Core.AutoCRLF = "true"
				require.NoError(t, r.Storer.SetConfig(cfg))
				require.NoError(t, util.WriteFile(fs, "s", []byte(tc.disk), 0o644))
				if tc.attributes != "" {
					require.NoError(t, util.WriteFile(fs, ".gitattributes", []byte(tc.attributes), 0o644))
				}

				w, err := r.Worktree()
				require.NoError(t, err)
				err = run(w, h)
				body, readErr := util.ReadFile(fs, "s")
				require.NoError(t, readErr)
				if !tc.upToDate {
					require.ErrorIs(t, err, ErrLocalChanges)
					require.Equal(t, tc.disk, string(body))
					return
				}
				require.NoError(t, err)
				require.Equal(t, "y\r\n", string(body))
			})
		}
	}
}

// The attributes that keep a path's line endings are those `git check-attr`
// reports in Git 2.54: read from the .gitattributes files along the path,
// deeper ones first, each from the worktree or else from the index, and
// from $GIT_DIR/info/attributes before them all, and skipping the lines
// and files it skips with a warning.
func TestCheckinAttributesKeepCRLF(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("a", 3000)
	huge := strings.Repeat("b", 70000)
	for _, tc := range []struct {
		name string
		path string
		// files are written to the worktree, indexed are added to the
		// index and then removed from the worktree, and links are
		// symlinks in the worktree, by name.
		files, indexed, links map[string]string
		want                  bool
		// options are config options, as section, subsection, key, value.
		options [][4]string
	}{
		{name: "none", path: "d/s"},
		{name: "-text after text=auto", path: "x.dat", files: map[string]string{".gitattributes": "* text=auto\n*.dat -text -diff\n"}, want: true},
		{name: "LFS", path: "x.dat", files: map[string]string{".gitattributes": "* text=auto\n*.dat filter=lfs diff=lfs merge=lfs -text\n"}, want: true},
		{name: "other attribute after -text", path: "x.dat", files: map[string]string{".gitattributes": "*.dat -text\n*.dat linguist-generated\n"}, want: true},
		{name: "custom macro", path: "x.dat", files: map[string]string{".gitattributes": "[attr]keep -text\n* text\n*.dat keep\n"}, want: true},
		{name: "nested line without text", path: "d/x.dat", files: map[string]string{".gitattributes": "*.dat -text\n", "d/.gitattributes": "*.dat eol=lf\n"}, want: true},
		{name: "later line for another attribute", path: "d/s", files: map[string]string{".gitattributes": "d/s -text\nd/* diff\n"}, want: true},
		{name: "nested overrides root", path: "d/s", files: map[string]string{".gitattributes": "d/s text\n", "d/.gitattributes": "s -text -diff\n"}, want: true},
		{name: "info overrides root", path: "d/s", files: map[string]string{".gitattributes": "d/s text\n", ".git/info/attributes": "d/s -text -diff\n"}, want: true},
		{name: "binary in a nested file", path: "d/s", files: map[string]string{".gitattributes": "d/s text\n", "d/.gitattributes": "s binary -diff\n"}, want: true},
		{name: "nested text overrides root", path: "d/s", files: map[string]string{".gitattributes": "d/s -text\n", "d/.gitattributes": "s text\n"}},
		{name: "info text overrides nested", path: "d/s", files: map[string]string{"d/.gitattributes": "s -text\n", ".git/info/attributes": "d/s text\n"}},
		{name: "-crlf", path: "d/s", files: map[string]string{".gitattributes": "d/s -crlf\n"}, want: true},
		{name: "text=auto before -crlf", path: "d/s", files: map[string]string{".gitattributes": "d/s -crlf text=auto\n"}},
		{name: "index only", path: "d/s", indexed: map[string]string{"d/.gitattributes": "s -text\n"}, want: true},
		{name: "worktree before index", path: "d/s", indexed: map[string]string{"d/.gitattributes": "s -text\n"}, files: map[string]string{"d/.gitattributes": "s text\n"}},
		{name: "symlink falls back to the index", path: "d/s", indexed: map[string]string{"d/.gitattributes": "s -text\n"}, files: map[string]string{"d/other": "s text\n"}, links: map[string]string{"d/.gitattributes": "other"}, want: true},
		{name: "symlink not followed", path: "d/s", files: map[string]string{"elsewhere": "d/s -text\n"}, links: map[string]string{".gitattributes": "elsewhere"}},
		{name: "byte order mark", path: "d/s", files: map[string]string{".gitattributes": "\xef\xbb\xbfd/s -text\n"}, want: true},
		{name: "quoted empty pattern", path: "d/s", files: map[string]string{".gitattributes": "\"\"\nd/s -text\n"}, want: true},
		{name: "overly long line", path: "d/s", files: map[string]string{".gitattributes": "d/s -text " + long + "\n"}},
		{name: "line past the scanner's limit", path: "d/s", files: map[string]string{".gitattributes": "d/s -text\n" + huge + "\n"}, want: true},
		{name: "invalid attribute name", path: "d/s", files: map[string]string{".gitattributes": "d/s -text\nd/s foo@bar text\n"}, want: true},
		{name: "macro in a nested file", path: "d/s", files: map[string]string{".gitattributes": "d/s -text\n", "d/.gitattributes": "[attr]m text\ns m\n"}, want: true},
		{name: "negative pattern and reserved name", path: "d/s", files: map[string]string{".gitattributes": "d/s -text\n!d/s text\nd/s builtin_x text\n"}, want: true},
		{name: "negative pattern", path: "!x", files: map[string]string{".gitattributes": "!x -text\n"}},
		{name: "directory pattern", path: "d/s", files: map[string]string{".gitattributes": "d/ -text\n"}},
		{name: "unset with a value", path: "d/s", files: map[string]string{".gitattributes": "* text\nd/s -text=x\n"}, want: true},
		{name: "no-break space in a pattern", path: "d/z\u00a0q.bin", files: map[string]string{".gitattributes": "z\u00a0q.bin -text\n"}, want: true},
		{name: "case differs", path: "d/foo.bin", files: map[string]string{".gitattributes": "*.BIN -text\n"}},
		{name: "case folded", path: "d/foo.bin", files: map[string]string{".gitattributes": "*.BIN -text\n"}, options: [][4]string{{"core", "", "ignorecase", "true"}}, want: true},
		{name: "case folded in a nested file", path: "d/X.bin", files: map[string]string{"d/.gitattributes": "x.BIN -text\n"}, options: [][4]string{{"core", "", "ignorecase", "true"}}, want: true},
		{name: "attr.tree", path: "d/s", files: map[string]string{".gitattributes": "d/s text\n"}, options: [][4]string{{"attr", "", "tree", "HEAD"}}, want: true},
		{name: "clean filter", path: "d/s", files: map[string]string{".gitattributes": "d/s filter=f\n"}, options: [][4]string{{"filter", "f", "clean", "cat"}}, want: true},
		{name: "process filter", path: "d/s", files: map[string]string{".gitattributes": "d/s filter=f\n"}, options: [][4]string{{"filter", "f", "process", "cat"}}, want: true},
		{name: "required filter", path: "d/s", files: map[string]string{".gitattributes": "d/s filter=f\n"}, options: [][4]string{{"filter", "f", "required", "true"}}, want: true},
		{name: "filter without a clean command", path: "d/s", files: map[string]string{".gitattributes": "d/s filter=f\n"}, options: [][4]string{{"filter", "f", "smudge", "cat"}}},
		{name: "filter without a definition", path: "d/s", files: map[string]string{".gitattributes": "d/s filter=f\n"}},
		{name: "NUL ends the line", path: "d/s", files: map[string]string{".gitattributes": "d/s -text\x00junk\n"}, want: true},
		{name: "NUL in a blob ends the file", path: "d/s", indexed: map[string]string{".gitattributes": "d/s -text\n\x00\nd/s text\n"}, want: true},
		{name: "CR counts toward a blob line limit", path: "d/s", indexed: map[string]string{".gitattributes": "d/s -text " + strings.Repeat("a", 2037) + "\r\n"}},
		{name: "CR does not count toward a file line limit", path: "d/s", files: map[string]string{".gitattributes": "d/s -text " + strings.Repeat("a", 2037) + "\r\n"}, want: true},
		{name: "NUL ends the line before the line limit", path: "d/s", files: map[string]string{".gitattributes": "d/s -text\x00" + strings.Repeat("a", 3000) + "\n"}, want: true},
		{name: "line limit counts up to the NUL", path: "d/s", files: map[string]string{".gitattributes": "d/s -text " + strings.Repeat("a", 2100) + "\x00\n"}},
		{name: "Kelvin sign does not match k", path: "d/a.k", files: map[string]string{".gitattributes": "*.K -text\n"}, options: [][4]string{{"core", "", "ignorecase", "true"}}},
		{name: "ignorecase without a value", path: "d/foo.bin", files: map[string]string{".gitattributes": "*.BIN -text\n"}, options: [][4]string{{"core", "", "ignorecase", ""}}, want: true},
		{name: "ignorecase in hexadecimal", path: "d/foo.bin", files: map[string]string{".gitattributes": "*.BIN -text\n"}, options: [][4]string{{"core", "", "ignorecase", "0x1"}}, want: true},
		{name: "ignorecase with a unit", path: "d/foo.bin", files: map[string]string{".gitattributes": "*.BIN -text\n"}, options: [][4]string{{"core", "", "ignorecase", "1k"}}, want: true},
		{name: "required filter without a value", path: "d/s", files: map[string]string{".gitattributes": "d/s filter=f\n"}, options: [][4]string{{"filter", "f", "required", ""}}, want: true},
		{name: "filter that is not required and has no command", path: "d/s", files: map[string]string{".gitattributes": "d/s filter=f\n"}, options: [][4]string{{"filter", "f", "required", "false"}}},
		{name: "filter with an empty process", path: "d/s", files: map[string]string{".gitattributes": "d/s filter=f\n"}, options: [][4]string{{"filter", "f", "process", ""}}},
		{name: "empty process hides the clean command", path: "d/s", files: map[string]string{".gitattributes": "d/s filter=f\n"}, options: [][4]string{{"filter", "f", "clean", "cat"}, {"filter", "f", "process", ""}}},
		{name: "process hides an empty clean command", path: "d/s", files: map[string]string{".gitattributes": "d/s filter=f\n"}, options: [][4]string{{"filter", "f", "clean", ""}, {"filter", "f", "process", "cat"}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			r, err := PlainInit(dir, false)
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.Close() })
			w, err := r.Worktree()
			require.NoError(t, err)
			write := func(name, content string) {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
			}
			for name, content := range tc.indexed {
				write(name, content)
				_, err := w.Add(name)
				require.NoError(t, err)
				require.NoError(t, os.Remove(filepath.Join(dir, name)))
			}
			for name, content := range tc.files {
				write(name, content)
			}
			for name, target := range tc.links {
				require.NoError(t, os.Symlink(target, filepath.Join(dir, name)))
			}

			idx, err := r.Storer.Index()
			require.NoError(t, err)
			cfg := config.NewConfig()
			for _, o := range tc.options {
				cfg.Raw.SetOption(o[0], o[1], o[2], o[3])
			}
			got, err := newCheckinAttributes(w, idx, cfg).keepsCRLF(tc.path)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// A skip-worktree entry under a symlinked directory is not at its path: the
// reset changes the index alone, and nothing is read or written through
// the link.
func TestResetLeavesSkipWorktreePathUnderSymlink(t *testing.T) {
	t.Parallel()

	for op, run := range skipWorktreeOps {
		t.Run(op, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			r, h := skipWorktreeEntryRepo(t, fs, "d/s", func(s storer.Storer) (from, to []object.TreeEntry) {
				d := object.TreeEntry{Name: "d", Mode: filemode.Dir, Hash: storeRawTree(t, s, []object.TreeEntry{entry(t, s, "s", filemode.Regular, "s")})}
				return []object.TreeEntry{d}, []object.TreeEntry{entry(t, s, "b", filemode.Regular, "b")}
			})
			require.NoError(t, util.WriteFile(fs, "elsewhere/s", []byte("s"), 0o644))
			require.NoError(t, fs.Symlink("elsewhere", "d"))

			w, err := r.Worktree()
			require.NoError(t, err)
			require.NoError(t, run(w, h))
			idx, err := r.Storer.Index()
			require.NoError(t, err)
			_, err = idx.Entry("d/s")
			require.ErrorIs(t, err, index.ErrEntryNotFound)
			body, err := util.ReadFile(fs, "elsewhere/s")
			require.NoError(t, err)
			require.Equal(t, "s", string(body))
		})
	}
}

// A skip-worktree path whose parent directory is now a file is not up to
// date, and the reset refuses with ErrLocalChanges.
func TestResetRefusesSkipWorktreePathUnderAFile(t *testing.T) {
	t.Parallel()

	for op, run := range skipWorktreeOps {
		t.Run(op, func(t *testing.T) {
			t.Parallel()

			fs := osfs.New(t.TempDir())
			r, h := skipWorktreeEntryRepo(t, fs, "d/f", func(s storer.Storer) (from, to []object.TreeEntry) {
				d := func(content string) object.TreeEntry {
					return object.TreeEntry{Name: "d", Mode: filemode.Dir, Hash: storeRawTree(t, s, []object.TreeEntry{entry(t, s, "f", filemode.Regular, content)})}
				}
				return []object.TreeEntry{d("f")}, []object.TreeEntry{d("g")}
			})
			require.NoError(t, util.WriteFile(fs, "d", []byte("user"), 0o644))

			w, err := r.Worktree()
			require.NoError(t, err)
			require.ErrorIs(t, run(w, h), ErrLocalChanges)
			body, err := util.ReadFile(fs, "d")
			require.NoError(t, err)
			require.Equal(t, "user", string(body))
		})
	}
}

// commitSparseFixture writes path with content, stages it and commits, so
// the sparse reset tests have two commits that differ outside the sparse
// directories.
func (s *WorktreeSuite) commitSparseFixture(w *Worktree, fs billy.Filesystem, path, content string) plumbing.Hash {
	s.Require().NoError(fs.MkdirAll(filepath.Dir(path), os.ModePerm))
	s.Require().NoError(util.WriteFile(fs, path, []byte(content), 0o644))
	_, err := w.Add(path)
	s.Require().NoError(err)
	h, err := w.Commit(content, &CommitOptions{Author: &object.Signature{Name: "name", Email: "email"}})
	s.Require().NoError(err)

	return h
}

// TestResetSparselyUpdatesExcludedEntry checks that a sparse reset brings an
// index entry outside the sparse directories to its target. The index keeps
// matching the commit it resets to and SkipWorktree decides only which
// paths reach the worktree, so status is clean afterwards.
func (s *WorktreeSuite) TestResetSparselyUpdatesExcludedEntry() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	s.Require().NoError(w.Checkout(&CheckoutOptions{}))

	first := s.commitSparseFixture(w, fs, "excluded/f.txt", "v1")
	second := s.commitSparseFixture(w, fs, "excluded/f.txt", "v2")

	sparse := []string{"php"}
	s.Require().NoError(w.Reset(&ResetOptions{Mode: HardReset, Commit: first, SparseDirs: sparse}))
	s.Require().NoError(w.Reset(&ResetOptions{Mode: HardReset, Commit: second, SparseDirs: sparse}))

	target, err := s.Repository.getTreeFromCommitHash(second)
	s.Require().NoError(err)
	want, err := target.FindEntry("excluded/f.txt")
	s.Require().NoError(err)

	idx, err := s.Repository.Storer.Index()
	s.Require().NoError(err)
	e, err := idx.Entry("excluded/f.txt")
	s.Require().NoError(err)
	s.Equal(want.Hash, e.Hash, "index entry must match the reset target")
	s.True(e.SkipWorktree, "the path stays outside the sparse directories")

	_, err = fs.Stat("excluded/f.txt")
	s.True(os.IsNotExist(err), "excluded path must stay off disk, got err=%v", err)
}

// TestResetSparselyRemovesExcludedEntry checks that a sparse reset drops an
// index entry the target no longer records, even though the path is outside
// the sparse directories.
func (s *WorktreeSuite) TestResetSparselyRemovesExcludedEntry() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	s.Require().NoError(w.Checkout(&CheckoutOptions{}))

	withFile := s.commitSparseFixture(w, fs, "excluded/f.txt", "v1")
	_, err := w.Remove("excluded/f.txt")
	s.Require().NoError(err)
	withoutFile, err := w.Commit("without file", &CommitOptions{Author: &object.Signature{Name: "name", Email: "email"}})
	s.Require().NoError(err)

	sparse := []string{"php"}
	s.Require().NoError(w.Reset(&ResetOptions{Mode: HardReset, Commit: withFile, SparseDirs: sparse}))
	s.Require().NoError(w.Reset(&ResetOptions{Mode: HardReset, Commit: withoutFile, SparseDirs: sparse}))

	idx, err := s.Repository.Storer.Index()
	s.Require().NoError(err)
	_, err = idx.Entry("excluded/f.txt")
	s.ErrorIs(err, index.ErrEntryNotFound, "index must not track a path the target dropped")
}

// TestResetKeepsSkipWorktreeWithoutSparseDirs checks that a reset which does
// not restate SparseDirs leaves the flag alone. The index entries are the
// only record of the sparse set, so rewriting one must carry its flag over
// or the next worktree update would materialise the path.
func (s *WorktreeSuite) TestResetKeepsSkipWorktreeWithoutSparseDirs() {
	fs := memfs.New()
	w := &Worktree{
		r:          s.Repository,
		filesystem: newWorktreeFilesystem(fs, defaultProtectNTFS(), defaultProtectHFS()),
	}

	s.Require().NoError(w.Checkout(&CheckoutOptions{}))

	first := s.commitSparseFixture(w, fs, "excluded/f.txt", "v1")
	second := s.commitSparseFixture(w, fs, "excluded/f.txt", "v2")

	s.Require().NoError(w.Reset(&ResetOptions{Mode: HardReset, Commit: first, SparseDirs: []string{"php"}}))
	s.Require().NoError(w.Reset(&ResetOptions{Mode: HardReset, Commit: second}))

	idx, err := s.Repository.Storer.Index()
	s.Require().NoError(err)
	e, err := idx.Entry("excluded/f.txt")
	s.Require().NoError(err)
	s.True(e.SkipWorktree, "a reset without SparseDirs must not clear the flag")

	_, err = fs.Stat("excluded/f.txt")
	s.True(os.IsNotExist(err), "excluded path must stay off disk, got err=%v", err)
}

// attributesHost registers a config loader that reads the files of the
// host from host, with the environment pointing at the home /home/u.
func attributesHost(t *testing.T, host billy.Filesystem) {
	t.Helper()

	home := filepath.Join(string(filepath.Separator), "home", "u")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GIT_ATTR_NOSYSTEM", "0")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_CONFIG_SYSTEM", "")
	t.Setenv("GIT_ATTR_SOURCE", "")
	require.NoError(t, os.Unsetenv("GIT_ATTR_SOURCE"))

	testconfig.RegisterSource(xconfig.NewAuto(xconfig.WithFilesystem(host)))
	t.Cleanup(registerTestConfigLoader)
}

// attributesWorktree returns a worktree on st and a memory filesystem,
// over a host holding the files of host.
func attributesWorktree(t *testing.T, host billy.Filesystem, st storage.Storer) *Worktree {
	t.Helper()

	attributesHost(t, host)
	r, err := Init(st, WithWorkTree(memfs.New()))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	return w
}

// keepsCRLFOf reports whether the attributes w reads for name, under its
// configuration and that of the config loader, keep line endings.
func keepsCRLFOf(t *testing.T, w *Worktree, name string) bool {
	t.Helper()

	cfg, err := w.r.Config()
	require.NoError(t, err)
	keeps, err := lazyCheckinAttributes(w, nil, cfg).keepsCRLF(name)
	require.NoError(t, err)
	return keeps
}

// The global and the system attributes files are read through the config
// loader, below the worktree's, the global one over the system one, from
// the documented locations: core.attributesFile of any scope, or else the
// XDG directory or ~/.config/git. A relative name is the worktree's.
func TestCheckinAttributesReadGlobalFiles(t *testing.T) {
	home := filepath.Join(string(filepath.Separator), "home", "u")
	xdg := filepath.Join(string(filepath.Separator), "xdg")
	system := func(t *testing.T) string {
		t.Helper()
		_, name, err := xconfig.NewAuto().AttributesFile(config.SystemScope, "")
		require.NoError(t, err)
		if name == "" {
			t.Skip("no system attributes file here")
		}
		return name
	}

	for _, tc := range []struct {
		name string
		// host maps the files of the host to their content, with the
		// system file as "system".
		host map[string]string
		// worktree is the content of the worktree's file worktreeName,
		// which is .gitattributes unless set.
		worktree, worktreeName string
		// gitconfig is the global configuration.
		gitconfig string
		env       map[string]string
		path      string
		want      bool
	}{
		{name: "default location", host: map[string]string{filepath.Join(home, ".config", "git", "attributes"): "*.f -text\n"}, path: "a.f", want: true},
		{name: "XDG_CONFIG_HOME", env: map[string]string{"XDG_CONFIG_HOME": xdg}, host: map[string]string{filepath.Join(xdg, "git", "attributes"): "*.f -text\n"}, path: "a.f", want: true},
		{name: "XDG_CONFIG_HOME replaces the default", env: map[string]string{"XDG_CONFIG_HOME": xdg}, host: map[string]string{filepath.Join(home, ".config", "git", "attributes"): "*.f -text\n"}, path: "a.f"},
		{name: "core.attributesFile", gitconfig: "[core]\n\tattributesFile = /abs/attributes\n", host: map[string]string{"/abs/attributes": "*.f -text\n"}, path: "a.f", want: true},
		{name: "core.attributesFile in the home", gitconfig: "[core]\n\tattributesFile = ~/attributes\n", host: map[string]string{filepath.Join(home, "attributes"): "*.f -text\n"}, path: "a.f", want: true},
		{name: "core.attributesFile optional", gitconfig: "[core]\n\tattributesFile = :(optional)~/attributes\n", host: map[string]string{filepath.Join(home, "attributes"): "*.f -text\n"}, path: "a.f", want: true},
		{name: "core.attributesFile optional and missing", gitconfig: "[core]\n\tattributesFile = :(optional)~/missing\n", host: map[string]string{filepath.Join(home, ".config", "git", "attributes"): "*.f -text\n"}, path: "a.f", want: true},
		{name: "core.attributesFile missing", gitconfig: "[core]\n\tattributesFile = ~/missing\n", host: map[string]string{filepath.Join(home, ".config", "git", "attributes"): "*.f -text\n"}, path: "a.f"},
		{name: "core.attributesFile replaces the default", gitconfig: "[core]\n\tattributesFile = /abs/attributes\n", host: map[string]string{filepath.Join(home, ".config", "git", "attributes"): "*.f -text\n"}, path: "a.f"},
		{name: "core.attributesFile set to nothing", gitconfig: "[core]\n\tattributesFile =\n", host: map[string]string{filepath.Join(home, ".config", "git", "attributes"): "*.f -text\n"}, path: "a.f"},
		{name: "core.attributesFile relative to the worktree", gitconfig: "[core]\n\tattributesFile = rel\n", worktree: "*.f -text\n", worktreeName: "rel", path: "a.f", want: true},
		{name: "core.attributesFile optional and outside the worktree", gitconfig: "[core]\n\tattributesFile = :(optional)../attrs\n", host: map[string]string{filepath.Join(home, ".config", "git", "attributes"): "*.f -text\n"}, path: "a.f", want: true},
		{name: "core.attributesFile outside the worktree", gitconfig: "[core]\n\tattributesFile = ../attrs\n", host: map[string]string{filepath.Join(home, ".config", "git", "attributes"): "*.f -text\n"}, path: "a.f"},
		{name: "worktree overrides the global file", host: map[string]string{filepath.Join(home, ".config", "git", "attributes"): "*.f -text\n"}, worktree: "*.f text\n", path: "a.f"},
		{name: "system file", host: map[string]string{"system": "*.f -text\n"}, path: "a.f", want: true},
		{name: "global file overrides the system one", host: map[string]string{"system": "*.f -text\n", filepath.Join(home, ".config", "git", "attributes"): "*.f text\n"}, path: "a.f"},
		{name: "GIT_ATTR_NOSYSTEM", env: map[string]string{"GIT_ATTR_NOSYSTEM": "1"}, host: map[string]string{"system": "*.f -text\n"}, path: "a.f"},
		{name: "GIT_ATTR_NOSYSTEM=0x0", env: map[string]string{"GIT_ATTR_NOSYSTEM": "0x0"}, host: map[string]string{"system": "*.f -text\n"}, path: "a.f", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := memfs.New()
			w := attributesWorktree(t, host, memory.NewStorage())
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			for name, content := range tc.host {
				if name == "system" {
					name = system(t)
				}
				require.NoError(t, util.WriteFile(host, name, []byte(content), 0o644))
			}
			if tc.gitconfig != "" {
				require.NoError(t, util.WriteFile(host, filepath.Join(home, ".gitconfig"), []byte(tc.gitconfig), 0o644))
			}
			if tc.worktree != "" {
				name := cmp.Or(tc.worktreeName, ".gitattributes")
				require.NoError(t, util.WriteFile(w.filesystem, name, []byte(tc.worktree), 0o644))
			}

			assert.Equal(t, tc.want, keepsCRLFOf(t, w, tc.path))
		})
	}
}

// A config loader that does not provide attributes files, such as the
// static and the empty one, leaves no host file to read, and a storage
// of any kind reads them through the loader that does.
func TestCheckinAttributesOfTheConfigLoader(t *testing.T) { //nolint:paralleltest // modifies global plugin state
	home := filepath.Join(string(filepath.Separator), "home", "u")
	hostFiles := func(t *testing.T) billy.Filesystem {
		t.Helper()
		host := memfs.New()
		require.NoError(t, util.WriteFile(host, filepath.Join(home, ".config", "git", "attributes"), []byte("*.f -text\n"), 0o644))
		require.NoError(t, util.WriteFile(host, filepath.Join(home, ".gitconfig"), []byte("[filter \"f\"]\n\tclean = cat\n[attr]\n\ttree = HEAD\n"), 0o644))
		return host
	}
	storages := map[string]func() storage.Storer{
		"memory":     func() storage.Storer { return memory.NewStorage() },
		"filesystem": func() storage.Storer { return filesystem.NewStorage(memfs.New(), cache.NewObjectLRUDefault()) },
	}

	for name, newStorer := range storages { //nolint:paralleltest // modifies global plugin state
		t.Run(name, func(t *testing.T) {
			w := attributesWorktree(t, hostFiles(t), newStorer())
			require.NoError(t, util.WriteFile(w.filesystem, ".gitattributes", []byte("a.g filter=f\n"), 0o644))

			assert.True(t, keepsCRLFOf(t, w, "a.f"), "the global attributes file")
			assert.True(t, keepsCRLFOf(t, w, "a.g"), "filter of the global configuration")

			testconfig.RegisterSource(xconfig.NewStatic(*config.NewConfig(), *config.NewConfig()))
			assert.False(t, keepsCRLFOf(t, w, "a.f"), "a static loader provides no attributes file")
			testconfig.RegisterSource(xconfig.NewEmpty())
			assert.False(t, keepsCRLFOf(t, w, "a.f"), "an empty loader provides no attributes file")
		})
	}
}

func TestScopedConfigsCarryTheGlobalConfiguration(t *testing.T) { //nolint:paralleltest // modifies global plugin state
	global := config.NewConfig()
	global.Raw.SetOption("filter", "f", "clean", "cat")
	global.Raw.SetOption("attr", "", "tree", "HEAD")
	testconfig.Register(*global, *config.NewConfig())
	t.Cleanup(registerTestConfigLoader)

	cfgs, files, err := scopedConfigs(config.NewConfig())
	require.NoError(t, err)
	require.Len(t, cfgs, 3)
	assert.Nil(t, files)

	clean, ok := rawOption(cfgs, "filter", "f", "clean")
	assert.True(t, ok)
	assert.Equal(t, "cat", clean)
	tree, ok := rawOption(cfgs, "attr", "", "tree")
	assert.True(t, ok)
	assert.Equal(t, "HEAD", tree)
}

// A configuration that cannot be read fails the reset when a path is checked
// for its attributes, where reading on would drop a filter the file defines
// and let a reset overwrite files. A reset that checks none is not
// affected.
func TestResetFailsOnAnUnreadableGlobalConfiguration(t *testing.T) { //nolint:paralleltest // modifies global plugin state
	home := filepath.Join(string(filepath.Separator), "home", "u")

	for _, tc := range []struct { //nolint:paralleltest // modifies global plugin state
		name, disk string
		wantErr    bool
	}{
		{name: "path that needs its attributes", disk: "x\r\n", wantErr: true},
		{name: "path that holds its content", disk: "x\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := memfs.New()
			fs := memfs.New()
			attributesHost(t, host)
			require.NoError(t, util.WriteFile(host, filepath.Join(home, ".gitconfig"), []byte("[filter \"lfs\"\n"), 0o644))

			r, h := skipWorktreeEntryRepo(t, fs, "s", func(s storer.Storer) (from, to []object.TreeEntry) {
				return []object.TreeEntry{entry(t, s, "s", filemode.Regular, "x\n")},
					[]object.TreeEntry{entry(t, s, "s", filemode.Regular, "y\n")}
			})
			cfg, err := r.Config()
			require.NoError(t, err)
			cfg.Core.AutoCRLF = "true"
			require.NoError(t, r.Storer.SetConfig(cfg))
			require.NoError(t, util.WriteFile(fs, "s", []byte(tc.disk), 0o644))
			w, err := r.Worktree()
			require.NoError(t, err)

			err = w.Reset(&ResetOptions{Commit: h, Mode: HardReset})
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrLocalChanges)
			require.ErrorContains(t, err, "global configuration")

			body, err := util.ReadFile(fs, "s")
			require.NoError(t, err)
			assert.Equal(t, tc.disk, string(body))
		})
	}
}

// A global attributes file name that cannot be expanded fails the reset, even
// with ":(optional)", where reading on would drop the attributes it names.
func TestCheckinAttributesFailOnAGlobalFileThatCannotBeExpanded(t *testing.T) { //nolint:paralleltest // modifies global plugin state
	home := filepath.Join(string(filepath.Separator), "home", "u")

	for _, configured := range []string{ //nolint:paralleltest // modifies global plugin state
		"~no-such-user-here/attrs",
		":(optional)~no-such-user-here/attrs",
	} {
		t.Run(configured, func(t *testing.T) {
			host := memfs.New()
			w := attributesWorktree(t, host, memory.NewStorage())
			require.NoError(t, util.WriteFile(host, filepath.Join(home, ".gitconfig"), []byte("[core]\n\tattributesFile = "+configured+"\n"), 0o644))
			cfg, err := w.r.Config()
			require.NoError(t, err)

			_, err = lazyCheckinAttributes(w, nil, cfg).keepsCRLF("a.f")
			require.ErrorContains(t, err, "failed to expand user dir")
		})
	}
}

// A source may leave a scope without a file, and an optional name then
// has none to find.
func TestCheckinAttributesOfASourceWithoutFiles(t *testing.T) { //nolint:paralleltest // modifies global plugin state
	w := attributesWorktree(t, memfs.New(), memory.NewStorage())
	testconfig.RegisterSource(noAttributesFiles{xconfig.NewEmpty()})
	t.Cleanup(registerTestConfigLoader)
	cfg := config.NewConfig()
	cfg.Raw.SetOption("core", "", "attributesfile", ":(optional)/abs/attrs")

	keeps, err := lazyCheckinAttributes(w, nil, cfg).keepsCRLF("a.f")
	require.NoError(t, err)
	assert.False(t, keeps)
}

type noAttributesFiles struct{ plugin.ConfigSource }

func (noAttributesFiles) AttributesFile(config.Scope, string) (billy.Basic, string, error) {
	return nil, "", nil
}

// A relative core.attributesFile is read from the top of the worktree, even
// when it leaves it, by .. or by a symlink, which the worktree's filesystem
// refuses.
func TestCheckinAttributesReadFilesOutsideTheWorktree(t *testing.T) {
	for _, tc := range []struct {
		name, configured string
		symlink          bool
	}{
		{name: "parent directory", configured: "../outside/attrs"},
		{name: "optional parent directory", configured: ":(optional)../outside/attrs"},
		{name: "symlink to a directory", configured: "link/attrs", symlink: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "wt")
			outside := filepath.Join(dir, "outside")
			require.NoError(t, os.MkdirAll(outside, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(outside, "attrs"), []byte("*.f -text\n"), 0o644))
			if tc.symlink {
				require.NoError(t, os.MkdirAll(root, 0o755))
				if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
					t.Skipf("cannot create a symlink: %v", err)
				}
			}
			gitconfig := filepath.Join(dir, "gitconfig")
			require.NoError(t, os.WriteFile(gitconfig, []byte("[core]\n\tattributesFile = "+tc.configured+"\n"), 0o644))

			t.Setenv("GIT_CONFIG_GLOBAL", gitconfig)
			t.Setenv("GIT_CONFIG_SYSTEM", "")
			t.Setenv("GIT_ATTR_NOSYSTEM", "1")
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "xdg"))
			t.Setenv("GIT_ATTR_SOURCE", "")
			require.NoError(t, os.Unsetenv("GIT_ATTR_SOURCE"))
			testconfig.RegisterSource(xconfig.NewAuto())
			t.Cleanup(registerTestConfigLoader)

			r, err := PlainInit(root, false)
			require.NoError(t, err)
			w, err := r.Worktree()
			require.NoError(t, err)

			assert.True(t, keepsCRLFOf(t, w, "a.f"))
		})
	}
}

// A relative core.attributesFile is read from the top of the worktree as
// the host resolves it: a name below a file, or through a link that goes
// nowhere, is not the cleaned path, and only a missing file is skipped by
// ":(optional)", where any other error fails the reset.
func TestCheckinAttributesResolveFilesLikeTheHost(t *testing.T) {
	optionalBelowAFileErr, optionalBelowAFile := "not a directory", false
	if runtime.GOOS == "windows" {
		optionalBelowAFileErr, optionalBelowAFile = "", true
	}
	for _, tc := range []struct {
		name, configured string
		wantErr          string
		want             bool
	}{
		{name: "optional below a file", configured: ":(optional)f/attrs", wantErr: optionalBelowAFileErr, want: optionalBelowAFile},
		{name: "below a file", configured: "f/attrs"},
		{name: "optional missing", configured: ":(optional)missing", want: true},
		{name: "parent of a link", configured: "link/../attrs"},
		{name: "optional parent of a link", configured: ":(optional)link/../attrs", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "wt")
			require.NoError(t, os.MkdirAll(root, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "f"), nil, 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(root, "attrs"), []byte("*.f -text\n"), 0o644))
			if err := os.Symlink(filepath.Join("far", "deep"), filepath.Join(root, "link")); err != nil {
				t.Skipf("cannot create a symlink: %v", err)
			}
			xdg := filepath.Join(dir, "xdg")
			require.NoError(t, os.MkdirAll(filepath.Join(xdg, "git"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(xdg, "git", "attributes"), []byte("*.f -text\n"), 0o644))
			gitconfig := filepath.Join(dir, "gitconfig")
			require.NoError(t, os.WriteFile(gitconfig, []byte("[core]\n\tattributesFile = "+tc.configured+"\n"), 0o644))

			t.Setenv("GIT_CONFIG_GLOBAL", gitconfig)
			t.Setenv("GIT_CONFIG_SYSTEM", "")
			t.Setenv("GIT_ATTR_NOSYSTEM", "1")
			t.Setenv("XDG_CONFIG_HOME", xdg)
			t.Setenv("GIT_ATTR_SOURCE", "")
			require.NoError(t, os.Unsetenv("GIT_ATTR_SOURCE"))
			testconfig.RegisterSource(xconfig.NewAuto())
			t.Cleanup(registerTestConfigLoader)

			r, err := PlainInit(root, false)
			require.NoError(t, err)
			w, err := r.Worktree()
			require.NoError(t, err)
			cfg, err := r.Config()
			require.NoError(t, err)

			keeps, err := lazyCheckinAttributes(w, nil, cfg).keepsCRLF("a.f")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, keeps)
		})
	}
}

// A source that names a file without a filesystem to read it from has
// none to read.
func TestCheckinAttributesOfASourceWithoutAFilesystem(t *testing.T) { //nolint:paralleltest // modifies global plugin state
	w := attributesWorktree(t, memfs.New(), memory.NewStorage())
	testconfig.RegisterSource(namedWithoutFilesystem{xconfig.NewEmpty()})
	t.Cleanup(registerTestConfigLoader)

	assert.False(t, keepsCRLFOf(t, w, "a.f"))
}

type namedWithoutFilesystem struct{ plugin.ConfigSource }

func (namedWithoutFilesystem) AttributesFile(config.Scope, string) (billy.Basic, string, error) {
	return nil, "attributes", nil
}

func TestParseBool(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]bool{
		"1": true, "true": true, "yes": true, "ON": true, "0x1": true, "1k": true, "2M": true, "-1": true, "010": true,
		"0": false, "false": false, "no": false, "": false, "0x0": false, "0k": false, "0b1": false, "1_0": false, "x": false,
	} {
		assert.Equal(t, want, parseBool(value), value)
	}
}

// A tree of attributes named by GIT_ATTR_SOURCE, even an empty name, is one
// go-git does not read.
func TestCheckinAttributesWithAnAttributesSource(t *testing.T) {
	w := attributesWorktree(t, memfs.New(), memory.NewStorage())

	assert.False(t, keepsCRLFOf(t, w, "a.txt"))

	t.Setenv("GIT_ATTR_SOURCE", "HEAD")
	assert.True(t, keepsCRLFOf(t, w, "a.txt"))

	t.Setenv("GIT_ATTR_SOURCE", "")
	assert.True(t, keepsCRLFOf(t, w, "a.txt"))
}

func largeAttributesWorktree(t testing.TB, lines int) *Worktree {
	t.Helper()

	var attrs strings.Builder
	for i := range lines {
		fmt.Fprintf(&attrs, "pattern%d.txt -diff\n", i)
	}
	attrs.WriteString("*.bin -text\n")

	r, err := Init(memory.NewStorage(), WithWorkTree(memfs.New()))
	require.NoError(t, err)
	w, err := r.Worktree()
	require.NoError(t, err)
	require.NoError(t, util.WriteFile(w.filesystem, attributesFileName, []byte(attrs.String()), 0o644))
	return w
}

func TestCheckinAttributesCopyALargeFileOnceForManyPaths(t *testing.T) { //nolint:paralleltest // reads process-wide allocation counters
	const lines, directories = 20000, 20
	w := largeAttributesWorktree(t, lines)
	attrs := newCheckinAttributes(w, nil, config.NewConfig())
	keeps, err := attrs.keepsCRLF("dir0/a.bin")
	require.NoError(t, err)
	require.True(t, keeps)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 1; i < directories; i++ {
		keeps, err := attrs.keepsCRLF(fmt.Sprintf("dir%d/a.bin", i))
		require.NoError(t, err)
		require.True(t, keeps)
	}
	runtime.ReadMemStats(&after)

	oneCopy := uint64(lines) * uint64(reflect.TypeFor[gitattributes.MatchAttribute]().Size())
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, oneCopy)
}

func TestCheckinAttributesOfADirectoryApplyOnlyBelowIt(t *testing.T) {
	t.Parallel()

	w := largeAttributesWorktree(t, 0)
	require.NoError(t, util.WriteFile(w.filesystem, "sub/.gitattributes", []byte("*.txt -text\n"), 0o644))
	attrs := newCheckinAttributes(w, nil, config.NewConfig())

	for name, want := range map[string]bool{
		"a.txt":          false,
		"other/a.txt":    false,
		"sub/a.txt":      true,
		"sub/deep/a.txt": true,
		"sub/a.bin":      true,
		"other/a.bin":    true,
	} {
		keeps, err := attrs.keepsCRLF(name)
		require.NoError(t, err)
		assert.Equal(t, want, keeps, name)
	}
}

func BenchmarkCheckinAttributesKeepsCRLF(b *testing.B) {
	for _, lines := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("lines=%d", lines), func(b *testing.B) {
			w := largeAttributesWorktree(b, lines)
			attrs := newCheckinAttributes(w, nil, config.NewConfig())
			names := make([]string, 64)
			for i := range names {
				names[i] = fmt.Sprintf("dir%d/a.bin", i)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; b.Loop(); i++ {
				if _, err := attrs.keepsCRLF(names[i%len(names)]); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
