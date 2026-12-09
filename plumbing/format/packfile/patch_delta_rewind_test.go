package packfile

import (
	"bytes"
	"io"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v5/plumbing"
)

func TestReaderFromDeltaRepeatedRewinds(t *testing.T) {
	t.Parallel()
	base := &plumbing.MemoryObject{}
	_, err := base.Write([]byte("abcdefghijklmnopqrst"))
	require.NoError(t, err)
	delta := buildDelta(20, 5,
		encodeCopyOperation(10, 1), encodeCopyOperation(0, 1),
		encodeCopyOperation(13, 1), encodeCopyOperation(2, 1), encodeCopyOperation(18, 1))
	r, err := ReaderFromDelta(base, bytes.NewReader(delta))
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, "kancs", string(got))
}

func TestReaderFromDeltaFailedReopen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		base := &plumbing.MemoryObject{}
		_, err := base.Write([]byte("abc"))
		require.NoError(t, err)
		delta := buildDelta(3, 2, encodeCopyOperation(2, 1), encodeCopyOperation(0, 1))
		r, err := ReaderFromDelta(&reopenFailureObject{EncodedObject: base}, bytes.NewReader(delta))
		require.NoError(t, err)
		defer func() { require.NoError(t, r.Close()) }()
		got, err := io.ReadAll(r)
		require.ErrorIs(t, err, ErrInvalidDelta)
		assert.Equal(t, "c", string(got))
	})
}

type reopenFailureObject struct {
	plumbing.EncodedObject
	opened bool
}

func (o *reopenFailureObject) Reader() (io.ReadCloser, error) {
	if o.opened {
		return nil, io.ErrClosedPipe
	}
	o.opened = true
	return o.EncodedObject.Reader()
}
