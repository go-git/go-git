package dotgit

import (
	"errors"
	"os"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/stretchr/testify/require"
)

var errInjectedWrite = errors.New("injected write failure")

// noRenameFS is a filesystem that, like sivafs, cannot rename. It can
// also fail writes to every file except the shallow lock.
type noRenameFS struct {
	billy.Filesystem
	failWritesOutsideLock bool
}

func (noRenameFS) Rename(string, string) error { return billy.ErrNotSupported }

func (f noRenameFS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	file, err := f.Filesystem.OpenFile(name, flag, perm)
	if err != nil || !f.failWritesOutsideLock || name == shallowLockPath {
		return file, err
	}
	return failingWriteFile{File: file}, nil
}

type failingWriteFile struct{ billy.File }

func (failingWriteFile) Write([]byte) (int, error) { return 0, errInjectedWrite }

func TestSetShallowWithoutRename(t *testing.T) {
	t.Parallel()

	t.Run("writes the data and leaves no lock", func(t *testing.T) {
		t.Parallel()
		fsys := noRenameFS{Filesystem: memfs.New()}
		require.NoError(t, util.WriteFile(fsys, shallowPath, []byte("old\n"), 0o644))

		require.NoError(t, New(fsys).SetShallow([]byte("new\n")))

		got, err := util.ReadFile(fsys, shallowPath)
		require.NoError(t, err)
		require.Equal(t, "new\n", string(got))
		_, err = fsys.Lstat(shallowLockPath)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("creates the file when there is none", func(t *testing.T) {
		t.Parallel()
		fsys := noRenameFS{Filesystem: memfs.New()}

		require.NoError(t, New(fsys).SetShallow([]byte("new\n")))

		got, err := util.ReadFile(fsys, shallowPath)
		require.NoError(t, err)
		require.Equal(t, "new\n", string(got))
	})

	t.Run("removes the file and leaves no lock", func(t *testing.T) {
		t.Parallel()
		fsys := noRenameFS{Filesystem: memfs.New()}
		require.NoError(t, util.WriteFile(fsys, shallowPath, []byte("old\n"), 0o644))

		require.NoError(t, New(fsys).SetShallow(nil))

		for _, name := range []string{shallowPath, shallowLockPath} {
			_, err := fsys.Lstat(name)
			require.ErrorIs(t, err, os.ErrNotExist, name)
		}
	})

	t.Run("a symlinked file keeps the link and updates its target", func(t *testing.T) {
		t.Parallel()
		fsys := noRenameFS{Filesystem: memfs.New()}
		require.NoError(t, util.WriteFile(fsys, "real-shallow", []byte("old\n"), 0o644))
		require.NoError(t, fsys.Symlink("real-shallow", shallowPath))

		require.NoError(t, New(fsys).SetShallow([]byte("new\n")))

		target, err := fsys.Readlink(shallowPath)
		require.NoError(t, err)
		require.Equal(t, "real-shallow", target)
		got, err := util.ReadFile(fsys, "real-shallow")
		require.NoError(t, err)
		require.Equal(t, "new\n", string(got))
		for _, name := range []string{shallowLockPath, "real-shallow.lock"} {
			_, err = fsys.Lstat(name)
			require.ErrorIs(t, err, os.ErrNotExist, name)
		}
	})

	t.Run("removing a symlinked file removes the link and keeps the target", func(t *testing.T) {
		t.Parallel()
		fsys := noRenameFS{Filesystem: memfs.New()}
		require.NoError(t, util.WriteFile(fsys, "real-shallow", []byte("old\n"), 0o644))
		require.NoError(t, fsys.Symlink("real-shallow", shallowPath))

		require.NoError(t, New(fsys).SetShallow(nil))

		_, err := fsys.Lstat(shallowPath)
		require.ErrorIs(t, err, os.ErrNotExist)
		got, err := util.ReadFile(fsys, "real-shallow")
		require.NoError(t, err)
		require.Equal(t, "old\n", string(got))
	})

	t.Run("a failed write reports the error, truncates the file and leaves no lock", func(t *testing.T) {
		t.Parallel()
		inner := memfs.New()
		require.NoError(t, util.WriteFile(inner, shallowPath, []byte("old\n"), 0o644))
		fsys := noRenameFS{Filesystem: inner, failWritesOutsideLock: true}

		err := New(fsys).SetShallow([]byte("new\n"))

		require.ErrorIs(t, err, errInjectedWrite)
		got, err := util.ReadFile(fsys, shallowPath)
		require.NoError(t, err)
		require.Empty(t, got)
		_, err = fsys.Lstat(shallowLockPath)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}
