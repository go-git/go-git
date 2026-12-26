package git

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/stretchr/testify/require"
)

// A hard reset must replace a directory standing where a tracked file belongs,
// discarding the directory's untracked contents, like git reset --hard does.
func TestResetHardReplacesDirectoryWithTrackedFile(t *testing.T) {
	require := require.New(t)

	fs := memfs.New()
	r, err := Init(memory.NewStorage(), WithWorkTree(fs))
	require.NoError(err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	require.NoError(err)

	require.NoError(util.WriteFile(fs, "d/file.txt", []byte("tracked\n"), 0o644))
	_, err = w.Add("d/file.txt")
	require.NoError(err)
	head, err := w.Commit("base", &CommitOptions{Author: defaultSignature()})
	require.NoError(err)

	require.NoError(fs.Remove("d/file.txt"))
	require.NoError(fs.MkdirAll("d/file.txt/nested", 0o755))
	require.NoError(util.WriteFile(fs, "d/file.txt/untracked", []byte("untracked"), 0o644))
	require.NoError(util.WriteFile(fs, "d/file.txt/nested/deep", []byte("deep"), 0o644))

	require.NoError(w.Reset(&ResetOptions{Mode: HardReset, Commit: head}))

	fi, err := fs.Lstat("d/file.txt")
	require.NoError(err)
	require.False(fi.IsDir())

	got, err := util.ReadFile(fs, "d/file.txt")
	require.NoError(err)
	require.Equal("tracked\n", string(got))

	status, err := w.Status()
	require.NoError(err)
	require.True(status.IsClean())
}

// Removing the blocking directory must not follow a symlink inside it out of
// the worktree: the link is unlinked, its target is left alone.
func TestResetHardReplacesDirectoryWithTrackedFileSymlink(t *testing.T) {
	require := require.New(t)

	repoPath := filepath.Join(t.TempDir(), "repo")
	r, err := PlainInit(repoPath, false)
	require.NoError(err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	require.NoError(err)

	require.NoError(os.MkdirAll(filepath.Join(repoPath, "d"), 0o755))
	require.NoError(os.WriteFile(filepath.Join(repoPath, "d", "file.txt"), []byte("tracked\n"), 0o644))
	_, err = w.Add("d/file.txt")
	require.NoError(err)
	head, err := w.Commit("base", &CommitOptions{Author: defaultSignature()})
	require.NoError(err)

	outside := filepath.Join(repoPath, "outside")
	require.NoError(os.MkdirAll(outside, 0o755))
	require.NoError(os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep"), 0o644))

	blocking := filepath.Join(repoPath, "d", "file.txt")
	require.NoError(os.Remove(blocking))
	require.NoError(os.MkdirAll(filepath.Join(blocking, "nested"), 0o755))
	require.NoError(os.WriteFile(filepath.Join(blocking, "untracked"), []byte("untracked"), 0o644))
	require.NoError(os.Symlink(filepath.Join("..", "..", "outside"), filepath.Join(blocking, "link")))

	require.NoError(w.Reset(&ResetOptions{Mode: HardReset, Commit: head}))

	got, err := os.ReadFile(blocking)
	require.NoError(err)
	require.Equal("tracked\n", string(got))

	keep, err := os.ReadFile(filepath.Join(outside, "keep.txt"))
	require.NoError(err)
	require.Equal("keep", string(keep))

	status, err := w.Status()
	require.NoError(err)
	for file := range status {
		require.Equal("outside/keep.txt", file)
	}
}

// A hard reset must also clear the opposite blocker: a file standing where the
// tracked tree needs a directory.
func TestResetHardReplacesFileBlockingDirectory(t *testing.T) {
	require := require.New(t)

	fs := memfs.New()
	r, err := Init(memory.NewStorage(), WithWorkTree(fs))
	require.NoError(err)
	defer func() { _ = r.Close() }()

	w, err := r.Worktree()
	require.NoError(err)

	require.NoError(util.WriteFile(fs, "d/file.txt", []byte("tracked\n"), 0o644))
	_, err = w.Add("d/file.txt")
	require.NoError(err)
	head, err := w.Commit("base", &CommitOptions{Author: defaultSignature()})
	require.NoError(err)

	require.NoError(util.RemoveAll(fs, "d"))
	require.NoError(util.WriteFile(fs, "d", []byte("blocker"), 0o644))

	require.NoError(w.Reset(&ResetOptions{Mode: HardReset, Commit: head}))

	fi, err := fs.Lstat("d")
	require.NoError(err)
	require.True(fi.IsDir())

	got, err := util.ReadFile(fs, "d/file.txt")
	require.NoError(err)
	require.Equal("tracked\n", string(got))

	status, err := w.Status()
	require.NoError(err)
	require.True(status.IsClean())
}
