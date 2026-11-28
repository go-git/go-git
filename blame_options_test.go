package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/diff"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/x/plugin"
)

func TestBlameOptions(t *testing.T) {
	t.Parallel()
	if os.Getenv("GO_GIT_BLAME_PLUGIN_TEST") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBlameOptions$")
		cmd.Env = append(os.Environ(), "GO_GIT_BLAME_PLUGIN_TEST=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	fs := memfs.New()
	repo, err := Init(memory.NewStorage(), WithWorkTree(fs))
	require.NoError(t, err)
	defer func() { _ = repo.Close() }()
	wt, err := repo.Worktree()
	require.NoError(t, err)
	var revisions []plumbing.Hash
	for _, content := range []string{"one\nold\n", "one\nnew\n", "one\nlast\n"} {
		require.NoError(t, util.WriteFile(fs, "file", []byte(content), 0o644))
		_, err := wt.Add("file")
		require.NoError(t, err)
		hash, err := wt.Commit("change", &CommitOptions{
			Author: &object.Signature{Name: "Example", Email: "example@example.com"},
		})
		require.NoError(t, err)
		revisions = append(revisions, hash)
	}
	require.NoError(t, fs.Rename("file", "renamed"))
	_, err = wt.Remove("file")
	require.NoError(t, err)
	_, err = wt.Add("renamed")
	require.NoError(t, err)
	rename, err := wt.Commit("rename", &CommitOptions{
		Author: &object.Signature{Name: "Example", Email: "example@example.com"},
	})
	require.NoError(t, err)
	commit, err := repo.CommitObject(rename)
	require.NoError(t, err)
	backend := &blameTestDiffer{}
	factories := 0
	require.NoError(t, plugin.Register(plugin.Differ(), func() diff.Differ {
		factories++
		return backend
	}))
	options := &BlameOptions{Diff: diff.Options{Algorithm: diff.Histogram}}
	snapshot := *options
	actual, err := BlameContext(t.Context(), commit, "renamed", options)
	require.NoError(t, err)
	require.Equal(t, revisions[0], actual.Lines[0].Hash)
	require.Equal(t, revisions[2], actual.Lines[1].Hash)
	require.GreaterOrEqual(t, backend.calls, 2)
	require.Equal(t, 1, factories)
	require.Equal(t, options.Diff, backend.options)
	require.Equal(t, snapshot, *options)
	require.ErrorIs(t, plugin.Register(plugin.Differ(), diff.NewDefault), plugin.ErrFrozen)
	expected, err := Blame(commit, "renamed", nil)
	require.NoError(t, err)
	require.Equal(t, expected, actual)
	backend.err = errors.New("backend failed")
	_, err = BlameContext(t.Context(), commit, "renamed", options)
	require.ErrorIs(t, err, backend.err)
	backend.err = nil
	backend.nilResult = true
	_, err = BlameContext(t.Context(), commit, "renamed", options)
	require.ErrorContains(t, err, "nil result")
	backend.nilResult = false
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = BlameContext(ctx, commit, "renamed", options)
	require.ErrorIs(t, err, context.Canceled)

	renameContext, cancelRename := context.WithCancel(t.Context())
	defer cancelRename()
	repo.Storer = &renameCancelStorage{
		Storer: repo.Storer, tree: commit.TreeHash, cancel: cancelRename,
	}
	commit, err = repo.CommitObject(rename)
	require.NoError(t, err)
	_, err = BlameContext(renameContext, commit, "renamed", options)
	require.ErrorIs(t, err, context.Canceled)
}

type renameCancelStorage struct {
	storage.Storer
	tree   plumbing.Hash
	cancel context.CancelFunc
	reads  int
}

func (s *renameCancelStorage) EncodedObject(kind plumbing.ObjectType, hash plumbing.Hash) (plumbing.EncodedObject, error) {
	if hash == s.tree {
		s.reads++
		if s.reads == 2 {
			s.cancel()
		}
	}
	return s.Storer.EncodedObject(kind, hash)
}

type blameTestDiffer struct {
	calls     int
	err       error
	nilResult bool
	options   diff.Options
}

func (d *blameTestDiffer) Diff(ctx context.Context, oldContent, newContent []byte, options diff.Options) (diff.Result, error) {
	d.calls++
	d.options = options
	if d.err != nil || d.nilResult {
		return nil, d.err
	}
	return diff.NewDefault().Diff(ctx, oldContent, newContent, diff.Options{})
}
