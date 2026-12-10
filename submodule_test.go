package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/util"
	fixtures "github.com/go-git/go-git-fixtures/v6"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/internal/pathutil"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/format/index"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/filesystem/dotgit"
	"github.com/go-git/go-git/v6/storage/memory"
)

func TestSubmoduleInit(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm := namedSubmodule(t, wt, primaryFixtureSubmoduleName(f))

		require.False(t, sm.initialized)
		require.NoError(t, sm.Init())
		require.True(t, sm.initialized)

		cfg, err := r.Config()
		require.NoError(t, err)

		require.Len(t, cfg.Submodules, 1)
		require.NotNil(t, cfg.Submodules[primaryFixtureSubmoduleName(f)])

		status, err := sm.Status()
		require.NoError(t, err)
		require.False(t, status.IsClean())
	})
}

func TestSubmoduleUpdate(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		if testing.Short() {
			t.Skip("skipping test in short mode.")
		}

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm := namedSubmodule(t, wt, primaryFixtureSubmoduleName(f))
		require.NoError(t, sm.Update(&SubmoduleUpdateOptions{Init: true}))

		subRepo, err := sm.Repository()
		require.NoError(t, err)
		defer subRepo.Close()

		ref, err := subRepo.Reference(plumbing.HEAD, true)
		require.NoError(t, err)
		require.Equal(t, submoduleHashFromIndex(t, r, primaryFixtureSubmoduleName(f)), ref.Hash())

		status, err := sm.Status()
		require.NoError(t, err)
		require.True(t, status.IsClean())
	})
}

func TestSubmoduleRepositoryWithoutInit(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm := namedSubmodule(t, wt, primaryFixtureSubmoduleName(f))

		subRepo, err := sm.Repository()
		require.ErrorIs(t, err, ErrSubmoduleNotInitialized)
		require.Nil(t, subRepo)
	})
}

func TestSubmoduleUpdateWithoutInit(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm := namedSubmodule(t, wt, primaryFixtureSubmoduleName(f))
		err := sm.Update(&SubmoduleUpdateOptions{})
		require.ErrorIs(t, err, ErrSubmoduleNotInitialized)
	})
}

func TestSubmoduleUpdateWithNotFetch(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm := namedSubmodule(t, wt, primaryFixtureSubmoduleName(f))
		err := sm.Update(&SubmoduleUpdateOptions{
			Init:    true,
			NoFetch: true,
		})

		require.ErrorIs(t, err, plumbing.ErrObjectNotFound)
	})
}

func TestSubmoduleUpdateWithRecursion(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		if testing.Short() {
			t.Skip("skipping test in short mode.")
		}

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm := namedSubmodule(t, wt, "itself")
		err := sm.Update(&SubmoduleUpdateOptions{
			Init:              true,
			RecurseSubmodules: 2,
		})
		require.NoError(t, err)

		fs := wt.filesystem
		_, err = fs.Stat(fs.Join("itself", primaryFixtureSubmoduleName(f), "LICENSE"))
		require.NoError(t, err)
	})
}

func TestSubmoduleUpdateWithInitAndUpdate(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		if testing.Short() {
			t.Skip("skipping test in short mode.")
		}

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm := namedSubmodule(t, wt, primaryFixtureSubmoduleName(f))
		require.NoError(t, sm.Update(&SubmoduleUpdateOptions{Init: true}))

		subRepo, err := sm.Repository()
		require.NoError(t, err)
		defer subRepo.Close()

		log, err := subRepo.Log(&LogOptions{})
		require.NoError(t, err)

		_, err = log.Next()
		require.NoError(t, err)

		previousCommit, err := log.Next()
		require.NoError(t, err)

		subWorktree, err := subRepo.Worktree()
		require.NoError(t, err)
		require.NoError(t, subWorktree.Reset(&ResetOptions{Mode: HardReset}))

		idx, err := r.Storer.Index()
		require.NoError(t, err)

		previousHash := previousCommit.Hash
		for i, entry := range idx.Entries {
			if entry.Name == primaryFixtureSubmoduleName(f) {
				entry.Hash = previousHash
				idx.Entries[i] = entry
			}
		}

		require.NoError(t, r.Storer.SetIndex(idx))
		require.NoError(t, sm.Update(&SubmoduleUpdateOptions{}))

		ref, err := subRepo.Reference(plumbing.HEAD, true)
		require.NoError(t, err)
		require.Equal(t, previousHash, ref.Hash())
	})
}

func TestSubmodulesInit(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm, err := wt.Submodules()
		require.NoError(t, err)
		require.NoError(t, sm.Init())

		sm, err = wt.Submodules()
		require.NoError(t, err)

		for _, m := range sm {
			require.True(t, m.initialized)
		}
	})
}

func TestGitSubmodulesSymlink(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		// Plant the malicious symlink directly on the inner filesystem.
		// The worktreeFilesystem wrapper's Symlink rejects .gitmodules
		// link names by design (see validSymlinkName); the read-side
		// detection in readGitmodulesFile is the layer being exercised
		// here, so the setup goes through the unwrapped billy.Filesystem.
		fs := wt.Filesystem()
		file, err := fs.Create("badfile")
		require.NoError(t, err)
		require.NoError(t, file.Close())

		require.NoError(t, fs.Remove(gitmodulesFile))
		require.NoError(t, fs.Symlink("badfile", gitmodulesFile))

		_, err = wt.Submodules()
		require.ErrorIs(t, err, ErrGitModulesSymlink)
	})
}

func TestSubmodulesStatus(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm, err := wt.Submodules()
		require.NoError(t, err)

		status, err := sm.Status()
		require.NoError(t, err)
		require.Len(t, status, 2)
	})
}

func TestSubmoduleStatusDoesNotInitializeUnclonedSubmodule(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm := namedSubmodule(t, wt, primaryFixtureSubmoduleName(f))
		require.NoError(t, sm.Init())

		status, err := sm.Status()
		require.NoError(t, err)
		require.Equal(t, sm.c.Path, status.Path)
		require.Equal(t, submoduleHashFromIndex(t, r, sm.c.Name), status.Expected)
		require.True(t, status.Current.IsZero())

		_, err = wt.Status()
		require.NoError(t, err)

		_, err = os.Stat(filepath.Join(wt.Filesystem().Root(), sm.c.Path, ".git"))
		require.ErrorIs(t, err, os.ErrNotExist)

		_, err = os.Stat(filepath.Join(wt.Filesystem().Root(), ".git", "modules", sm.c.Name))
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestSubmodulesUpdateContext(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		if testing.Short() {
			t.Skip("skipping test in short mode.")
		}

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm, err := wt.Submodules()
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err = sm.UpdateContext(ctx, &SubmoduleUpdateOptions{Init: true})
		require.Error(t, err)
	})
}

// newRepoWithStaleGitmodulesEntry creates a repository whose .gitmodules
// declares a submodule with no corresponding entry in the index, as left
// behind when a submodule is removed with `git rm` but its .gitmodules
// section is not deleted.
func newRepoWithStaleGitmodulesEntry(t *testing.T) (string, *Repository) {
	t.Helper()

	dir := t.TempDir()
	r, err := PlainInit(dir, false)
	require.NoError(t, err)

	wt, err := r.Worktree()
	require.NoError(t, err)

	gitmodules := "[submodule \"ghost\"]\n\tpath = ghost\n\turl = https://example.com/ghost.git\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitmodules"), []byte(gitmodules), 0o644))

	_, err = wt.Add(".gitmodules")
	require.NoError(t, err)
	_, err = wt.Commit("stale .gitmodules entry", &CommitOptions{Author: defaultSignature()})
	require.NoError(t, err)

	return dir, r
}

func TestSubmodulesExcludesEntryMissingFromIndex(t *testing.T) {
	t.Parallel()

	_, r := newRepoWithStaleGitmodulesEntry(t)
	defer func() { _ = r.Close() }()

	wt, err := r.Worktree()
	require.NoError(t, err)

	// A .gitmodules section without a gitlink in the index is not a
	// submodule as far as git is concerned: git submodule status, init
	// and update all skip it, so Submodules must not return it.
	sm, err := wt.Submodules()
	require.NoError(t, err)
	require.Empty(t, sm)

	require.NoError(t, sm.Update(&SubmoduleUpdateOptions{Init: true}))

	// The excluded entry must not have been initialized into .git/config.
	cfg, err := r.Config()
	require.NoError(t, err)
	require.NotContains(t, cfg.Submodules, "ghost")
}

func TestSubmoduleEntryMissingFromIndexIsNotFound(t *testing.T) {
	t.Parallel()

	_, r := newRepoWithStaleGitmodulesEntry(t)
	defer func() { _ = r.Close() }()

	wt, err := r.Worktree()
	require.NoError(t, err)

	_, err = wt.Submodule("ghost")
	require.ErrorIs(t, err, ErrSubmoduleNotFound)
}

// Git only considers a .gitmodules section a submodule when the index
// records a gitlink (mode 160000) at its path. An entry whose path holds
// any other mode, or no entry at all, is left out of Submodules.
func TestSubmodulesRequiresGitlinkInIndex(t *testing.T) {
	t.Parallel()

	fs := memfs.New()
	r, err := Init(memory.NewStorage(), WithWorkTree(fs))
	require.NoError(t, err)

	wt, err := r.Worktree()
	require.NoError(t, err)

	gitmodules := "[submodule \"real\"]\n\tpath = real\n\turl = https://example.com/real.git\n" +
		"[submodule \"replaced\"]\n\tpath = replaced\n\turl = https://example.com/replaced.git\n" +
		"[submodule \"ghost\"]\n\tpath = ghost\n\turl = https://example.com/ghost.git\n"
	require.NoError(t, util.WriteFile(fs, ".gitmodules", []byte(gitmodules), 0o644))
	require.NoError(t, util.WriteFile(fs, "f", []byte("x\n"), 0o644))

	_, err = wt.Add(".gitmodules")
	require.NoError(t, err)
	_, err = wt.Add("f")
	require.NoError(t, err)
	_, err = wt.Commit("submodules", &CommitOptions{Author: defaultSignature()})
	require.NoError(t, err)

	idx, err := r.Storer.Index()
	require.NoError(t, err)
	idx.Entries = append(idx.Entries,
		&index.Entry{Name: "real", Hash: plumbing.NewHash("1111111111111111111111111111111111111111"), Mode: filemode.Submodule},
		// A regular file now sits where a submodule used to be.
		&index.Entry{Name: "replaced", Hash: plumbing.NewHash("2222222222222222222222222222222222222222"), Mode: filemode.Regular},
	)
	require.NoError(t, r.Storer.SetIndex(idx))

	subs, err := wt.Submodules()
	require.NoError(t, err)
	require.Len(t, subs, 1)
	require.Equal(t, "real", subs[0].Config().Name)
}

func TestCloneRecurseSubmodulesSkipsEntryMissingFromIndex(t *testing.T) {
	t.Parallel()

	dir, r := newRepoWithStaleGitmodulesEntry(t)
	defer func() { _ = r.Close() }()

	clone, err := PlainClone(t.TempDir(), &CloneOptions{
		URL:               dir,
		RecurseSubmodules: DefaultSubmoduleRecursionDepth,
	})
	require.NoError(t, err)
	defer func() { _ = clone.Close() }()
}

func TestSubmodulesUpdateWithStaleGitmodulesEntry(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		if testing.Short() {
			t.Skip("skipping test in short mode.")
		}

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		// Append a stale entry alongside the fixture's real submodules.
		file, err := wt.Filesystem().OpenFile(".gitmodules", os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = file.Write([]byte("[submodule \"ghost\"]\n\tpath = ghost\n\turl = https://example.com/ghost.git\n"))
		require.NoError(t, err)
		require.NoError(t, file.Close())

		sm, err := wt.Submodules()
		require.NoError(t, err)

		require.NoError(t, sm.Update(&SubmoduleUpdateOptions{Init: true}))

		// The real submodule must still have been updated.
		realSub := namedSubmodule(t, wt, primaryFixtureSubmoduleName(f))
		subRepo, err := realSub.Repository()
		require.NoError(t, err)
		defer subRepo.Close()

		ref, err := subRepo.Reference(plumbing.HEAD, true)
		require.NoError(t, err)
		require.Equal(t, submoduleHashFromIndex(t, r, primaryFixtureSubmoduleName(f)), ref.Hash())
	})
}

func TestSubmodulesFetchDepth(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		if testing.Short() {
			t.Skip("skipping test in short mode.")
		}

		r, wt := cloneFixture(t, f)
		defer func() { _ = r.Close() }()

		sm := namedSubmodule(t, wt, primaryFixtureSubmoduleName(f))
		require.NoError(t, sm.Update(&SubmoduleUpdateOptions{
			Init:  true,
			Depth: 1,
		}))

		subRepo, err := sm.Repository()
		require.NoError(t, err)
		defer subRepo.Close()

		lr, err := subRepo.Log(&LogOptions{})
		require.NoError(t, err)

		commitCount := 0
		for _, err := lr.Next(); err == nil; _, err = lr.Next() {
			commitCount++
		}
		require.NoError(t, err)
		require.Equal(t, 1, commitCount)
	})
}

func TestSubmoduleParseScp(t *testing.T) {
	t.Parallel()

	fixtures.ByTag("submodule").Run(t, func(t *testing.T, _ *fixtures.Fixture) {
		t.Parallel()

		repo := &Repository{
			Storer: memory.NewStorage(),
			wt:     memfs.New(),
		}
		worktree := &Worktree{
			filesystem: newWorktreeFilesystem(memfs.New(), true, true),
			r:          repo,
		}
		submodule := &Submodule{
			initialized: true,
			w:           worktree,
		}

		submodule.c = &config.Submodule{
			Name: "submodule_repo",
			Path: "deps/submodule_repo",
			URL:  "git@github.com:username/submodule_repo",
		}

		subRepo, err := submodule.Repository()
		require.NoError(t, err)
		defer func() { _ = subRepo.Close() }()
	})
}

func TestDefaultRemote(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name      string
		remotes   map[string]string // remote name → URL
		branches  map[string]string // branch name → branch.<name>.remote value
		head      *plumbing.Reference
		want      string // expected remote name
		wantErrIn string // substring required in error message; "" means no error
	}

	hashRef := plumbing.NewHashReference(plumbing.HEAD, plumbing.NewHash("0000000000000000000000000000000000000001"))
	mainSym := plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName("main"))
	tagSym := plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.ReferenceName("refs/tags/v1"))

	cases := []testCase{
		{
			name:     "branch-override-wins",
			remotes:  map[string]string{"origin": "file:///o", "upstream": "file:///u"},
			branches: map[string]string{"main": "upstream"},
			head:     mainSym,
			want:     "upstream",
		},
		{
			name:      "branch-override-with-bogus-remote",
			remotes:   map[string]string{"origin": "file:///o", "upstream": "file:///u"},
			branches:  map[string]string{"main": "bogus"},
			head:      mainSym,
			wantErrIn: `remote "bogus" not found`,
		},
		{
			name:    "single-remote-wins-over-origin-fallback",
			remotes: map[string]string{"upstream": "file:///u"},
			head:    hashRef,
			want:    "upstream",
		},
		{
			name:     "single-remote-with-empty-branch-remote",
			remotes:  map[string]string{"upstream": "file:///u"},
			branches: map[string]string{"main": ""},
			head:     mainSym,
			want:     "upstream",
		},
		{
			name:    "origin-fallback-among-multiple",
			remotes: map[string]string{"origin": "file:///o", "upstream": "file:///u"},
			head:    hashRef,
			want:    "origin",
		},
		{
			name:      "origin-fallback-not-present",
			remotes:   map[string]string{"upstream": "file:///u", "fork": "file:///f"},
			head:      hashRef,
			wantErrIn: `remote "origin" not found`,
		},
		{
			name:      "no-remotes",
			wantErrIn: `remote "origin" not found`,
		},
		{
			name:     "unborn-branch",
			remotes:  map[string]string{"origin": "file:///o", "upstream": "file:///u"},
			branches: map[string]string{"main": "upstream"},
			head:     mainSym,
			want:     "upstream",
		},
		{
			name:    "head-on-tag-falls-through",
			remotes: map[string]string{"origin": "file:///o", "upstream": "file:///u"},
			head:    tagSym,
			want:    "origin",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := &Repository{Storer: memory.NewStorage()}
			cfg, err := r.Config()
			require.NoError(t, err)
			for name, url := range tc.remotes {
				cfg.Remotes[name] = &config.RemoteConfig{
					Name: name,
					URLs: []string{url},
				}
			}
			for name, remote := range tc.branches {
				cfg.Branches[name] = &config.Branch{Name: name, Remote: remote}
			}
			require.NoError(t, r.Storer.SetConfig(cfg))

			if tc.head != nil {
				require.NoError(t, r.Storer.SetReference(tc.head))
			}

			got, err := defaultRemote(r)
			if tc.wantErrIn != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErrIn)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got.Name)
		})
	}
}

func TestSubmoduleRelativeURLPicksOrigin(t *testing.T) {
	t.Parallel()

	// Two remotes plus a relative submodule URL. With the prior code,
	// remotes[0] from map iteration could be either origin or upstream;
	// the resolved submodule URL therefore differed across runs. Loop
	// 20× to exercise different map orderings within a single test run
	// — every iteration must resolve against origin.
	for i := range 20 {
		parent := &Repository{
			Storer: memory.NewStorage(),
			wt:     memfs.New(),
		}
		cfg, err := parent.Config()
		require.NoError(t, err)
		cfg.Remotes["origin"] = &config.RemoteConfig{
			Name: "origin",
			URLs: []string{"file:///parent/origin"},
		}
		cfg.Remotes["upstream"] = &config.RemoteConfig{
			Name: "upstream",
			URLs: []string{"file:///parent/upstream"},
		}
		require.NoError(t, parent.Storer.SetConfig(cfg))

		sub := &Submodule{
			initialized: true,
			w:           &Worktree{filesystem: newWorktreeFilesystem(memfs.New(), true, true), r: parent},
			c: &config.Submodule{
				Name: "child",
				Path: "child",
				URL:  "../child",
			},
		}

		subRepo, err := sub.Repository()
		require.NoError(t, err, "iteration %d", i)
		defer func() { _ = subRepo.Close() }()

		remotes, err := subRepo.Remotes()
		require.NoError(t, err)
		require.Len(t, remotes, 1, "iteration %d", i)
		require.Equal(t,
			"file:///parent/child",
			remotes[0].Config().URLs[0],
			"iteration %d: expected URL resolved against origin", i,
		)
	}
}

func TestSubmoduleRelativeURLRemoteWithoutURLs(t *testing.T) {
	t.Parallel()

	// Defense in depth: a relative submodule URL must be joined onto
	// the chosen parent remote. If that remote has no configured URL,
	// earlier code panicked on `base.URLs[0]`. Mutating the in-memory
	// config directly bypasses SetConfig's validation, mirroring the
	// on-disk case where a `[remote "origin"]` section with no
	// `url =` entry could be loaded.
	parent := &Repository{
		Storer: memory.NewStorage(),
		wt:     memfs.New(),
	}
	cfg, err := parent.Config()
	require.NoError(t, err)
	cfg.Remotes["origin"] = &config.RemoteConfig{Name: "origin", URLs: nil}

	sub := &Submodule{
		initialized: true,
		w:           &Worktree{filesystem: newWorktreeFilesystem(memfs.New(), defaultProtectNTFS(), defaultProtectHFS()), r: parent},
		c: &config.Submodule{
			Name: "child",
			Path: "child",
			URL:  "../child",
		},
	}

	subRepo, err := sub.Repository()
	require.Error(t, err)
	require.Nil(t, subRepo)
	require.ErrorContains(t, err, `remote "origin" has no configured URL`)
}

func submoduleHashFromIndex(t *testing.T, r *Repository, name string) plumbing.Hash {
	t.Helper()

	idx, err := r.Storer.Index()
	require.NoError(t, err)

	for _, entry := range idx.Entries {
		if entry.Name == name {
			return entry.Hash
		}
	}

	t.Fatalf("submodule %q not found in index", name)
	return plumbing.ZeroHash
}

func primaryFixtureSubmoduleName(f *fixtures.Fixture) string {
	if f.ObjectFormat == "sha256" {
		return "sha256-basic"
	}

	return "basic"
}

// newSubmoduleForRelativeURL constructs an in-memory Repository with
// the given parent remote URL configured as origin, plus a Submodule
// whose configured URL is the given submoduleURL. Pass parentRemoteURL
// = "" to omit the origin remote entirely.
func newSubmoduleForRelativeURL(t *testing.T, parentRemoteURL, submoduleName, submoduleURL string) *Submodule {
	t.Helper()

	repo := &Repository{
		Storer: memory.NewStorage(),
		wt:     memfs.New(),
	}
	if parentRemoteURL != "" {
		_, err := repo.CreateRemote(&config.RemoteConfig{
			Name: DefaultRemoteName,
			URLs: []string{parentRemoteURL},
		})
		require.NoError(t, err)
	}
	worktree := &Worktree{
		filesystem: newWorktreeFilesystem(memfs.New(), true, true),
		r:          repo,
	}
	return &Submodule{
		initialized: true,
		c: &config.Submodule{
			Name: submoduleName,
			Path: submoduleName,
			URL:  submoduleURL,
		},
		w: worktree,
	}
}

func TestSubmoduleRepositoryURLResolution(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		parentURL    string
		submoduleURL string
		wantRemote   string
		wantErr      string
	}{
		{
			name:         "relative URL against HTTPS parent",
			parentURL:    "https://example.invalid/group/proj.git",
			submoduleURL: "../X.git",
			wantRemote:   "https://example.invalid/group/X.git",
		},
		{
			name:         "relative URL against SSH parent",
			parentURL:    "ssh://git@example.invalid/group/proj.git",
			submoduleURL: "../X.git",
			wantRemote:   "ssh://git@example.invalid/group/X.git",
		},
		{
			name:         "relative URL with deep traversal",
			parentURL:    "https://example.invalid/group/proj.git",
			submoduleURL: "../../org/X.git",
			wantRemote:   "https://example.invalid/org/X.git",
		},
		{
			name:         "absolute local URL preserved",
			submoduleURL: "/abs/path/X.git",
			wantRemote:   "file:///abs/path/X.git",
		},
		{
			name:         "relative URL with no parent remote",
			submoduleURL: "../X.git",
			wantErr:      `resolving relative submodule URL: remote "origin" not found`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sm := newSubmoduleForRelativeURL(t, tc.parentURL, "basic", tc.submoduleURL)

			r, err := sm.Repository()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			defer func() { _ = r.Close() }()

			remotes, err := r.Remotes()
			require.NoError(t, err)
			require.Len(t, remotes, 1)
			require.Equal(t, tc.wantRemote, remotes[0].Config().URLs[0])
		})
	}
}

// TestSubmoduleRepositoryRejectsEscapingName covers the storage-layer
// defence against submodule name path traversal. Constructing a
// Submodule with `Name = ".."` programmatically (bypassing the
// .gitmodules parser) must not result in `Repository()` opening a
// storer rooted in the parent's `.git/` directory, and must leave the
// parent's HEAD reference untouched.
func TestSubmoduleRepositoryRejectsEscapingName(t *testing.T) {
	t.Parallel()

	dotfs := memfs.New()
	wtfs := memfs.New()
	storer := filesystem.NewStorage(dotfs, cache.NewObjectLRUDefault())
	r, err := Init(storer, WithWorkTree(wtfs))
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	wt, err := r.Worktree()
	require.NoError(t, err)

	headBefore, err := storer.Reference(plumbing.HEAD)
	require.NoError(t, err)

	sm := &Submodule{
		initialized: true,
		c: &config.Submodule{
			Name: "..",
			Path: "deps/x",
			URL:  "https://example.com/",
		},
		w: wt,
	}

	repo, err := sm.Repository()
	require.Error(t, err)
	require.ErrorIs(t, err, dotgit.ErrModuleNameEscape)
	require.Nil(t, repo)

	headAfter, err := storer.Reference(plumbing.HEAD)
	require.NoError(t, err)
	require.Equal(t, headBefore.Target(), headAfter.Target(),
		"parent HEAD must not be overwritten")
}

// Submodule.Repository chroots the submodule worktree to the
// .gitmodules path. A component a filesystem folds to "." resolves
// that chroot to the superproject worktree root, so a submodule
// checkout would write over the superproject's own files. The worktree
// wrapper accepts such a component — an ordinary worktree path may
// carry one — so pathutil.ValidSubmodulePath is the gate.
func TestSubmoduleRepositoryRefusesDotDisguisedPath(t *testing.T) {
	t.Parallel()

	for _, p := range []string{
		".",
		". ",
		". .",
		".:$DATA",
		".::$INDEX_ALLOCATION",
		".\u200c",
		"\u200c.",
		"sub/. ",
		"sub/.\u200c",
	} {
		t.Run(fmt.Sprintf("%q", p), func(t *testing.T) {
			t.Parallel()

			sub := &Submodule{
				initialized: true,
				w: &Worktree{
					filesystem: newWorktreeFilesystem(memfs.New(), true, true),
					r:          &Repository{Storer: memory.NewStorage(), wt: memfs.New()},
				},
				c: &config.Submodule{Name: "child", Path: p, URL: "https://example.com/"},
			}

			subRepo, err := sub.Repository()
			require.ErrorIs(t, err, pathutil.ErrInvalidPath)
			require.Nil(t, subRepo)
		})
	}
}

// The rule above is one component rule, not a widening of the tree
// policy: a run of periods stays a legal submodule path, as it is a
// legal tree entry on POSIX.
//
// A Win32 host is where that stops being the whole story. The worktree
// wrapper refuses a component ending in a period under core.protectNTFS,
// so the chroot fails there for every path carrying one. That is the host
// gate rather than the submodule policy: "..x" spells the same run of
// periods without ending in one, and is accepted on every host.
func TestSubmoduleRepositoryAcceptsPeriodsOnlyPath(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		path string
		// win32 marks a path with a component ending in a period, which
		// Win32ValidPath refuses under core.protectNTFS.
		win32 bool
	}{
		{path: "...", win32: true},
		{path: "....", win32: true},
		{path: "sub/.../x", win32: true},
		{path: "x..", win32: true},
		{path: "..x"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()

			sub := &Submodule{
				initialized: true,
				w: &Worktree{
					filesystem: newWorktreeFilesystem(memfs.New(), true, true),
					r:          &Repository{Storer: memory.NewStorage(), wt: memfs.New()},
				},
				c: &config.Submodule{Name: "child", Path: tc.path, URL: "https://example.com/"},
			}

			subRepo, err := sub.Repository()
			if runtime.GOOS == "windows" && tc.win32 {
				require.ErrorContains(t, err, "core.protectNTFS")
				require.Nil(t, subRepo)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, subRepo)
			t.Cleanup(func() { _ = subRepo.Close() })
		})
	}
}
