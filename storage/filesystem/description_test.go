package filesystem_test

import (
	"testing"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

var _ storer.DescriptionStorer = (*filesystem.Storage)(nil)

func TestDescriptionReadNonExistent(t *testing.T) {
	t.Parallel()
	sto := filesystem.NewStorage(memfs.New(), cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	desc, err := sto.Description()
	require.NoError(t, err)
	assert.Empty(t, desc)
}

func TestDescriptionReadsFile(t *testing.T) {
	t.Parallel()
	fs := memfs.New()
	require.NoError(t, util.WriteFile(fs, "description", []byte("my project\n"), 0o644))
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	desc, err := sto.Description()
	require.NoError(t, err)
	assert.Equal(t, "my project\n", desc)
}

func TestSetDescriptionReplacesFile(t *testing.T) {
	t.Parallel()
	fs := memfs.New()
	require.NoError(t, util.WriteFile(fs, "description", []byte("a much longer description\n"), 0o644))
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	require.NoError(t, sto.SetDescription("short\n"))

	content, err := util.ReadFile(fs, "description")
	require.NoError(t, err)
	assert.Equal(t, "short\n", string(content))

	desc, err := sto.Description()
	require.NoError(t, err)
	assert.Equal(t, "short\n", desc)
}
