package merkletrie

import (
	"bytes"
	"fmt"
	"io"
	"testing"

	"github.com/go-git/go-git/v6/utils/merkletrie/noder"
)

// chain is a lazily expanded noder: a directory "a" nested remaining
// times, ending in a file "f". Children are created on demand so that
// building a very deep chain costs nothing up front.
type chain struct {
	name      string
	remaining int
	hash      []byte
}

func newChain(depth int, leafHash byte) noder.Noder {
	return &chain{name: "", remaining: depth + 1, hash: []byte{leafHash}}
}

func (c *chain) Hash() []byte   { return c.hash }
func (c *chain) String() string { return c.name }
func (c *chain) Name() string   { return c.name }
func (c *chain) IsDir() bool    { return c.remaining > 0 }
func (c *chain) Skip() bool     { return false }

func (c *chain) NumChildren() (int, error) {
	if c.remaining == 0 {
		return 0, nil
	}
	return 1, nil
}

func (c *chain) Children() ([]noder.Noder, error) {
	switch c.remaining {
	case 0:
		return noder.NoChildren, nil
	case 1:
		return []noder.Noder{&chain{name: "f", hash: c.hash}}, nil
	default:
		return []noder.Noder{&chain{name: "a", remaining: c.remaining - 1, hash: c.hash}}, nil
	}
}

func chainsEqual(a, b noder.Hasher) bool { return bytes.Equal(a.Hash(), b.Hash()) }

var deepDepths = []int{1000, 5000, 20000}

func BenchmarkDeepIterStep(b *testing.B) {
	for _, d := range deepDepths {
		b.Run(fmt.Sprintf("depth=%d", d), func(b *testing.B) {
			root := newChain(d, 1)
			b.ReportAllocs()
			for b.Loop() {
				it, err := NewIter(root)
				if err != nil {
					b.Fatal(err)
				}
				for {
					if _, err := it.Step(); err == io.EOF {
						break
					} else if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func BenchmarkDeepDiffTree(b *testing.B) {
	for _, d := range deepDepths {
		b.Run(fmt.Sprintf("depth=%d/insert", d), func(b *testing.B) {
			root := newChain(d, 1)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := DiffTree(nil, root, chainsEqual); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("depth=%d/modify-leaf", d), func(b *testing.B) {
			from, to := newChain(d, 1), newChain(d, 2)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := DiffTree(from, to, chainsEqual); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
