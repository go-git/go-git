package packfile

import (
	"bufio"
	"bytes"
	"io"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func TestScannerReader(t *testing.T) {
	t.Parallel()
	r := bytes.NewReader([]byte("foo"))
	w := bytes.NewBuffer(nil)
	rbuf := bufio.NewReader(nil)

	scannerReader := newScannerReader(r, w, rbuf)
	require.Equal(t, rbuf, scannerReader.rbuf)

	readAll := func() (content, written []byte) {
		content, err := io.ReadAll(scannerReader)
		require.NoError(t, err)

		require.NoError(t, scannerReader.Flush())
		written = w.Bytes()
		w.Reset()

		return content, written
	}

	// Read test
	content, written := readAll()
	require.Equal(t, []byte("foo"), content)
	require.Equal(t, []byte("foo"), written)

	// Seek test
	offset, err := scannerReader.Seek(1, io.SeekStart)
	require.NoError(t, err)
	require.Equal(t, int64(1), offset)
	content, written = readAll()
	require.Equal(t, []byte("oo"), content)
	require.Equal(t, []byte("oo"), written)

	// Reset test
	scannerReader.Reset(bytes.NewBuffer([]byte("bar")))
	content, written = readAll()
	require.Equal(t, []byte("bar"), content)
	require.Equal(t, []byte("bar"), written)

	_, err = scannerReader.Seek(0, io.SeekStart)
	require.ErrorIs(t, err, ErrSeekNotSupported)
	offset, err = scannerReader.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.Equal(t, int64(3), offset)
}

func TestScannerReaderWithoutHashWriter(t *testing.T) {
	t.Parallel()

	data := bytes.Repeat([]byte("0123456789"), 5)

	t.Run("tracks the offset without buffering", func(t *testing.T) {
		t.Parallel()

		r := iotest.OneByteReader(bytes.NewReader(data))
		sr := newScannerReader(r, nil, bufio.NewReaderSize(nil, 16))

		head := make([]byte, 5)
		_, err := io.ReadFull(sr, head)
		require.NoError(t, err)
		require.Equal(t, data[:5], head)

		_, err = sr.rbuf.Discard(20)
		require.NoError(t, err)
		require.NoError(t, sr.Flush())

		offset, err := sr.Seek(0, io.SeekCurrent)
		require.NoError(t, err)
		require.Equal(t, int64(25), offset)
		require.Zero(t, cap(sr.pending))

		_, err = sr.Seek(0, io.SeekStart)
		require.ErrorIs(t, err, ErrSeekNotSupported)
	})

	t.Run("reads again after a seek", func(t *testing.T) {
		t.Parallel()

		sr := newScannerReader(bytes.NewReader(data), nil, bufio.NewReaderSize(nil, 16))

		_, err := sr.Seek(1, io.SeekStart)
		require.NoError(t, err)
		got := make([]byte, 3)
		_, err = io.ReadFull(sr, got)
		require.NoError(t, err)
		require.Equal(t, data[1:4], got)

		offset, err := sr.Seek(0, io.SeekCurrent)
		require.NoError(t, err)
		require.Equal(t, int64(4), offset)
		require.Zero(t, cap(sr.pending))
	})
}
