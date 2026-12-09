package xdiff

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/go-git/go-git/v6/plumbing/diff"
)

func FuzzRoundTrip(f *testing.F) {
	f.Add([]byte("same\n\x00\xff\nold"), []byte("same\n\x00\xfe\nnew"))
	f.Add([]byte{}, []byte("added"))
	f.Add([]byte("removed\n"), []byte{})
	f.Add([]byte("equal"), []byte("equal"))
	f.Fuzz(func(t *testing.T, old, updated []byte) {
		r, err := New(nil).Diff(context.Background(), old, updated, diff.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(old, updated) {
			if len(slices.Collect(r.Edits())) != 0 {
				t.Fatal("equal inputs have edits")
			}
			return
		}
		var gotOld, gotNew bytes.Buffer
		for h, err := range r.Hunks(context.Background(), diff.HunkOptions{Context: max(len(old), len(updated))}) {
			if err != nil {
				t.Fatal(err)
			}
			before, after := 0, 0
			for _, line := range h.Lines {
				if line.Operation != diff.Insert {
					gotOld.Write(line.Content)
					before++
				}
				if line.Operation != diff.Delete {
					gotNew.Write(line.Content)
					after++
				}
			}
			if before != h.Before.End-h.Before.Start || after != h.After.End-h.After.Start {
				t.Fatal("line counts do not match hunk ranges")
			}
		}
		if !bytes.Equal(gotOld.Bytes(), old) || !bytes.Equal(gotNew.Bytes(), updated) {
			t.Fatal("hunk records do not reconstruct inputs")
		}
	})
}
