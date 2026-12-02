package merkletrie_test

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/utils/merkletrie"
	"github.com/go-git/go-git/v6/utils/merkletrie/internal/fsnoder"
	"github.com/go-git/go-git/v6/utils/merkletrie/noder"
)

const retainTree = "(f(e(l<>) a(n(o(p())) k<>)) d<> h(j(i<> c<> m<>) b() g<>))"

type snapshot struct {
	path  noder.Path
	name  string
	nodes []noder.Noder
}

func takeSnapshot(p noder.Path) snapshot {
	return snapshot{path: p, name: p.String(), nodes: append([]noder.Noder(nil), p...)}
}

func requireUnchanged(t *testing.T, snaps []snapshot) {
	t.Helper()
	for i, s := range snaps {
		require.Equal(t, s.name, s.path.String(), "path #%d", i)
		require.Equal(t, len(s.nodes), len(s.path), "path #%d length", i)
		for j := range s.nodes {
			require.Same(t, s.nodes[j], s.path[j], "path #%d element %d", i, j)
		}
	}
}

func TestIterReturnedPathsSurviveLaterSteps(t *testing.T) {
	t.Parallel()

	tree, err := fsnoder.New(retainTree)
	require.NoError(t, err)

	for _, ops := range []string{"s", "n", "sn", "snn", "ssn", "nsns", "ssnsns"} {
		iter, err := merkletrie.NewIter(tree)
		require.NoError(t, err)

		var snaps []snapshot
		for done := false; !done; {
			for _, op := range ops {
				var p noder.Path
				if op == 's' {
					p, err = iter.Step()
				} else {
					p, err = iter.Next()
				}
				if err == io.EOF {
					done = true
					break
				}
				require.NoError(t, err)
				snaps = append(snaps, takeSnapshot(p))
			}
		}

		requireUnchanged(t, snaps)
	}
}

func TestIterFromPathReturnedPathsSurviveLaterSteps(t *testing.T) {
	t.Parallel()

	tree, err := fsnoder.New(retainTree)
	require.NoError(t, err)
	root := find(t, tree, "h")
	base := takeSnapshot(root)

	iter, err := merkletrie.NewIterFromPath(root)
	require.NoError(t, err)

	var snaps []snapshot
	for {
		p, err := iter.Step()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		snaps = append(snaps, takeSnapshot(p))
	}

	require.NotEmpty(t, snaps)
	requireUnchanged(t, snaps)
	requireUnchanged(t, []snapshot{base})
}

func TestIterPathsAreIndependentOfEachOther(t *testing.T) {
	t.Parallel()

	tree, err := fsnoder.New("(a(b<> c<>) d<>)")
	require.NoError(t, err)
	iter, err := merkletrie.NewIter(tree)
	require.NoError(t, err)

	a, _ := iter.Step()
	b, _ := iter.Step()
	c, _ := iter.Step()
	d, _ := iter.Step()

	require.Equal(t, []string{"a", "a/b", "a/c", "d"},
		[]string{a.String(), b.String(), c.String(), d.String()})

	// Appending to a returned path must not write into another one.
	_ = append(b, nil)
	require.Equal(t, "a/c", c.String())
}

func TestDiffTreeChangesKeepTheirPaths(t *testing.T) {
	t.Parallel()

	from, err := fsnoder.New("(a(x<1> y<1>) b(c(z<1>)) w<1>)")
	require.NoError(t, err)
	to, err := fsnoder.New("(a(x<2> y<2>) b(c(z<2>)) v<1>)")
	require.NoError(t, err)

	changes, err := merkletrie.DiffTree(from, to, fsnoder.HashEqual)
	require.NoError(t, err)

	type got struct{ action, path string }
	obtained := make([]got, 0, len(changes))
	for _, c := range changes {
		action, err := c.Action()
		require.NoError(t, err)
		p := c.To
		if action == merkletrie.Delete {
			p = c.From
		}
		if action == merkletrie.Modify {
			require.Equal(t, c.To.String(), c.From.String())
		}
		obtained = append(obtained, got{action.String(), p.String()})
	}

	require.ElementsMatch(t, []got{
		{"Modify", "a/x"},
		{"Modify", "a/y"},
		{"Modify", "b/c/z"},
		{"Insert", "v"},
		{"Delete", "w"},
	}, obtained)
}

func TestAddRecursiveChangesKeepTheirPaths(t *testing.T) {
	t.Parallel()

	tree, err := fsnoder.New(retainTree)
	require.NoError(t, err)

	changes := merkletrie.NewChanges()
	require.NoError(t, changes.AddRecursiveInsert(find(t, tree, "f")))

	paths := make([]string, 0, len(changes))
	for _, c := range changes {
		paths = append(paths, c.To.String())
	}
	require.Equal(t, []string{"f/a/k", "f/e/l"}, paths)
}
