package filesystem

import (
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-billy/v6/util"
	fixtures "github.com/go-git/go-git-fixtures/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/go-git/go-git/v6/config"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/storage/filesystem/dotgit"
)

type ConfigSuite struct {
	suite.Suite

	dir  *dotgit.DotGit
	path string
}

func TestConfigSuite(t *testing.T) {
	t.Parallel()
	suite.Run(t, new(ConfigSuite))
}

func (s *ConfigSuite) SetupTest() {
	tmp := s.T().TempDir()
	s.dir = dotgit.New(osfs.New(tmp))
	s.path = tmp
}

func (s *ConfigSuite) TestRemotes() {
	dotgitFs, err := fixtures.Basic().ByTag(".git").One().DotGit()
	s.Require().NoError(err)
	dir := dotgit.New(dotgitFs)
	storer := &ConfigStorage{dir: dir}

	cfg, err := storer.Config()
	s.Require().NoError(err)

	remotes := cfg.Remotes
	s.Len(remotes, 1)
	remote := remotes["origin"]
	s.Equal("origin", remote.Name)
	s.Equal([]string{"https://github.com/git-fixtures/basic"}, remote.URLs)
	s.Equal([]config.RefSpec{config.RefSpec("+refs/heads/*:refs/remotes/origin/*")}, remote.Fetch)
}

func (s *ConfigSuite) TearDownTest() {
	defer os.RemoveAll(s.path)
}

// newDualStorer builds a ConfigStorage backed by a RepositoryFilesystem that
// mirrors a linked-worktree layout:
//
//	commonFs  →  the shared .git/ directory  (holds "config", objects, …)
//	wtFs      →  .git/worktrees/<name>/       (holds "config.worktree", …)
//
// Path routing follows the same rules as a real linked worktree: "config"
// resolves to commonFs and "config.worktree" resolves to wtFs.
func newDualStorer(commonFs, wtFs billy.Filesystem) *ConfigStorage {
	repoFs := dotgit.NewRepositoryFilesystem(wtFs, commonFs)
	return &ConfigStorage{dir: dotgit.New(repoFs)}
}

func TestWorktreeConfigRead(t *testing.T) {
	t.Parallel()

	const baseConfig = "[core]\n\tbare = false\n\tfilemode = true\n" +
		"[extensions]\n\tworktreeConfig = true\n" +
		"[user]\n\tname = base-user\n\temail = base@example.com\n"
	const wtConfig = "[user]\n\tname = wt-user\n"

	t.Run("overlays config.worktree on top of base config", func(t *testing.T) {
		t.Parallel()

		commonFs, wtFs := memfs.New(), memfs.New()
		require.NoError(t, util.WriteFile(commonFs, "config", []byte(baseConfig), 0o644))
		require.NoError(t, util.WriteFile(wtFs, "config.worktree", []byte(wtConfig), 0o644))

		cfg, err := newDualStorer(commonFs, wtFs).Config()
		require.NoError(t, err)

		assert.Equal(t, "wt-user", cfg.User.Name)
		assert.Equal(t, "base@example.com", cfg.User.Email)
		assert.True(t, cfg.Extensions.WorktreeConfig)
	})

	t.Run("returns base config when config.worktree is absent", func(t *testing.T) {
		t.Parallel()

		commonFs, wtFs := memfs.New(), memfs.New()
		require.NoError(t, util.WriteFile(commonFs, "config", []byte(baseConfig), 0o644))

		cfg, err := newDualStorer(commonFs, wtFs).Config()
		require.NoError(t, err)

		assert.Equal(t, "base-user", cfg.User.Name)
		assert.Equal(t, "base@example.com", cfg.User.Email)
		assert.True(t, cfg.Extensions.WorktreeConfig)
	})

	t.Run("ignores config.worktree when extension is disabled", func(t *testing.T) {
		t.Parallel()

		const noExtBase = "[user]\n\tname = base-user\n"

		commonFs, wtFs := memfs.New(), memfs.New()
		require.NoError(t, util.WriteFile(commonFs, "config", []byte(noExtBase), 0o644))
		require.NoError(t, util.WriteFile(wtFs, "config.worktree", []byte(wtConfig), 0o644))

		cfg, err := newDualStorer(commonFs, wtFs).Config()
		require.NoError(t, err)

		assert.Equal(t, "base-user", cfg.User.Name)
		assert.False(t, cfg.Extensions.WorktreeConfig)
	})
}

func TestWorktreeConfigSetConfig(t *testing.T) {
	t.Parallel()

	const baseConfig = "[core]\n\tbare = false\n\tfilemode = true\n" +
		"[extensions]\n\tworktreeConfig = true\n" +
		"[user]\n\tname = base-user\n\temail = base@example.com\n"

	t.Run("no config.worktree: SetConfig writes to base config", func(t *testing.T) {
		t.Parallel()

		commonFs, wtFs := memfs.New(), memfs.New()
		require.NoError(t, util.WriteFile(commonFs, "config", []byte(baseConfig), 0o644))

		cs := newDualStorer(commonFs, wtFs)
		cfg, err := cs.Config()
		require.NoError(t, err)

		cfg.User.Email = "written@example.com"
		require.NoError(t, cs.SetConfig(cfg))

		data, err := util.ReadFile(commonFs, "config")
		require.NoError(t, err)
		assert.Contains(t, string(data), "written@example.com")

		_, err = wtFs.Stat("config.worktree")
		assert.True(t, os.IsNotExist(err), "config.worktree should not be created by SetConfig")
	})

	t.Run("config.worktree exists: SetConfig writes only delta to config.worktree", func(t *testing.T) {
		t.Parallel()

		const existingWTConfig = "[core]\n\tworktree = /old/path\n"

		commonFs, wtFs := memfs.New(), memfs.New()
		require.NoError(t, util.WriteFile(commonFs, "config", []byte(baseConfig), 0o644))
		require.NoError(t, util.WriteFile(wtFs, "config.worktree", []byte(existingWTConfig), 0o644))

		cs := newDualStorer(commonFs, wtFs)
		cfg, err := cs.Config()
		require.NoError(t, err)

		cfg.Core.Worktree = "/new/path"
		cfg.Author.Name = "Worktree Author"

		require.NoError(t, cs.SetConfig(cfg))

		data, err := util.ReadFile(wtFs, "config.worktree")
		require.NoError(t, err)
		wtContent := string(data)

		data, err = util.ReadFile(commonFs, "config")
		require.NoError(t, err)
		baseContent := string(data)

		assert.Contains(t, wtContent, "/new/path", "updated worktree path must be in config.worktree")
		assert.Contains(t, wtContent, "Worktree Author", "new author must be in config.worktree")
		assert.NotContains(t, wtContent, "base-user", "base user.name must not be duplicated in config.worktree")
		assert.NotContains(t, wtContent, "base@example.com", "base user.email must not be duplicated in config.worktree")

		assert.NotContains(t, baseContent, "/new/path", "worktree path must not be in config")
		assert.NotContains(t, baseContent, "Worktree Author", "new author must not be in config")
		assert.Contains(t, baseContent, "base-user", "base user.name must still be in config")
		assert.Contains(t, baseContent, "base@example.com", "base user.email must still be in config")
	})

	t.Run("config.worktree exists: base config is not modified", func(t *testing.T) {
		t.Parallel()

		const existingWTConfig = "[core]\n\tworktree = /old/path\n"

		commonFs, wtFs := memfs.New(), memfs.New()
		require.NoError(t, util.WriteFile(commonFs, "config", []byte(baseConfig), 0o644))
		require.NoError(t, util.WriteFile(wtFs, "config.worktree", []byte(existingWTConfig), 0o644))

		cs := newDualStorer(commonFs, wtFs)
		cfg, err := cs.Config()
		require.NoError(t, err)

		cfg.Core.Worktree = "/new/path"
		require.NoError(t, cs.SetConfig(cfg))

		data, err := util.ReadFile(commonFs, "config")
		require.NoError(t, err)

		assert.Equal(t, baseConfig, string(data))
	})
}

func TestSetConfigRefusedNameKeepsConfig(t *testing.T) {
	t.Parallel()

	const existing = "[core]\n\tbare = false\n"
	fs := memfs.New()
	require.NoError(t, util.WriteFile(fs, "config", []byte(existing), 0o644))

	cfg := config.NewConfig()
	cfg.Raw.AddOption("core", "", "fö", "1")

	err := NewStorage(fs, nil).SetConfig(cfg)
	require.ErrorIs(t, err, formatcfg.ErrInvalidKey)

	data, err := util.ReadFile(fs, "config")
	require.NoError(t, err)
	assert.Equal(t, existing, string(data))
}

type configCreateFS struct {
	billy.Filesystem
	afterCreate func()
}

func (fs configCreateFS) Create(name string) (billy.File, error) {
	return fs.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func (fs configCreateFS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	f, err := fs.Filesystem.OpenFile(name, flag, perm)
	if err == nil && flag&os.O_CREATE != 0 {
		fs.afterCreate()
	}
	return f, err
}

func TestSetConfigConcurrent(t *testing.T) {
	t.Parallel()

	fs := osfs.New(t.TempDir())
	cs := &ConfigStorage{dir: dotgit.New(fs)}
	cfg := config.NewConfig()
	cfg.Remotes["origin"] = &config.RemoteConfig{Name: "origin", URLs: []string{"https://example.com/repo"}}
	require.NoError(t, cs.SetConfig(cfg))

	read := func() *config.Config {
		cfg, err := cs.Config()
		if !assert.NoError(t, err) || !assert.NotNil(t, cfg.Remotes["origin"], "lost origin during save") {
			return nil
		}
		return cfg
	}
	// Force a read between opening the output and writing its first byte.
	writer := &ConfigStorage{dir: dotgit.New(configCreateFS{fs, func() { read() }})}
	var saves atomic.Int32
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Go(func() {
			for range 32 {
				cfg := read()
				if cfg == nil || t.Failed() {
					return
				}
				switch worker {
				case 0:
					cfg.User.Name = "Writer"
				case 1:
					cfg.User.Email = "writer@example.com"
				default:
					continue
				}
				err := writer.SetConfig(cfg)
				if errors.Is(err, os.ErrExist) {
					continue
				}
				if !assert.NoError(t, err) {
					return
				}
				saves.Add(1)
			}
		})
	}
	wg.Wait()
	assert.Positive(t, saves.Load())
	read()
}

func TestSetConfigLockContention(t *testing.T) {
	t.Parallel()

	const base = "[extensions]\n\tworktreeConfig = true\n"
	const overlay = "[user]\n\tname = old\n"
	for _, name := range []string{"config", "config.worktree"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			common, wt := memfs.New(), memfs.New()
			require.NoError(t, util.WriteFile(common, "config", []byte(base), 0o644))
			owner := common
			if name == "config.worktree" {
				owner = wt
				require.NoError(t, util.WriteFile(wt, name, []byte(overlay), 0o644))
			}
			lock := name + ".lock"
			require.NoError(t, util.WriteFile(owner, lock, []byte("held"), 0o600))

			cs := newDualStorer(common, wt)
			cfg, err := cs.Config()
			require.NoError(t, err)
			cfg.User.Name = "new"
			require.ErrorIs(t, cs.SetConfig(cfg), os.ErrExist)

			if name == "config" {
				require.NoError(t, util.WriteFile(wt, "config.worktree", []byte(overlay), 0o644))
				require.NoError(t, cs.SetConfig(cfg))
				updated, err := cs.Config()
				require.NoError(t, err)
				assert.Equal(t, "new", updated.User.Name)
			} else {
				data, err := util.ReadFile(wt, name)
				require.NoError(t, err)
				assert.Equal(t, overlay, string(data))
			}
			data, err := util.ReadFile(common, "config")
			require.NoError(t, err)
			assert.Equal(t, base, string(data))
			data, err = util.ReadFile(owner, lock)
			require.NoError(t, err)
			assert.Equal(t, "held", string(data))
		})
	}
}

func TestSetWorktreeConfigInvalidKey(t *testing.T) {
	t.Parallel()

	const existing = "[user]\n\tname = original\n"
	fs := memfs.New()
	require.NoError(t, util.WriteFile(fs, "config.worktree", []byte(existing), 0o644))
	cs := newDualStorer(memfs.New(), configCreateFS{fs, func() {
		t.Error("opened worktree config for writing before encoding succeeded")
	}})
	cfg := config.NewConfig()
	cfg.Extensions.WorktreeConfig = true
	cfg.Raw.AddOption("core", "", "fö", "1")
	require.ErrorIs(t, cs.SetConfig(cfg), formatcfg.ErrInvalidKey)

	data, err := util.ReadFile(fs, "config.worktree")
	require.NoError(t, err)
	assert.Equal(t, existing, string(data))
	_, err = fs.Lstat("config.worktree.lock")
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestSetConfigLinkedWorktreeSymlinks(t *testing.T) {
	t.Parallel()

	common, wt := memfs.New(), memfs.New()
	const base = "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tworktreeConfig = true\n"
	require.NoError(t, util.WriteFile(common, "real-config", []byte(base), 0o644))
	require.NoError(t, common.Symlink("real-config", "config"))
	cs := newDualStorer(common, wt)
	cfg, err := cs.Config()
	require.NoError(t, err)
	cfg.User.Name = "shared"
	require.NoError(t, cs.SetConfig(cfg))

	require.NoError(t, util.WriteFile(wt, "real-wt-config", nil, 0o644))
	require.NoError(t, wt.Symlink("real-wt-config", "config.worktree"))
	cfg, err = cs.Config()
	require.NoError(t, err)
	require.Equal(t, "shared", cfg.User.Name)
	cfg.User.Name = "local"
	require.NoError(t, cs.SetConfig(cfg))

	for _, tc := range []struct {
		fs                  billy.Filesystem
		name, target, value string
	}{
		{common, "config", "real-config", "shared"},
		{wt, "config.worktree", "real-wt-config", "local"},
	} {
		link, err := tc.fs.Readlink(tc.name)
		require.NoError(t, err)
		assert.Equal(t, tc.target, link)
		data, err := util.ReadFile(tc.fs, tc.target)
		require.NoError(t, err)
		assert.Contains(t, string(data), "name = "+tc.value)
	}
}
