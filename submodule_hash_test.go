package git

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

func TestNormalizeSubmoduleHash(t *testing.T) {
	t.Parallel()

	sha1Hex := "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"
	sha1Hash, ok := plumbing.FromHex(sha1Hex)
	require.True(t, ok)

	paddedSHA256Hash, ok := plumbing.FromHex(sha1Hex + strings.Repeat("0", 24))
	require.True(t, ok)

	realSHA256Hex := "6ecf0ef2c2dffb796033e5a02219af86ec6584e5a1b2c3d4e5f67890abcdef12"
	realSHA256Hash, ok := plumbing.FromHex(realSHA256Hex)
	require.True(t, ok)

	testCases := []struct {
		name      string
		hash      plumbing.Hash
		subFormat formatcfg.ObjectFormat
		want      plumbing.Hash
	}{
		{
			name:      "zero-padded sha256 hash for sha1 submodule",
			hash:      paddedSHA256Hash,
			subFormat: formatcfg.SHA1,
			want:      sha1Hash,
		},
		{
			name:      "zero-padded sha256 hash for unset submodule format",
			hash:      paddedSHA256Hash,
			subFormat: formatcfg.UnsetObjectFormat,
			want:      sha1Hash,
		},
		{
			name:      "non-zero-padded sha256 hash for sha1 submodule stays unchanged",
			hash:      realSHA256Hash,
			subFormat: formatcfg.SHA1,
			want:      realSHA256Hash,
		},
		{
			name:      "non-zero-padded sha256 hash for unset submodule format stays unchanged",
			hash:      realSHA256Hash,
			subFormat: formatcfg.UnsetObjectFormat,
			want:      realSHA256Hash,
		},
		{
			name:      "sha256 hash for sha256 submodule",
			hash:      realSHA256Hash,
			subFormat: formatcfg.SHA256,
			want:      realSHA256Hash,
		},
		{
			name:      "sha1 hash for sha1 submodule",
			hash:      sha1Hash,
			subFormat: formatcfg.SHA1,
			want:      sha1Hash,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := normalizeSubmoduleHash(tc.hash, tc.subFormat)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want.Format(), got.Format())
		})
	}
}

func TestSubmoduleStatusIsCleanWithMixedHashFormat(t *testing.T) {
	t.Parallel()

	sha1Hex := "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"
	sha1Hash, ok := plumbing.FromHex(sha1Hex)
	require.True(t, ok)

	otherSHA1Hash, ok := plumbing.FromHex("0000000000000000000000000000000000000001")
	require.True(t, ok)

	paddedSHA256Hash, ok := plumbing.FromHex(sha1Hex + strings.Repeat("0", 24))
	require.True(t, ok)

	realSHA256Hash, ok := plumbing.FromHex(sha1Hex + "000000000000000000000001")
	require.True(t, ok)

	assert.True(t, (&SubmoduleStatus{Current: sha1Hash, Expected: paddedSHA256Hash}).IsClean())
	assert.False(t, (&SubmoduleStatus{Current: otherSHA1Hash, Expected: paddedSHA256Hash}).IsClean())
	assert.False(t, (&SubmoduleStatus{Current: sha1Hash, Expected: realSHA256Hash}).IsClean())
	assert.True(t, (&SubmoduleStatus{Current: realSHA256Hash, Expected: realSHA256Hash}).IsClean())
}

func TestCloneSHA256ParentWithSubmodules(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		subFormat formatcfg.ObjectFormat
		wantCfgOF formatcfg.ObjectFormat
	}{
		{
			name:      "sha1 submodule",
			subFormat: formatcfg.SHA1,
			wantCfgOF: formatcfg.UnsetObjectFormat,
		},
		{
			name:      "sha256 submodule",
			subFormat: formatcfg.SHA256,
			wantCfgOF: formatcfg.SHA256,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tmp := t.TempDir()
			subDir := filepath.Join(tmp, "sub")
			wantSubHEAD := initFixtureRepoWithFile(t, subDir, tc.subFormat, "README.md", []byte("hello\n"), "initial submodule commit")

			parentDir := filepath.Join(tmp, "parent")
			initFixtureRepoWithSubmodule(t, parentDir, formatcfg.SHA256, "sub", subDir, wantSubHEAD, "add submodule")

			cloneDir := filepath.Join(tmp, "clone")
			r, err := PlainClone(cloneDir, &CloneOptions{
				URL:               parentDir,
				RecurseSubmodules: DefaultSubmoduleRecursionDepth,
			})
			require.NoError(t, err)
			defer func() { _ = r.Close() }()

			wt, err := r.Worktree()
			require.NoError(t, err)

			sm, err := wt.Submodule("sub")
			require.NoError(t, err)

			subRepo, err := sm.Repository()
			require.NoError(t, err)
			defer func() { _ = subRepo.Close() }()

			subCfg, err := subRepo.Config()
			require.NoError(t, err)
			assert.Equal(t, tc.wantCfgOF, subCfg.Extensions.ObjectFormat)

			subHead, err := subRepo.Head()
			require.NoError(t, err)
			assert.Equal(t, wantSubHEAD, subHead.Hash())
			assert.Equal(t, tc.subFormat, subHead.Hash().Format())

			data, err := os.ReadFile(filepath.Join(cloneDir, "sub", "README.md"))
			require.NoError(t, err)
			assert.Equal(t, "hello\n", string(data))

			smStatus, err := sm.Status()
			require.NoError(t, err)
			assert.True(t, smStatus.IsClean())

			wtStatus, err := wt.Status()
			require.NoError(t, err)
			assert.True(t, wtStatus.IsClean(), "unexpected worktree status: %s", wtStatus)
		})
	}
}

func TestCloneSHA256ParentWithNestedSHA1Submodule(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	leafDir := filepath.Join(tmp, "leaf")
	wantLeafHEAD := initFixtureRepoWithFile(t, leafDir, formatcfg.SHA1, "leaf.txt", []byte("leaf\n"), "leaf commit")

	midDir := filepath.Join(tmp, "mid")
	midHEAD := initFixtureRepoWithSubmodule(t, midDir, formatcfg.SHA1, "leaf", leafDir, wantLeafHEAD, "add leaf")

	parentDir := filepath.Join(tmp, "parent")
	initFixtureRepoWithSubmodule(t, parentDir, formatcfg.SHA256, "mid", midDir, midHEAD, "add mid")

	cloneDir := filepath.Join(tmp, "clone")
	r, err := PlainClone(cloneDir, &CloneOptions{
		URL:               parentDir,
		RecurseSubmodules: DefaultSubmoduleRecursionDepth,
	})
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	data, err := os.ReadFile(filepath.Join(cloneDir, "mid", "leaf", "leaf.txt"))
	require.NoError(t, err)
	assert.Equal(t, "leaf\n", string(data))

	leafRepo, err := PlainOpen(filepath.Join(cloneDir, "mid", "leaf"))
	require.NoError(t, err)
	defer func() { _ = leafRepo.Close() }()

	leafHead, err := leafRepo.Head()
	require.NoError(t, err)
	assert.Equal(t, wantLeafHEAD, leafHead.Hash())
	assert.Equal(t, formatcfg.SHA1, leafHead.Hash().Format())
}

func initFixtureRepoWithFile(t *testing.T, dir string, of formatcfg.ObjectFormat, fileName string, content []byte, msg string) plumbing.Hash {
	t.Helper()

	r, err := PlainInit(dir, true, WithObjectFormat(of))
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	blobHash := storeFixtureBlob(t, r.Storer, content)
	treeHash := storeFixtureTree(t, r.Storer, []object.TreeEntry{
		{Name: fileName, Mode: filemode.Regular, Hash: blobHash},
	})
	return storeFixtureCommitAndSetHEAD(t, r.Storer, treeHash, msg)
}

func initFixtureRepoWithSubmodule(t *testing.T, dir string, of formatcfg.ObjectFormat, subName, subDir string, subHEAD plumbing.Hash, msg string) plumbing.Hash {
	t.Helper()

	r, err := PlainInit(dir, true, WithObjectFormat(of))
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	gitmodules := fmt.Sprintf("[submodule %q]\n\tpath = %s\n\turl = %s\n", subName, subName, filepath.ToSlash(subDir))
	gmHash := storeFixtureBlob(t, r.Storer, []byte(gitmodules))

	gitlinkHash := subHEAD
	if of == formatcfg.SHA256 && subHEAD.Format() == formatcfg.SHA1 {
		var ok bool
		gitlinkHash, ok = plumbing.FromHex(subHEAD.String() + strings.Repeat("0", 24))
		require.True(t, ok)
	}

	treeHash := storeFixtureTree(t, r.Storer, []object.TreeEntry{
		{Name: ".gitmodules", Mode: filemode.Regular, Hash: gmHash},
		{Name: subName, Mode: filemode.Submodule, Hash: gitlinkHash},
	})
	return storeFixtureCommitAndSetHEAD(t, r.Storer, treeHash, msg)
}

func storeFixtureBlob(t *testing.T, s storer.EncodedObjectStorer, data []byte) plumbing.Hash {
	t.Helper()

	obj := s.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, err := obj.Writer()
	require.NoError(t, err)
	_, err = w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	h, err := s.SetEncodedObject(obj)
	require.NoError(t, err)
	return h
}

func storeFixtureTree(t *testing.T, s storer.EncodedObjectStorer, entries []object.TreeEntry) plumbing.Hash {
	t.Helper()

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})

	obj := s.NewEncodedObject()
	require.NoError(t, (&object.Tree{Entries: entries}).Encode(obj))

	h, err := s.SetEncodedObject(obj)
	require.NoError(t, err)
	return h
}

func storeFixtureCommitAndSetHEAD(t *testing.T, s storer.Storer, treeHash plumbing.Hash, msg string) plumbing.Hash {
	t.Helper()

	sig := object.Signature{
		Name:  "test",
		Email: "test@example.com",
		When:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	commit := &object.Commit{
		Author:    sig,
		Committer: sig,
		Message:   msg + "\n",
		TreeHash:  treeHash,
	}

	obj := s.NewEncodedObject()
	require.NoError(t, commit.Encode(obj))

	commitHash, err := s.SetEncodedObject(obj)
	require.NoError(t, err)

	headRef, err := s.Reference(plumbing.HEAD)
	require.NoError(t, err)
	require.Equal(t, plumbing.SymbolicReference, headRef.Type())
	require.NoError(t, s.SetReference(plumbing.NewHashReference(headRef.Target(), commitHash)))
	return commitHash
}
