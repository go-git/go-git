package packfile

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage/memory"
	gogitbinary "github.com/go-git/go-git/v5/utils/binary"
)

func TestParserRejectsDeepDeltaChain(t *testing.T) {
	t.Parallel()

	pack := buildLinearDeltaChainPack(t, maxDeltaChainDepth+1)
	scanner := NewScanner(bytes.NewReader(pack))
	parser, err := NewParser(scanner)
	require.NoError(t, err)

	_, err = parser.Parse()
	require.ErrorIs(t, err, ErrMalformedPackFile)
	require.ErrorContains(t, err, "delta chain depth")
}

func TestParserAcceptsMaxDepthDeltaChain(t *testing.T) {
	t.Parallel()

	pack := buildLinearDeltaChainPack(t, maxDeltaChainDepth)
	scanner := NewScanner(bytes.NewReader(pack))
	parser, err := NewParser(scanner)
	require.NoError(t, err)

	_, err = parser.Parse()
	require.NoError(t, err)
}

// Every layout holds the same delta chain, b1 = delta(b0), b2 = delta(b1)
// and b3 = delta(b2), and differs only in entry order and in whether a
// delta names its base by offset or by hash. git index-pack --strict
// accepts all of them.
func TestParserResolvesRefDeltaWhoseBaseIsAPendingDelta(t *testing.T) {
	t.Parallel()

	blobs := [][]byte{
		[]byte("version zero of the blob\n"),
		[]byte("version one of the blob\n"),
		[]byte("version two of the blob\n"),
		[]byte("version three of the blob\n"),
	}
	hashes := make([]plumbing.Hash, len(blobs))
	for i, b := range blobs {
		hashes[i] = plumbing.ComputeHash(plumbing.BlobObject, b)
	}

	base := testPackObject{typ: plumbing.BlobObject, content: blobs[0]}
	ofs := func(target int, objectsBack int64) testPackObject {
		return testPackObject{
			typ:                 plumbing.OFSDeltaObject,
			content:             DiffDelta(blobs[target-1], blobs[target]),
			offsetDeltaDistance: -objectsBack,
		}
	}
	ref := func(target int) testPackObject {
		return testPackObject{
			typ:       plumbing.REFDeltaObject,
			content:   DiffDelta(blobs[target-1], blobs[target]),
			reference: hashes[target-1],
		}
	}

	layouts := []struct {
		name    string
		objects []testPackObject
	}{
		{"all offset deltas", []testPackObject{base, ofs(1, 1), ofs(2, 1), ofs(3, 1)}},
		{"ref delta to one-level delta written later", []testPackObject{base, ref(2), ofs(1, 2), ofs(3, 2)}},
		{"ref delta to two-level delta written later", []testPackObject{base, ofs(1, 1), ref(3), ofs(2, 2)}},
		{"ref delta to two-level delta written earlier", []testPackObject{base, ofs(1, 1), ofs(2, 1), ref(3)}},
		{"ref delta written before its base's own base", []testPackObject{base, ref(3), ofs(1, 2), ofs(2, 1)}},
		{"ref delta chain with dependents written first", []testPackObject{base, ref(3), ref(2), ofs(1, 3)}},
	}

	for _, l := range layouts {
		t.Run(l.name+"/seekable", func(t *testing.T) {
			t.Parallel()

			pack := buildTestPack(t, l.objects...)
			seen := &hashRecorder{}
			parser, err := NewParser(NewScanner(bytes.NewReader(pack)), seen)
			require.NoError(t, err)

			_, err = parser.Parse()
			require.NoError(t, err)
			require.ElementsMatch(t, hashes, seen.hashes)
		})

		t.Run(l.name+"/stream into storage", func(t *testing.T) {
			t.Parallel()

			pack := buildTestPack(t, l.objects...)
			storage := memory.NewStorage()
			seen := &hashRecorder{}
			parser, err := NewParserWithStorage(NewScanner(io.MultiReader(bytes.NewReader(pack))), storage, seen)
			require.NoError(t, err)

			_, err = parser.Parse()
			require.NoError(t, err)
			require.ElementsMatch(t, hashes, seen.hashes)
			requireBlobs(t, storage, blobs)
		})
	}
}

// git index-pack --fix-thin accepts this pack in a repository that holds
// the base blob.
func TestParserResolvesThinPackRefDeltaWrittenBeforeItsBase(t *testing.T) {
	t.Parallel()

	blobs := [][]byte{
		[]byte("version zero of the blob\n"),
		[]byte("version one of the blob\n"),
		[]byte("version two of the blob\n"),
	}
	ref := func(target int) testPackObject {
		return testPackObject{
			typ:       plumbing.REFDeltaObject,
			content:   DiffDelta(blobs[target-1], blobs[target]),
			reference: plumbing.ComputeHash(plumbing.BlobObject, blobs[target-1]),
		}
	}
	pack := buildTestPack(t, ref(2), ref(1))

	t.Run("base in storage", func(t *testing.T) {
		t.Parallel()

		storage := memory.NewStorage()
		storeBlob(t, storage, blobs[0])

		parser, err := NewParserWithStorage(NewScanner(bytes.NewReader(pack)), storage)
		require.NoError(t, err)

		_, err = parser.Parse()
		require.NoError(t, err)
		requireBlobs(t, storage, blobs)
	})

	// The filesystem storage reads objects from alternates, but does not
	// report them through HasEncodedObject.
	t.Run("base only reachable by reading it", func(t *testing.T) {
		t.Parallel()

		storage := memory.NewStorage()
		storeBlob(t, storage, blobs[0])

		parser, err := NewParserWithStorage(NewScanner(bytes.NewReader(pack)), readOnlyLookupStorage{storage})
		require.NoError(t, err)

		_, err = parser.Parse()
		require.NoError(t, err)
		requireBlobs(t, storage, blobs)
	})
}

type readOnlyLookupStorage struct {
	*memory.Storage
}

func (readOnlyLookupStorage) HasEncodedObject(plumbing.Hash) error {
	return plumbing.ErrObjectNotFound
}

// A REF delta resolved against a copy of its base in the storage joins the
// chain of the pack entry that later resolves to the same object.
func TestParserRejectsDeepDeltaChainJoinedThroughStorage(t *testing.T) {
	t.Parallel()

	chain := linearDeltaChain(maxDeltaChainDepth)
	last := []byte{maxDeltaChainDepth & 0xff, maxDeltaChainDepth >> 8}
	extra := testPackObject{
		typ:       plumbing.REFDeltaObject,
		content:   buildDelta(2, 2, insertOp([]byte("zz"))),
		reference: plumbing.ComputeHash(plumbing.BlobObject, last),
	}
	pack := buildTestPack(t, append([]testPackObject{extra}, chain...)...)

	storage := memory.NewStorage()
	storeBlob(t, storage, last)

	parser, err := NewParserWithStorage(NewScanner(bytes.NewReader(pack)), storage)
	require.NoError(t, err)

	_, err = parser.Parse()
	require.ErrorIs(t, err, ErrMalformedPackFile)
	require.ErrorContains(t, err, "delta chain depth")
}

func storeBlob(t *testing.T, storage *memory.Storage, content []byte) {
	t.Helper()

	obj := storage.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, err := obj.Writer()
	require.NoError(t, err)
	_, err = w.Write(content)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	_, err = storage.SetEncodedObject(obj)
	require.NoError(t, err)
}

func requireBlobs(t *testing.T, storage *memory.Storage, blobs [][]byte) {
	t.Helper()

	for _, want := range blobs {
		obj, err := storage.EncodedObject(plumbing.BlobObject, plumbing.ComputeHash(plumbing.BlobObject, want))
		require.NoError(t, err)
		r, err := obj.Reader()
		require.NoError(t, err)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		require.Equal(t, want, got)
	}
}

type hashRecorder struct {
	hashes []plumbing.Hash
}

func (*hashRecorder) OnHeader(uint32) error { return nil }

func (*hashRecorder) OnInflatedObjectHeader(plumbing.ObjectType, int64, int64) error { return nil }

func (r *hashRecorder) OnInflatedObjectContent(h plumbing.Hash, _ int64, _ uint32, _ []byte) error {
	r.hashes = append(r.hashes, h)
	return nil
}

func (*hashRecorder) OnFooter(plumbing.Hash) error { return nil }

// buildLinearDeltaChainPack returns a pack containing one base blob followed
// by deltaCount OFS deltas, each referencing the immediately preceding object.
// The resulting chain depth (counting only delta links) equals deltaCount.
func buildLinearDeltaChainPack(t *testing.T, deltaCount int) []byte {
	t.Helper()

	return buildTestPack(t, linearDeltaChain(deltaCount)...)
}

func linearDeltaChain(deltaCount int) []testPackObject {
	objects := make([]testPackObject, 0, deltaCount+1)
	objects = append(objects, testPackObject{
		typ:     plumbing.BlobObject,
		content: []byte{0, 0},
	})
	for i := range deltaCount {
		content := []byte{byte(i + 1), byte((i + 1) >> 8)}
		delta := buildDelta(2, 2, insertOp(content))
		objects = append(objects, testPackObject{
			typ:                 plumbing.OFSDeltaObject,
			content:             delta,
			offsetDeltaDistance: -1,
		})
	}
	return objects
}

type testPackObject struct {
	typ                 plumbing.ObjectType
	declaredSize        int64
	content             []byte
	reference           plumbing.Hash
	offsetDeltaDistance int64 // For OFS deltas. -n means "n objects back".
}

// buildTestPack assembles a pack with the given objects, returning the raw
// pack bytes. Object offsets are not exposed because the only caller does
// not need them.
func buildTestPack(t *testing.T, objects ...testPackObject) []byte {
	t.Helper()

	var body bytes.Buffer
	body.WriteString("PACK")
	require.NoError(t, binary.Write(&body, binary.BigEndian, uint32(2)))
	require.NoError(t, binary.Write(&body, binary.BigEndian, uint32(len(objects))))

	offsets := make([]int64, 0, len(objects))
	for _, obj := range objects {
		offsets = append(offsets, int64(body.Len()))
		declaredSize := obj.declaredSize
		if declaredSize == 0 && len(obj.content) > 0 {
			declaredSize = int64(len(obj.content))
		}

		writeTestObjectHeader(&body, obj.typ, declaredSize)
		switch obj.typ {
		case plumbing.REFDeltaObject:
			body.Write(obj.reference[:])
		case plumbing.OFSDeltaObject:
			distance := obj.offsetDeltaDistance
			if distance < 0 {
				current := len(offsets) - 1
				distance = offsets[current] - offsets[current+int(distance)]
			}
			require.NoError(t, gogitbinary.WriteVariableWidthInt(&body, distance))
		}
		body.Write(zlibCompress(t, obj.content))
	}

	sum := sha1.Sum(body.Bytes())
	body.Write(sum[:])
	return body.Bytes()
}

func writeTestObjectHeader(w io.ByteWriter, typ plumbing.ObjectType, size int64) {
	remaining := uint64(size)
	first := byte(typ)<<4 | byte(remaining&0x0f)
	remaining >>= 4
	if remaining > 0 {
		first |= 0x80
	}
	_ = w.WriteByte(first)

	for remaining > 0 {
		next := byte(remaining & 0x7f)
		remaining >>= 7
		if remaining > 0 {
			next |= 0x80
		}
		_ = w.WriteByte(next)
	}
}

func zlibCompress(t *testing.T, content []byte) []byte {
	t.Helper()

	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	_, err := zw.Write(content)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return compressed.Bytes()
}
