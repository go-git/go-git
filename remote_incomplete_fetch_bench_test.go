package git

import (
	"fmt"
	"testing"
	"time"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/reference"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

// benchHistory writes a linear history of count commits to a repository on
// disk, packs it, and returns the commits from the oldest on. The tree has
// 3000 files, two directories deep, and every commit changes one of them, so
// that a commit adds five objects: 30,321 for 5,400 commits.
func benchHistory(b *testing.B, count int) (*filesystem.Storage, []plumbing.Hash) {
	b.Helper()

	const dirs, subdirs, files = 20, 15, 10

	st := filesystem.NewStorage(osfs.New(b.TempDir()), cache.NewObjectLRUDefault())
	require.NoError(b, st.Init())
	b.Cleanup(func() { _ = st.Close() })

	store := func(encode func(plumbing.EncodedObject) error) plumbing.Hash {
		o := st.NewEncodedObject()
		require.NoError(b, encode(o))
		hash, err := st.SetEncodedObject(o)
		require.NoError(b, err)
		return hash
	}
	blob := func(content string) plumbing.Hash {
		return store(func(o plumbing.EncodedObject) error {
			o.SetType(plumbing.BlobObject)
			w, err := o.Writer()
			if err != nil {
				return err
			}
			if _, err := w.Write([]byte(content)); err != nil {
				return err
			}
			return w.Close()
		})
	}
	tree := func(mode filemode.FileMode, entries []plumbing.Hash) plumbing.Hash {
		t := &object.Tree{}
		for i, hash := range entries {
			t.Entries = append(t.Entries, object.TreeEntry{Name: fmt.Sprintf("%02d", i), Mode: mode, Hash: hash})
		}
		return store(t.Encode)
	}

	blobs := make([][][]plumbing.Hash, dirs)
	subTrees := make([][]plumbing.Hash, dirs)
	dirTrees := make([]plumbing.Hash, dirs)
	for d := range dirs {
		blobs[d] = make([][]plumbing.Hash, subdirs)
		subTrees[d] = make([]plumbing.Hash, subdirs)
		for s := range subdirs {
			blobs[d][s] = make([]plumbing.Hash, files)
			for f := range files {
				blobs[d][s][f] = blob(fmt.Sprintf("%d/%d/%d\n", d, s, f))
			}
			subTrees[d][s] = tree(filemode.Regular, blobs[d][s])
		}
		dirTrees[d] = tree(filemode.Dir, subTrees[d])
	}

	sig := object.Signature{Name: "t", Email: "t@example.com"}
	commits := make([]plumbing.Hash, 0, count)
	for i := range count {
		if i > 0 {
			d, s, f := i%dirs, i/dirs%subdirs, i/dirs/subdirs%files
			blobs[d][s][f] = blob(fmt.Sprintf("%d/%d/%d changed by commit %d\n", d, s, f, i))
			subTrees[d][s] = tree(filemode.Regular, blobs[d][s])
			dirTrees[d] = tree(filemode.Dir, subTrees[d])
		}
		sig.When = time.Unix(int64(1700000000+i), 0).UTC()
		c := &object.Commit{Author: sig, Committer: sig, Message: fmt.Sprintf("commit %d", i), TreeHash: tree(filemode.Dir, dirTrees)}
		if i > 0 {
			c.ParentHashes = []plumbing.Hash{commits[i-1]}
		}
		commits = append(commits, store(c.Encode))
	}

	require.NoError(b, st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main")))
	require.NoError(b, st.SetReference(plumbing.NewHashReference("refs/heads/main", commits[count-1])))
	repo, err := Open(st, nil)
	require.NoError(b, err)
	require.NoError(b, repo.RepackObjects(&RepackConfig{}))
	require.NoError(b, st.RemoveReference("refs/heads/main"))
	return st, commits
}

// The completeness check of a fetch: of a whole history, and of 50 commits
// on top of what a local branch holds. What the second costs must not depend
// on how many other references the repository has, be they packed or loose.
//
// The last case is the least favourable one. The fetched branch starts 3900
// commits below the local branch, at a commit that no reference points at
// and with no reference below it, so that nothing but the commits of the
// local references shows where the history the repository held begins.
func BenchmarkCheckFetched(b *testing.B) {
	const count = 5400

	st, commits := benchHistory(b, count)
	tip, held := commits[count-1], commits[count-51]
	remote := NewRemote(st, nil)

	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1800000000, 0).UTC()}
	tipCommit, err := object.GetCommit(st, tip)
	require.NoError(b, err)
	side := &object.Commit{
		Author: sig, Committer: sig, Message: "side",
		TreeHash: tipCommit.TreeHash, ParentHashes: []plumbing.Hash{commits[1500]},
	}
	o := st.NewEncodedObject()
	require.NoError(b, side.Encode(o))
	sideTip, err := st.SetEncodedObject(o)
	require.NoError(b, err)

	check := func(b *testing.B, want plumbing.Hash) {
		b.Helper()
		localRefs, err := reference.References(st)
		require.NoError(b, err)
		b.ReportAllocs()
		for b.Loop() {
			require.NoError(b, remote.checkFetched([]plumbing.Hash{want}, localRefs, &FetchOptions{}))
		}
	}

	b.Run("whole history, 30321 objects", func(b *testing.B) { check(b, tip) })

	require.NoError(b, st.SetReference(plumbing.NewHashReference("refs/remotes/origin/main", held)))
	b.Run("50 commits, 1 local reference", func(b *testing.B) { check(b, tip) })

	// The tags are spread over the 3349 commits below the local branch
	// down to commit 2000, above where the last case starts.
	for i := range 10000 {
		name := plumbing.ReferenceName(fmt.Sprintf("refs/tags/v%05d", i))
		require.NoError(b, st.SetReference(plumbing.NewHashReference(name, commits[2000+i%(count-51-2000)])))
	}
	b.Run("50 commits, 10001 loose references", func(b *testing.B) { check(b, tip) })

	require.NoError(b, st.PackRefs())
	b.Run("50 commits, 10001 packed references", func(b *testing.B) { check(b, tip) })

	require.NoError(b, st.SetReference(plumbing.NewHashReference("refs/remotes/origin/main", tip)))
	b.Run("branch from 3900 commits back, 10001 packed references", func(b *testing.B) { check(b, sideTip) })
}
