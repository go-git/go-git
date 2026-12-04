package packfile_test

import (
	"bytes"
	"fmt"
	"io"
	"runtime"
	"testing"
	"weak"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/storage/memory"
)

// fsPackHandle opens a fresh cursor on every call.
type fsPackHandle struct {
	fs   billy.Filesystem
	name string
	hash plumbing.Hash
}

func (h fsPackHandle) OpenPackReader() (io.ReadSeekCloser, error) { return h.fs.Open(h.name) }

func (h fsPackHandle) OpenRandomReader() (packfile.RandomReader, error) { return h.fs.Open(h.name) }

func (h fsPackHandle) PackHash() (plumbing.Hash, error) { return h.hash, nil }

type smallObjectPack struct {
	fs     billy.Filesystem
	idx    idxfile.Index
	handle fsPackHandle
	hashes []plumbing.Hash
}

const smallObjectSize = 200

func contentOf(i int) string { return fmt.Sprintf("%0*d", smallObjectSize, i) }

func newSmallObjectPack(t testing.TB, objects int) smallObjectPack {
	t.Helper()

	contents := make([][]byte, objects)
	for i := range objects {
		contents[i] = []byte(contentOf(i))
	}
	return newBlobPack(t, contents)
}

// newBlobPack returns a pack holding one blob per content.
func newBlobPack(t testing.TB, contents [][]byte) smallObjectPack {
	t.Helper()

	src := memory.NewStorage()
	hashes := make([]plumbing.Hash, 0, len(contents))
	for _, content := range contents {
		o := src.NewEncodedObject()
		o.SetType(plumbing.BlobObject)
		w, err := o.Writer()
		require.NoError(t, err)
		_, err = w.Write(content)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		h, err := src.SetEncodedObject(o)
		require.NoError(t, err)
		hashes = append(hashes, h)
	}

	var pack bytes.Buffer
	packHash, err := packfile.NewEncoder(&pack, src, false).Encode(hashes, 0)
	require.NoError(t, err)

	fs := memfs.New()
	f, err := fs.Create("pack")
	require.NoError(t, err)
	_, err = f.Write(pack.Bytes())
	require.NoError(t, err)
	require.NoError(t, f.Close())

	iw := new(idxfile.Writer)
	_, err = packfile.NewParser(bytes.NewReader(pack.Bytes()), packfile.WithScannerObservers(iw)).Parse()
	require.NoError(t, err)
	idx, err := iw.Index()
	require.NoError(t, err)

	return smallObjectPack{
		fs:     fs,
		idx:    idx,
		handle: fsPackHandle{fs: fs, name: "pack", hash: packHash},
		hashes: hashes,
	}
}

// newPackfile returns a Packfile in handle mode, the way the filesystem
// storage opens one for a single object read.
func (s smallObjectPack) newPackfile(objectCache cache.Object, opts ...packfile.PackfileOption) *packfile.Packfile {
	handle := s.handle
	return packfile.NewPackfile(nil, append([]packfile.PackfileOption{
		packfile.WithPackHandle(func() (packfile.PackHandle, error) { return handle, nil }),
		packfile.WithIdx(s.idx),
		packfile.WithFs(s.fs),
		packfile.WithCache(objectCache),
	}, opts...)...)
}

func (s smallObjectPack) read(t testing.TB, p *packfile.Packfile, i int) plumbing.EncodedObject {
	t.Helper()

	offset, err := s.idx.FindOffset(s.hashes[i])
	require.NoError(t, err)
	obj, err := p.GetByOffset(offset)
	require.NoError(t, err)
	return obj
}

// TestCachedObjectsDoNotRetainPackfileBytes reads small objects one
// short-lived Packfile at a time and keeps every object in the cache. The
// cache accounts for an object by its content size only, so whatever else an
// object keeps alive is memory the cache budget does not cover.
//
//nolint:paralleltest // measures the process heap, which parallel tests would disturb.
func TestCachedObjectsDoNotRetainPackfileBytes(t *testing.T) {
	const (
		objects              = 2000
		maxRetainedPerObject = 1024
	)

	s := newSmallObjectPack(t, objects)
	objectCache := cache.NewObjectLRU(cache.FileSize(objects*smallObjectSize) * 4)

	liveHeap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}

	before := liveHeap()
	for i := range objects {
		p := s.newPackfile(objectCache)
		s.read(t, p, i)
		require.NoError(t, p.Close())
	}
	after := liveHeap()
	runtime.KeepAlive(objectCache)

	perObject := (int64(after) - int64(before)) / objects
	t.Logf("retained %d bytes per cached object", perObject)
	require.Less(t, perObject, int64(maxRetainedPerObject))
}

// TestFSObjectDoesNotKeepPackfileReachable checks that an object read from a
// Packfile can outlive it: the Packfile becomes collectable once closed and
// dropped, and the object still reads its content.
//
//nolint:paralleltest // relies on a garbage collection that parallel tests would disturb.
func TestFSObjectDoesNotKeepPackfileReachable(t *testing.T) {
	s := newSmallObjectPack(t, 1)
	objectCache := cache.NewObjectLRUDefault()

	var (
		obj         plumbing.EncodedObject
		packfileRef weak.Pointer[packfile.Packfile]
	)
	func() {
		p := s.newPackfile(objectCache)
		obj = s.read(t, p, 0)
		require.NoError(t, p.Close())
		packfileRef = weak.Make(p)
	}()

	runtime.GC()
	require.Nil(t, packfileRef.Value(), "the object keeps its Packfile reachable")

	r, err := obj.Reader()
	require.NoError(t, err)
	content, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, contentOf(0), string(content))
}
