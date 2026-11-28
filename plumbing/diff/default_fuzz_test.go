package diff

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func FuzzDefaultEdits(f *testing.F) {
	f.Add([]byte("one\nold\n"), []byte("one\nnew\n"))
	f.Add([]byte("\xff\x00"), []byte("\xff\x00\n"))
	f.Fuzz(func(t *testing.T, oldContent, newContent []byte) {
		result, err := NewDefault().Diff(context.Background(), oldContent, newContent, Options{})
		require.NoError(t, err)
		records := func(data []byte) [][]byte {
			lines := bytes.SplitAfter(data, []byte{'\n'})
			if len(lines[len(lines)-1]) == 0 {
				lines = lines[:len(lines)-1]
			}
			return lines
		}
		oldLines, newLines := records(oldContent), records(newContent)
		var actual bytes.Buffer
		oldPos, newPos := 0, 0
		for edit := range result.Edits() {
			require.GreaterOrEqual(t, edit.Before.Start, oldPos)
			require.GreaterOrEqual(t, edit.After.Start, newPos)
			require.GreaterOrEqual(t, edit.Before.End, edit.Before.Start)
			require.GreaterOrEqual(t, edit.After.End, edit.After.Start)
			require.LessOrEqual(t, edit.Before.End, len(oldLines))
			require.LessOrEqual(t, edit.After.End, len(newLines))
			require.Equal(t, edit.Before.Start-oldPos, edit.After.Start-newPos)
			for _, line := range oldLines[oldPos:edit.Before.Start] {
				actual.Write(line)
			}
			for _, line := range newLines[edit.After.Start:edit.After.End] {
				actual.Write(line)
			}
			oldPos = edit.Before.End
			newPos = edit.After.End
		}
		require.Equal(t, len(oldLines)-oldPos, len(newLines)-newPos)
		for _, line := range oldLines[oldPos:] {
			actual.Write(line)
		}
		require.Equal(t, string(newContent), actual.String())
	})
}
