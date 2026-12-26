package packfile_test

import (
	"crypto"
	"io"
	"math"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/osfs"
	fixtures "github.com/go-git/go-git-fixtures/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/fixtureutil"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/hash"
)

func TestGet(t *testing.T) {
	t.Parallel()

	packs := fixtures.ByTag("packfile-entries")
	require.GreaterOrEqual(t, len(packs), 2)

	packs.Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		entries := fixtureutil.Entries(f)
		p := newPackfile(t, f)

		for h := range entries {
			obj, err := p.Get(h)
			require.NoError(t, err)
			require.NotNil(t, obj)
			assert.Equal(t, h.String(), obj.Hash().String())
		}

		_, err := p.Get(plumbing.ZeroHash)
		assert.ErrorIs(t, err, plumbing.ErrObjectNotFound)

		id, err := p.ID()
		require.NoError(t, err)
		assert.Equal(t, f.PackfileHash, id.String())
	})
}

func TestGetByOffset(t *testing.T) {
	t.Parallel()

	packs := fixtures.ByTag("packfile-entries")
	require.GreaterOrEqual(t, len(packs), 2)

	packs.Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		entries := fixtureutil.Entries(f)
		p := newPackfile(t, f)

		for h, o := range entries {
			obj, err := p.GetByOffset(o)
			require.NoError(t, err)
			require.NotNil(t, obj)
			assert.Equal(t, h.String(), obj.Hash().String())
		}

		_, err := p.GetByOffset(math.MaxInt64)
		assert.ErrorIs(t, err, plumbing.ErrObjectNotFound)
	})
}

func TestGetAll(t *testing.T) {
	t.Parallel()

	packs := fixtures.ByTag("packfile-entries")
	require.GreaterOrEqual(t, len(packs), 2)

	packs.Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		entries := fixtureutil.Entries(f)
		p := newPackfile(t, f)

		iter, err := p.GetAll()
		require.NoError(t, err)

		var objects int
		for {
			o, err := iter.Next()
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
			require.NotNil(t, o)

			objects++
			h := o.Hash()
			_, ok := entries[h]
			assert.True(t, ok, "%s not found", h)
		}

		assert.Len(t, entries, objects)

		iter.Close()
		require.NoError(t, p.Close())
	})
}

func TestDecode(t *testing.T) {
	t.Parallel()

	packs := fixtures.ByTag("packfile-entries")
	require.GreaterOrEqual(t, len(packs), 2)

	packs.Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		entries := fixtureutil.Entries(f)
		p := newPackfile(t, f)

		for h := range entries {
			obj, err := p.Get(h)
			require.NoError(t, err)
			assert.Equal(t, h.String(), obj.Hash().String())
		}

		require.NoError(t, p.Close())
	})
}

func TestDecodeByTypeRefDelta(t *testing.T) {
	t.Parallel()

	packs := fixtures.ByTag("packfile").ByTag("ref-delta")
	require.GreaterOrEqual(t, len(packs), 1)

	packs.Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		types := []plumbing.ObjectType{
			plumbing.CommitObject,
			plumbing.TagObject,
			plumbing.TreeObject,
			plumbing.BlobObject,
		}

		var total int
		for _, typ := range types {
			p := newPackfile(t, f)

			iter, err := p.GetByType(typ)
			require.NoError(t, err)

			err = iter.ForEach(func(obj plumbing.EncodedObject) error {
				assert.Equal(t, typ, obj.Type())
				total++
				return nil
			})
			require.NoError(t, err)
			require.NoError(t, p.Close())
		}

		assert.Equal(t, int(f.ObjectsCount), total)
	})
}

func TestDecodeByType(t *testing.T) {
	t.Parallel()

	types := []plumbing.ObjectType{
		plumbing.CommitObject,
		plumbing.TagObject,
		plumbing.TreeObject,
		plumbing.BlobObject,
	}

	packs := fixtures.ByTag("packfile")
	require.GreaterOrEqual(t, len(packs), 2)

	packs.Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		for _, typ := range types {
			p := newPackfile(t, f)

			iter, err := p.GetByType(typ)
			require.NoError(t, err)

			err = iter.ForEach(func(obj plumbing.EncodedObject) error {
				assert.Equal(t, typ, obj.Type())
				return nil
			})
			require.NoError(t, err)

			require.NoError(t, p.Close())
		}
	})
}

func TestDecodeByTypeConstructor(t *testing.T) {
	t.Parallel()

	packs := fixtures.ByTag("packfile")
	require.GreaterOrEqual(t, len(packs), 2)

	packs.Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		p := newPackfile(t, f)
		defer p.Close()

		_, err := p.GetByType(plumbing.OFSDeltaObject)
		assert.ErrorIs(t, err, plumbing.ErrInvalidType)

		_, err = p.GetByType(plumbing.REFDeltaObject)
		assert.ErrorIs(t, err, plumbing.ErrInvalidType)

		_, err = p.GetByType(plumbing.InvalidObject)
		assert.ErrorIs(t, err, plumbing.ErrInvalidType)
	})
}

func TestSize(t *testing.T) {
	t.Parallel()

	packs := fixtures.ByTag("packfile-entries")
	require.GreaterOrEqual(t, len(packs), 2)

	packs.Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		entries := f.Entries()
		sizes := newPackfile(t, f)
		defer func() { _ = sizes.Close() }()
		objects := newPackfile(t, f)
		defer func() { _ = objects.Close() }()

		for h, offset := range entries {
			size, err := sizes.GetSizeByOffset(offset)
			require.NoError(t, err, "object %s", h)
			obj, err := objects.GetByOffset(offset)
			require.NoError(t, err, "object %s", h)
			assert.Equal(t, obj.Size(), size, "object %s", h)
		}

		if f.Head != "" {
			offset, err := sizes.FindOffset(plumbing.NewHash(f.Head))
			require.NoError(t, err)
			size, err := sizes.GetSizeByOffset(offset)
			require.NoError(t, err)
			assert.Greater(t, size, int64(0))
		}
	})
}

func prepareFixturePack(tb testing.TB, f *fixtures.Fixture) (billy.Filesystem, string, idxfile.Index) {
	tb.Helper()

	pf, err := f.Packfile()
	require.NoError(tb, err)
	defer func() { _ = pf.Close() }()

	bfs := osfs.New(tb.TempDir())
	const name = "fixture.pack"
	out, err := bfs.Create(name)
	require.NoError(tb, err)
	defer func() { _ = out.Close() }()
	_, err = io.Copy(out, pf)
	require.NoError(tb, err)
	require.NoError(tb, out.Close())

	rf, err := bfs.Open(name)
	require.NoError(tb, err)
	defer func() { _ = rf.Close() }()
	iw := new(idxfile.Writer)
	_, err = packfile.NewParser(rf, packfile.WithScannerObservers(iw)).Parse()
	require.NoError(tb, err)

	idx, err := iw.Index()
	require.NoError(tb, err)
	return bfs, name, idx
}

func TestGetByTypeDeltaBeforeBase(t *testing.T) {
	t.Parallel()

	bfs, name, idx := prepareFixturePack(t, fixtures.ByTag("delta-before-base").One())
	collect := func(t *testing.T, typ plumbing.ObjectType) map[plumbing.ObjectType]map[plumbing.Hash]struct{} {
		t.Helper()
		f, err := bfs.Open(name)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		p := packfile.NewPackfile(f, packfile.WithIdx(idx), packfile.WithFs(bfs))
		defer func() { _ = p.Close() }()

		iter, err := p.GetByType(typ)
		require.NoError(t, err)
		defer iter.Close()
		res := make(map[plumbing.ObjectType]map[plumbing.Hash]struct{})
		require.NoError(t, iter.ForEach(func(obj plumbing.EncodedObject) error {
			if typ != plumbing.AnyObject {
				assert.Equal(t, typ, obj.Type())
			}
			if res[obj.Type()] == nil {
				res[obj.Type()] = make(map[plumbing.Hash]struct{})
			}
			res[obj.Type()][obj.Hash()] = struct{}{}
			return nil
		}))
		return res
	}

	expected := collect(t, plumbing.AnyObject)
	for _, typ := range []plumbing.ObjectType{
		plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject,
	} {
		t.Run(typ.String(), func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, expected[typ], collect(t, typ)[typ], "type %s", typ)
		})
	}
}

func objectFormatHash(format string) crypto.Hash {
	if format == "sha256" {
		return crypto.SHA256
	}
	return crypto.SHA1
}

func getIndexFromFixture(t testing.TB, f *fixtures.Fixture) idxfile.Index {
	t.Helper()

	idxFile, err := f.Idx()
	require.NoError(t, err)
	defer idxFile.Close()

	h := objectFormatHash(f.ObjectFormat)
	idx := idxfile.NewMemoryIndex(h.Size())
	require.NoError(t, idxfile.NewDecoder(idxFile, hash.New(h)).Decode(idx))
	return idx
}

func newPackfile(t testing.TB, f *fixtures.Fixture) *packfile.Packfile {
	t.Helper()

	index := getIndexFromFixture(t, f)
	pf, err := f.Packfile()
	require.NoError(t, err)

	opts := []packfile.PackfileOption{
		packfile.WithIdx(index),
		packfile.WithFs(osfs.New(t.TempDir())),
	}
	if f.ObjectFormat == "sha256" {
		opts = append(opts, packfile.WithObjectIDSize(config.SHA256.Size()))
	}

	return packfile.NewPackfile(pf, opts...)
}

func BenchmarkGetByOffset(b *testing.B) {
	for _, format := range []string{"sha1", "sha256"} {
		packs := fixtures.ByTag("packfile-entries").ByObjectFormat(format)
		if len(packs) == 0 {
			continue
		}
		f := packs.One()

		idx := getIndexFromFixture(b, f)
		entries := fixtureutil.Entries(f)
		c := cache.NewObjectLRUDefault()

		b.Run(format+"/with_storage",
			func() func(b *testing.B) {
				pf1, err := f.Packfile()
				if err != nil {
					b.Fatal(err)
				}
				opts := []packfile.PackfileOption{
					packfile.WithIdx(idx),
					packfile.WithFs(osfs.New(b.TempDir())),
					packfile.WithCache(c),
				}
				if f.ObjectFormat == "sha256" {
					opts = append(opts, packfile.WithObjectIDSize(config.SHA256.Size()))
				}
				return benchmarkGetByOffset(entries, packfile.NewPackfile(pf1, opts...))
			}())
		b.Run(format+"/without_storage",
			func() func(b *testing.B) {
				pf2, err := f.Packfile()
				if err != nil {
					b.Fatal(err)
				}
				opts := []packfile.PackfileOption{
					packfile.WithCache(c),
					packfile.WithIdx(idx),
				}
				if f.ObjectFormat == "sha256" {
					opts = append(opts, packfile.WithObjectIDSize(config.SHA256.Size()))
				}
				return benchmarkGetByOffset(entries, packfile.NewPackfile(pf2, opts...))
			}())
	}
}

func benchmarkGetByOffset(entries map[plumbing.Hash]int64, p *packfile.Packfile) func(b *testing.B) {
	return func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			for h, o := range entries {
				obj, err := p.GetByOffset(o)
				if err != nil {
					b.Fatal()
				}
				if h != obj.Hash() {
					b.Fatal()
				}
			}
		}
	}
}

func TestGetTypeByOffset(t *testing.T) {
	t.Parallel()

	packs := fixtures.ByTag("packfile-entries")
	require.GreaterOrEqual(t, len(packs), 2)

	packs.Run(t, func(t *testing.T, f *fixtures.Fixture) {
		t.Parallel()

		// Types come from a packfile of their own, so they are read from
		// the headers and not from objects another lookup cached.
		types := newPackfile(t, f)
		defer types.Close()
		objects := newPackfile(t, f)
		defer objects.Close()

		for h, offset := range f.Entries() {
			typ, err := types.GetTypeByOffset(offset)
			require.NoError(t, err, "object %s", h)
			obj, err := objects.GetByOffset(offset)
			require.NoError(t, err, "object %s", h)
			assert.Equal(t, obj.Type(), typ, "object %s", h)
		}
	})
}

func BenchmarkPackfileRandomAccess(b *testing.B) {
	bfs, packPath, idx := prepareFixturePack(b, fixtures.ByURL("https://github.com/src-d/go-git.git").ByTag("packfile").One())

	var offsets []int64
	iter, err := idx.EntriesByOffset()
	require.NoError(b, err)
	defer func() { _ = iter.Close() }()
	for e, err := iter.Next(); err != io.EOF; e, err = iter.Next() {
		require.NoError(b, err)
		offsets = append(offsets, int64(e.Offset))
	}

	openPack := func(b *testing.B, withFS bool) *packfile.Packfile {
		b.Helper()
		f, err := bfs.Open(packPath)
		require.NoError(b, err)
		b.Cleanup(func() { _ = f.Close() })
		opts := []packfile.PackfileOption{packfile.WithIdx(idx), packfile.WithCache(cache.NewObjectLRU(0))}
		if withFS {
			opts = append(opts, packfile.WithFs(bfs))
		}
		p := packfile.NewPackfile(f, opts...)
		b.Cleanup(func() { _ = p.Close() })
		return p
	}

	b.Run("GetSizeByOffset", func(b *testing.B) {
		p := openPack(b, true)
		b.ReportAllocs()
		for b.Loop() {
			for _, off := range offsets {
				if _, err := p.GetSizeByOffset(off); err != nil {
					b.Fatal(err)
				}
			}
		}
	})

	b.Run("GetTypeByOffset", func(b *testing.B) {
		p := openPack(b, true)
		b.ReportAllocs()
		for b.Loop() {
			for _, off := range offsets {
				if _, err := p.GetTypeByOffset(off); err != nil {
					b.Fatal(err)
				}
			}
		}
	})

	b.Run("GetByType/CommitObject", func(b *testing.B) {
		p := openPack(b, true)
		b.ReportAllocs()
		for b.Loop() {
			iter, err := p.GetByType(plumbing.CommitObject)
			if err != nil {
				b.Fatal(err)
			}
			err = iter.ForEach(func(plumbing.EncodedObject) error { return nil })
			iter.Close()
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	for _, tc := range []struct {
		name   string
		withFS bool
	}{
		{"GetAndRead/with_fs", true},
		{"GetAndRead/without_fs", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			p := openPack(b, tc.withFS)
			b.ReportAllocs()
			for b.Loop() {
				for _, off := range offsets {
					obj, err := p.GetByOffset(off)
					if err != nil {
						b.Fatal(err)
					}
					r, err := obj.Reader()
					if err != nil {
						b.Fatal(err)
					}
					_, err = io.Copy(io.Discard, r)
					if cerr := r.Close(); err == nil {
						err = cerr
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
