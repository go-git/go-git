package packp

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
)

func TestUploadHavesEncodeKeepsOrderAndDropsRepeatsAndZeroID(t *testing.T) {
	t.Parallel()

	first := plumbing.NewHash("3333333333333333333333333333333333333333")
	second := plumbing.NewHash("1111111111111111111111111111111111111111")
	third := plumbing.NewHash("2222222222222222222222222222222222222222")
	haves := []plumbing.Hash{first, plumbing.ZeroHash, second, first, third, second}
	u := &UploadHaves{Haves: haves, Done: true}

	var buf bytes.Buffer
	require.NoError(t, u.Encode(&buf))

	assert.Equal(t,
		"0032have "+first.String()+"\n"+
			"0032have "+second.String()+"\n"+
			"0032have "+third.String()+"\n"+
			"0009done\n",
		buf.String())
	assert.Equal(t, []plumbing.Hash{first, plumbing.ZeroHash, second, first, third, second}, haves)
}
