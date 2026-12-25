package dotgit

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type configFailureFS struct {
	billy.Filesystem
	fail       string
	closes     int
	createPerm os.FileMode
}

func (fs *configFailureFS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	fs.createPerm = perm
	f, err := fs.Filesystem.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &configFailureFile{f, fs}, nil
}

func (fs *configFailureFS) Chmod(name string, perm os.FileMode) error {
	if fs.fail == "chmod" {
		return errInjected
	}
	return fs.Filesystem.(billy.Chmod).Chmod(name, perm)
}

func (fs *configFailureFS) Rename(from, to string) error {
	if fs.fail == "rename" {
		return errInjected
	}
	return fs.Filesystem.Rename(from, to)
}

type configFailureFile struct {
	billy.File
	fs *configFailureFS
}

func (f *configFailureFile) Write(p []byte) (int, error) {
	switch f.fs.fail {
	case "write":
		return 0, errInjected
	case "short write":
		return f.File.Write(p[:len(p)-1])
	}
	return f.File.Write(p)
}

func (f *configFailureFile) Close() error {
	f.fs.closes++
	err := f.File.Close()
	if f.fs.fail == "close" {
		return errInjected
	}
	return err
}

func TestWriteConfigFailure(t *testing.T) {
	t.Parallel()

	for op, want := range map[string]error{
		"write":       errInjected,
		"short write": io.ErrShortWrite,
		"close":       errInjected,
		"chmod":       errInjected,
		"rename":      errInjected,
	} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New(memfs.WithUmask(0o022))
			require.NoError(t, util.WriteFile(fs, "config", []byte("old"), 0o600))
			perm := os.FileMode(0o600)
			if op == "chmod" {
				perm = 0o660
				require.NoError(t, fs.(billy.Chmod).Chmod("config", perm))
			}
			fault := &configFailureFS{Filesystem: fs, fail: op}
			require.ErrorIs(t, New(fault).WriteConfig([]byte("new")), want)
			assert.Equal(t, 1, fault.closes)
			assert.Zero(t, fault.createPerm&^perm, "lock exposed broader permissions than config")

			data, err := util.ReadFile(fs, "config")
			require.NoError(t, err)
			assert.Equal(t, "old", string(data))
			_, err = fs.Lstat("config.lock")
			assert.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

type configBasicFS struct{ billy.Filesystem }

func (configBasicFS) Lstat(string) (os.FileInfo, error) {
	return nil, billy.ErrNotSupported
}

func (configBasicFS) Chmod(string, os.FileMode) error {
	return billy.ErrNotSupported
}

func TestWriteConfigWithoutLstatOrChmod(t *testing.T) {
	t.Parallel()

	base := memfs.New(memfs.WithUmask(0o027))
	fs := configBasicFS{base}
	d := New(fs)
	require.NoError(t, d.WriteConfig([]byte("first")))
	fi, err := fs.Stat("config")
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), fi.Mode().Perm())

	require.NoError(t, base.(billy.Chmod).Chmod("config", 0o660))
	require.NoError(t, d.WriteConfig([]byte("second")))
	data, err := util.ReadFile(fs, "config")
	require.NoError(t, err)
	assert.Equal(t, "second", string(data))

	require.NoError(t, fs.MkdirAll("config.worktree", 0o755))
	require.NoError(t, util.WriteFile(fs, "config.worktree.lock", []byte("held"), 0o600))
	err = d.WriteConfigWorktree([]byte("new"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, os.ErrExist)
}

func TestWriteConfigPermissions(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" {
		t.Skip("requires Unix file permissions")
	}

	for _, perm := range []os.FileMode{0o600, 0o640, 0o660, 0o444} {
		t.Run(fmt.Sprintf("%#o", perm), func(t *testing.T) {
			t.Parallel()

			fs := osfs.New(t.TempDir())
			d := New(fs)
			for name, write := range map[string]func([]byte) error{
				"config":          d.WriteConfig,
				"config.worktree": d.WriteConfigWorktree,
			} {
				require.NoError(t, util.WriteFile(fs, name, []byte("old"), 0o600))
				require.NoError(t, fs.(billy.Chmod).Chmod(name, perm))
				require.NoError(t, write([]byte("new")))
				fi, err := fs.Stat(name)
				require.NoError(t, err)
				assert.Equal(t, perm, fi.Mode().Perm(), name)
			}
		})
	}
}

func configSymlink(t *testing.T, fs billy.Filesystem, target, name string) {
	t.Helper()
	err := fs.Symlink(target, name)
	const privilegeNotHeld = syscall.Errno(1314) // Windows ERROR_PRIVILEGE_NOT_HELD
	if errors.Is(err, os.ErrPermission) || errors.Is(err, errors.ErrUnsupported) ||
		errors.Is(err, billy.ErrNotSupported) || (runtime.GOOS == "windows" && errors.Is(err, privilegeNotHeld)) {
		t.Skipf("cannot create symlink: %v", err)
	}
	require.NoError(t, err)
}

func TestWriteConfigSymlink(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, target, link, next string
	}{
		{"relative", "real-config", "real-config", ""},
		{"subdirectory", "sub/real-config", "sub/real-config", ""},
		{"chain", "real-config", "link1", "real-config"},
		{"parent", "real-config", "sub/a", "../real-config"},
		{"absolute", "real-config", "", ""},
		{"dangling", "missing-target", "missing-target", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fs := osfs.New(t.TempDir())
			if tc.name != "dangling" {
				require.NoError(t, util.WriteFile(fs, tc.target, []byte("old"), 0o600))
			}
			link := tc.link
			if link == "" {
				link = filepath.Join(fs.Root(), tc.target)
			}
			if tc.next != "" {
				configSymlink(t, fs, tc.next, tc.link)
			}
			configSymlink(t, fs, link, "config")

			lock := tc.target + ".lock"
			require.NoError(t, util.WriteFile(fs, lock, []byte("held"), 0o600))
			d := New(fs)
			require.ErrorIs(t, d.WriteConfig([]byte("new")), os.ErrExist)
			data, err := util.ReadFile(fs, lock)
			require.NoError(t, err)
			assert.Equal(t, "held", string(data))
			require.NoError(t, fs.Remove(lock))

			require.NoError(t, d.WriteConfig([]byte("new")))
			data, err = util.ReadFile(fs, tc.target)
			require.NoError(t, err)
			assert.Equal(t, "new", string(data))
			got, err := fs.Readlink("config")
			require.NoError(t, err)
			assert.Equal(t, filepath.ToSlash(link), filepath.ToSlash(got))
			if tc.next != "" {
				got, err = fs.Readlink(tc.link)
				require.NoError(t, err)
				assert.Equal(t, tc.next, filepath.ToSlash(got))
			}
			if tc.name != "dangling" && runtime.GOOS != "windows" && runtime.GOOS != "wasip1" {
				fi, err := fs.Stat(tc.target)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
			}
		})
	}
}

func TestWriteConfigRejectsSymlinkEscape(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, target string
		absolute     bool
	}{
		{"relative", "../outside", false},
		{"absolute", "outside", true},
		{"through symlink", "here/../outside", false},
		{"absolute through symlink", "repo/here/../outside", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			parent := t.TempDir()
			fs := osfs.New(filepath.Join(parent, "repo"))
			outside := filepath.Join(parent, "outside")
			target := tc.target
			if tc.absolute {
				target = parent + string(filepath.Separator) + filepath.FromSlash(target)
			}
			configSymlink(t, fs, ".", "here")
			configSymlink(t, fs, target, "config")
			require.ErrorIs(t, New(fs).WriteConfig([]byte("new")), errOutsideRoot)
			_, err := fs.Readlink("config")
			require.NoError(t, err)
			entries, err := fs.ReadDir(".")
			require.NoError(t, err)
			assert.Len(t, entries, 2)
			assert.NoFileExists(t, outside)
			assert.NoFileExists(t, outside+".lock")
		})
	}
}

func TestWriteConfigSymlinkLoop(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"config", "a"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()

			fs := memfs.New()
			require.NoError(t, fs.Symlink(target, "config"))
			if target == "a" {
				require.NoError(t, fs.Symlink("b", "a"))
				require.NoError(t, fs.Symlink("a", "b"))
			}
			require.Error(t, New(fs).WriteConfig([]byte("new")))
			got, err := fs.Readlink("config")
			require.NoError(t, err)
			assert.Equal(t, target, got)
		})
	}
}
