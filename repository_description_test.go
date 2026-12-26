package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/memory"
)

func TestRepositoryDescription(t *testing.T) {
	t.Parallel()

	r, err := Init(memory.NewStorage())
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	desc, err := r.Description()
	require.NoError(t, err)
	assert.Empty(t, desc)

	require.NoError(t, r.SetDescription("first\n"))
	require.NoError(t, r.SetDescription("second\n"))

	desc, err = r.Description()
	require.NoError(t, err)
	assert.Equal(t, "second\n", desc)
}

func TestRepositoryDescriptionNotSupported(t *testing.T) {
	t.Parallel()

	r, err := Init(struct{ storage.Storer }{memory.NewStorage()})
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	_, err = r.Description()
	assert.ErrorIs(t, err, ErrDescriptionNotSupported)
	assert.ErrorIs(t, r.SetDescription("unused\n"), ErrDescriptionNotSupported)
}

func TestRepositoryDescriptionMatchesGit(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}

	dir := t.TempDir()
	gitRun(t, dir, "init", "--quiet")

	written, err := os.ReadFile(filepath.Join(dir, GitDirName, "description"))
	require.NoError(t, err)

	r, err := PlainOpen(dir)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	desc, err := r.Description()
	require.NoError(t, err)
	assert.Equal(t, string(written), desc)

	require.NoError(t, r.SetDescription("A shorter description\n"))

	descPath := gitRun(t, dir, "rev-parse", "--path-format=absolute", "--git-path", "description")
	got, err := os.ReadFile(descPath)
	require.NoError(t, err)
	assert.Equal(t, "A shorter description\n", string(got))
}

func TestRepositoryDescriptionLinkedWorktree(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}

	dir := t.TempDir()
	mainDir := filepath.Join(dir, "main")
	linked := filepath.Join(dir, "linked")
	gitRun(t, dir, "init", "--quiet", mainDir)
	gitRun(t, mainDir, "-c", "user.name=go-git", "-c", "user.email=go-git@example.com",
		"commit", "--quiet", "--allow-empty", "-m", "initial")
	gitRun(t, mainDir, "worktree", "add", "--quiet", linked)

	mainDesc, err := os.ReadFile(filepath.Join(mainDir, GitDirName, "description"))
	require.NoError(t, err)

	r, err := PlainOpen(linked)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	desc, err := r.Description()
	require.NoError(t, err)
	assert.Empty(t, desc)

	require.NoError(t, r.SetDescription("linked worktree\n"))

	// Git resolves description inside the worktree's own git directory,
	// not the common directory shared with the main worktree.
	descPath := gitRun(t, linked, "rev-parse", "--path-format=absolute", "--git-path", "description")
	got, err := os.ReadFile(descPath)
	require.NoError(t, err)
	assert.Equal(t, "linked worktree\n", string(got))

	unchanged, err := os.ReadFile(filepath.Join(mainDir, GitDirName, "description"))
	require.NoError(t, err)
	assert.Equal(t, string(mainDesc), string(unchanged))
}
