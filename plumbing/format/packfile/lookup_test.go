package packfile_test

import (
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/storer"
)

type countingReadSeekCloser struct {
	io.ReadSeekCloser
	read *atomic.Int64
}

func (c countingReadSeekCloser) Read(p []byte) (int, error) {
	n, err := c.ReadSeekCloser.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// countingPackHandle counts the bytes read through the sequential cursor,
// which is the one a lookup uses.
type countingPackHandle struct {
	fsPackHandle
	read *atomic.Int64
}

func (h countingPackHandle) OpenPackReader() (io.ReadSeekCloser, error) {
	r, err := h.fsPackHandle.OpenPackReader()
	if err != nil {
		return nil, err
	}
	return countingReadSeekCloser{ReadSeekCloser: r, read: h.read}, nil
}

// TestLookupFromIndexOfLargeObjectDoesNotReadItsContent checks that, with
// [packfile.WithLookupFromIndex], finding a non-delta object only reads its
// header: a caller that never reads the object must not pay for inflating and
// hashing it.
func TestLookupFromIndexOfLargeObjectDoesNotReadItsContent(t *testing.T) {
	t.Parallel()

	const (
		contentSize  = 2 << 20
		maxReadBytes = 64 << 10
	)

	content := make([]byte, contentSize)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range content {
		content[i] = byte(rng.Uint32())
	}
	s := newBlobPack(t, [][]byte{content})

	var read atomic.Int64
	handle := countingPackHandle{fsPackHandle: s.handle, read: &read}
	p := packfile.NewPackfile(nil,
		packfile.WithPackHandle(func() (packfile.PackHandle, error) { return handle, nil }),
		packfile.WithIdx(s.idx),
		packfile.WithFs(s.fs),
		packfile.WithCache(cache.NewObjectLRUDefault()),
		packfile.WithLookupFromIndex(),
	)
	t.Cleanup(func() { _ = p.Close() })

	obj := s.read(t, p, 0)

	require.Equal(t, s.hashes[0], obj.Hash())
	require.Equal(t, int64(contentSize), obj.Size())
	require.Less(t, read.Load(), int64(maxReadBytes))

	r, err := obj.Reader()
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, content, got)
}

func BenchmarkLookupObject(b *testing.B) {
	modes := []struct {
		name string
		opts []packfile.PackfileOption
	}{
		{name: "default"},
		{name: "from-index", opts: []packfile.PackfileOption{packfile.WithLookupFromIndex()}},
	}
	for _, size := range []int{200, 8 << 20} {
		for _, mode := range modes {
			b.Run(fmt.Sprintf("%dB/%s", size, mode.name), func(b *testing.B) {
				content := make([]byte, size)
				rng := rand.New(rand.NewPCG(1, 2))
				for i := range content {
					content[i] = byte(rng.Uint32())
				}
				s := newBlobPack(b, [][]byte{content})
				noCache := cache.NewObjectLRU(1)

				b.ReportAllocs()
				for b.Loop() {
					p := s.newPackfile(noCache, mode.opts...)
					s.read(b, p, 0)
					if err := p.Close(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// TestLookupReadsContentByDefault pins that without
// [packfile.WithLookupFromIndex] a lookup inflates the object, which is what
// lets it report a damaged one.
func TestLookupReadsContentByDefault(t *testing.T) {
	t.Parallel()

	const contentSize = 1 << 20

	content := make([]byte, contentSize)
	rng := rand.New(rand.NewPCG(7, 8))
	for i := range content {
		content[i] = byte(rng.Uint32())
	}
	s := newBlobPack(t, [][]byte{content})

	var read atomic.Int64
	handle := countingPackHandle{fsPackHandle: s.handle, read: &read}
	p := packfile.NewPackfile(nil,
		packfile.WithPackHandle(func() (packfile.PackHandle, error) { return handle, nil }),
		packfile.WithIdx(s.idx),
		packfile.WithFs(s.fs),
		packfile.WithCache(cache.NewObjectLRUDefault()),
	)
	t.Cleanup(func() { _ = p.Close() })

	s.read(t, p, 0)

	require.GreaterOrEqual(t, read.Load(), int64(contentSize))
}

// patchPack overwrites bytes of the pack file at offset.
func (s smallObjectPack) patchPack(t *testing.T, offset int64, b ...byte) {
	t.Helper()

	f, err := s.fs.OpenFile("pack", os.O_RDWR, 0o644)
	require.NoError(t, err)
	_, err = f.WriteAt(b, offset)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func readAll(t *testing.T, obj plumbing.EncodedObject) ([]byte, error) {
	t.Helper()

	r, err := obj.Reader()
	require.NoError(t, err)
	defer r.Close()
	return io.ReadAll(r)
}

func randomContent(seed uint64, size int) []byte {
	content := make([]byte, size)
	rng := rand.New(rand.NewPCG(seed, seed+1))
	for i := range content {
		content[i] = byte(rng.Uint32())
	}
	return content
}

// damagedMiddleObjectPack returns a pack of three blobs whose second one has a
// damaged zlib stream, and the offset of that object.
func damagedMiddleObjectPack(t *testing.T) (smallObjectPack, int64) {
	t.Helper()

	s := newBlobPack(t, [][]byte{
		randomContent(11, 5_000),
		randomContent(12, 100_000),
		randomContent(13, 5_000),
	})
	offset, err := s.idx.FindOffset(s.hashes[1])
	require.NoError(t, err)
	s.patchPack(t, offset+50_000, 0xde, 0xad, 0xbe, 0xef)
	return s, offset
}

func TestDamagedObjectIsReportedByLookupByDefault(t *testing.T) {
	t.Parallel()

	s, offset := damagedMiddleObjectPack(t)

	t.Run("Get", func(t *testing.T) {
		t.Parallel()

		_, err := s.newPackfile(cache.NewObjectLRU(1)).Get(s.hashes[1])
		require.Error(t, err)
	})

	t.Run("GetByOffset", func(t *testing.T) {
		t.Parallel()

		_, err := s.newPackfile(cache.NewObjectLRU(1)).GetByOffset(offset)
		require.Error(t, err)
	})
}

func TestGetByTypeAndGetAllStopAtDamagedObjectByDefault(t *testing.T) {
	t.Parallel()

	s, _ := damagedMiddleObjectPack(t)

	for name, iterate := range map[string]func(*packfile.Packfile) (storer.EncodedObjectIter, error){
		"GetByType": func(p *packfile.Packfile) (storer.EncodedObjectIter, error) {
			return p.GetByType(plumbing.BlobObject)
		},
		"GetAll": func(p *packfile.Packfile) (storer.EncodedObjectIter, error) { return p.GetAll() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			iter, err := iterate(s.newPackfile(cache.NewObjectLRU(1)))
			require.NoError(t, err)
			defer iter.Close()

			seen := 0
			err = iter.ForEach(func(plumbing.EncodedObject) error {
				seen++
				return nil
			})
			require.Error(t, err)
			require.Equal(t, 1, seen)
		})
	}
}

func TestLookupFromIndexLeavesDamagedObjectToRead(t *testing.T) {
	t.Parallel()

	s, offset := damagedMiddleObjectPack(t)
	withIndexLookup := func() *packfile.Packfile {
		return s.newPackfile(cache.NewObjectLRU(1), packfile.WithLookupFromIndex())
	}

	t.Run("Get and GetByOffset succeed and read fails", func(t *testing.T) {
		t.Parallel()

		p := withIndexLookup()
		byHash, err := p.Get(s.hashes[1])
		require.NoError(t, err)
		byOffset, err := p.GetByOffset(offset)
		require.NoError(t, err)

		for _, obj := range []plumbing.EncodedObject{byHash, byOffset} {
			require.Equal(t, s.hashes[1], obj.Hash())
			_, err := readAll(t, obj)
			require.ErrorContains(t, err, "zlib")
		}
	})

	for name, iterate := range map[string]func(*packfile.Packfile) (storer.EncodedObjectIter, error){
		"GetByType": func(p *packfile.Packfile) (storer.EncodedObjectIter, error) {
			return p.GetByType(plumbing.BlobObject)
		},
		"GetAll": func(p *packfile.Packfile) (storer.EncodedObjectIter, error) { return p.GetAll() },
	} {
		t.Run(name+" continues past it", func(t *testing.T) {
			t.Parallel()

			iter, err := iterate(withIndexLookup())
			require.NoError(t, err)
			defer iter.Close()

			var unreadable []plumbing.Hash
			seen := 0
			require.NoError(t, iter.ForEach(func(obj plumbing.EncodedObject) error {
				seen++
				if _, err := readAll(t, obj); err != nil {
					unreadable = append(unreadable, obj.Hash())
				}
				return nil
			}))
			require.Equal(t, 3, seen)
			require.Equal(t, []plumbing.Hash{s.hashes[1]}, unreadable)
		})
	}
}

func TestObjectShorterThanDeclaredIsReported(t *testing.T) {
	t.Parallel()

	const firstEntryHeader = 12
	short := func() smallObjectPack {
		s := newBlobPack(t, [][]byte{[]byte("abcdef")})
		s.patchPack(t, firstEntryHeader, byte(plumbing.BlobObject)<<4|9)
		return s
	}

	t.Run("by lookup by default", func(t *testing.T) {
		t.Parallel()

		s := short()
		_, err := s.newPackfile(cache.NewObjectLRU(1)).Get(s.hashes[0])
		require.ErrorIs(t, err, packfile.ErrInflatedSizeShort)
	})

	t.Run("by read with lookup from the index", func(t *testing.T) {
		t.Parallel()

		s := short()
		obj := s.read(t, s.newPackfile(cache.NewObjectLRU(1), packfile.WithLookupFromIndex()), 0)
		require.Equal(t, int64(9), obj.Size())

		got, err := readAll(t, obj)
		require.ErrorIs(t, err, packfile.ErrInflatedSizeShort)
		require.Equal(t, "abcdef", string(got))
	})
}

func TestGetByTypeSkipsOtherTypesWithoutReadingThem(t *testing.T) {
	t.Parallel()

	const (
		objects      = 3
		contentSize  = 1 << 20
		maxReadBytes = 64 << 10
	)

	contents := make([][]byte, objects)
	for i := range contents {
		contents[i] = randomContent(uint64(5+i), contentSize)
	}
	s := newBlobPack(t, contents)

	var read atomic.Int64
	handle := countingPackHandle{fsPackHandle: s.handle, read: &read}
	p := packfile.NewPackfile(nil,
		packfile.WithPackHandle(func() (packfile.PackHandle, error) { return handle, nil }),
		packfile.WithIdx(s.idx),
		packfile.WithFs(s.fs),
		packfile.WithCache(cache.NewObjectLRUDefault()),
		packfile.WithLookupFromIndex(),
	)
	t.Cleanup(func() { _ = p.Close() })

	iter, err := p.GetByType(plumbing.CommitObject)
	require.NoError(t, err)
	matches := 0
	require.NoError(t, iter.ForEach(func(plumbing.EncodedObject) error {
		matches++
		return nil
	}))

	require.Zero(t, matches)
	require.Less(t, read.Load(), int64(maxReadBytes))
}
