package packp

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
)

func TestDecodeListV2(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		line          string
		key           string
		wantSupported bool
		wantValues    []string
	}{
		{name: "valueless", line: "object-format", key: "object-format", wantSupported: true},
		{name: "empty value is dropped", line: "object-format=", key: "object-format"},
		{name: "single value", line: "object-format=sha256", key: "object-format", wantSupported: true, wantValues: []string{"sha256"}},
		{name: "values are split on spaces", line: "fetch=shallow filter", key: "fetch", wantSupported: true, wantValues: []string{"shallow", "filter"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var buf bytes.Buffer
			_, err := pktline.Writef(&buf, "%s\n", tc.line)
			require.NoError(t, err)
			require.NoError(t, pktline.WriteFlush(&buf))

			var l capability.List
			n, err := DecodeListV2(&buf, &l)
			require.NoError(t, err)
			assert.Equal(t, pktline.Flush, n)
			assert.Equal(t, tc.wantSupported, l.Supports(tc.key))
			assert.Equal(t, tc.wantValues, l.Get(tc.key))
		})
	}
}

func TestDecodeListV2Truncated(t *testing.T) {
	t.Parallel()

	t.Run("empty stream without flush", func(t *testing.T) {
		t.Parallel()

		var l capability.List
		n, err := DecodeListV2(&bytes.Buffer{}, &l)
		require.NoError(t, err)
		assert.Equal(t, pktline.Flush, n)
	})

	t.Run("capability cut off before flush", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		pktline.WriteString(&buf, "object-format=sha1\n")

		var l capability.List
		_, err := DecodeListV2(&buf, &l)
		require.True(t, errors.Is(err, io.ErrUnexpectedEOF), "got %v", err)
		assert.True(t, l.Supports("object-format"))
	})
}
