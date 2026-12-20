package git

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/memory"
)

func TestDiffTreeCancellationDuringRenameContent(t *testing.T) {
	t.Parallel()
	fs := memfs.New()
	repo, err := Init(memory.NewStorage(), WithWorkTree(fs))
	require.NoError(t, err)
	defer func() { _ = repo.Close() }()
	wt, err := repo.Worktree()
	require.NoError(t, err)
	content := strings.Repeat("unchanged content\n", 2000)
	require.NoError(t, util.WriteFile(fs, "old", []byte(content+"old\n"), 0o644))
	source, err := wt.Add("old")
	require.NoError(t, err)
	before, err := wt.Commit("original", &CommitOptions{
		Author: &object.Signature{Name: "Example", Email: "example@example.com"},
	})
	require.NoError(t, err)
	_, err = wt.Remove("old")
	require.NoError(t, err)
	require.NoError(t, util.WriteFile(fs, "new", []byte(content+"new\n"), 0o644))
	_, err = wt.Add("new")
	require.NoError(t, err)
	after, err := wt.Commit("rename with changes", &CommitOptions{
		Author: &object.Signature{Name: "Example", Email: "example@example.com"},
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	storer := &renameContentCancelStorage{Storer: repo.Storer, source: source, cancel: cancel}
	repo.Storer = storer
	from, err := repo.CommitObject(before)
	require.NoError(t, err)
	fromTree, err := from.Tree()
	require.NoError(t, err)
	to, err := repo.CommitObject(after)
	require.NoError(t, err)
	toTree, err := to.Tree()
	require.NoError(t, err)
	changes, err := object.DiffTreeWithOptions(ctx, fromTree, toTree, object.DefaultDiffTreeOptions)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, changes)
	require.Equal(t, 2, storer.reads, "rename detection must stop after cancellation during content hashing")
}

type renameContentCancelStorage struct {
	storage.Storer
	source plumbing.Hash
	cancel context.CancelFunc
	reads  int
}

func (s *renameContentCancelStorage) EncodedObject(kind plumbing.ObjectType, hash plumbing.Hash) (plumbing.EncodedObject, error) {
	obj, err := s.Storer.EncodedObject(kind, hash)
	if err != nil || hash != s.source {
		return obj, err
	}
	return &renameContentCancelObject{EncodedObject: obj, storage: s}, nil
}

type renameContentCancelObject struct {
	plumbing.EncodedObject
	storage *renameContentCancelStorage
}

func (o *renameContentCancelObject) Reader() (io.ReadCloser, error) {
	reader, err := o.EncodedObject.Reader()
	if err != nil {
		return nil, err
	}
	return &renameContentCancelReader{ReadCloser: reader, storage: o.storage}, nil
}

type renameContentCancelReader struct {
	io.ReadCloser
	storage *renameContentCancelStorage
}

func (r *renameContentCancelReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.storage.reads++
	if r.storage.reads == 2 {
		r.storage.cancel()
	}
	return n, err
}
