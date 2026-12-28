// Package index provides a merkletrie noder implementation for git index entries.
package index

import (
	"path"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/format/index"
	"github.com/go-git/go-git/v6/utils/merkletrie/noder"
)

// The node represents a index.Entry or a directory inferred from the path
// of all entries. It implements the interface noder.Noder of merkletrie
// package.
//
// This implementation implements a "standard" hash method being able to be
// compared with any other noder.Noder implementation inside of go-git
type node struct {
	path     string
	parent   *node
	entry    *index.Entry
	children []noder.Noder
	isDir    bool
	skip     bool

	// treeHash is the tree a directory holds per the cache-tree, if hasTree.
	treeHash plumbing.Hash
	hasTree  bool

	upholdExecutableBit bool
}

// RootNodeOptions contains configuration for the root node.
type RootNodeOptions struct {
	UpholdExecutableBit bool

	// CacheTree hashes a directory as the tree recorded for it in the
	// index's cache-tree (idx.Cache, the TREE extension), when that entry is
	// valid and covers as many entries as the index holds below the
	// directory. A diff against a tree then skips a directory whose tree is
	// unchanged without reading it, as Git does through its cache-tree, so
	// that subtree may be absent from storage. Other directories hash to
	// zero, so a diff always descends into them.
	//
	// The cache-tree must describe idx.Entries. That holds for an index
	// decoded from a file; an index whose entries were changed since must
	// have the changed directories invalidated with Index.InvalidateCache,
	// or be pruned with Index.PruneCache; go-git does the latter before it
	// stores an index.
	CacheTree bool
}

// NewRootNode returns the root node of a computed tree from a index.Index,
func NewRootNode(idx *index.Index) noder.Noder {
	return NewRootNodeWithOptions(idx, RootNodeOptions{UpholdExecutableBit: true})
}

// childKey identifies a child of a directory node by its name, so that
// walks over a deep tree look nodes up without building their paths.
type childKey struct {
	parent *node
	name   string
}

// NewRootNodeWithOptions returns the root node of a computed tree from a index.Index,
func NewRootNodeWithOptions(idx *index.Index, options RootNodeOptions) noder.Noder {
	const rootNode = ""

	m := map[string]*node{rootNode: {isDir: true}}
	kids := map[childKey]*node{}
	leaves := make([]*node, len(idx.Entries))

	for ei, e := range idx.Entries {
		parts := strings.Split(e.Name, string("/"))

		var fullpath string
		for _, part := range parts {
			parent := fullpath
			fullpath = path.Join(fullpath, part)

			// It's possible that the first occurrence of subdirectory is skipped.
			// The parent node can be created with SkipWorktree set to true, but
			// if any future children do not skip their subtree, the entire lineage
			// of the tree needs to have this value set to false so that subdirectories
			// are not ignored.
			if parentNode, ok := m[fullpath]; ok {
				if !e.SkipWorktree {
					parentNode.skip = false
				}
				continue
			}

			n := &node{path: fullpath, parent: m[parent], skip: e.SkipWorktree, upholdExecutableBit: options.UpholdExecutableBit}
			if fullpath == e.Name {
				n.entry = e
			} else {
				n.isDir = true
			}

			m[n.path] = n
			m[parent].children = append(m[parent].children, n)
			kids[childKey{n.parent, path.Base(n.path)}] = n
		}
		leaves[ei] = m[fullpath]
	}

	if options.CacheTree && idx.Cache != nil {
		applyCacheTree(m[rootNode], kids, leaves, idx)
	}

	return m[rootNode]
}

// applyCacheTree gives each directory below root the hash of its tree from
// idx's cache-tree, where that entry is valid and covers exactly the index
// entries below the directory, none of which is a conflict stage or an
// intent to add, as no tree can be written from those. An all-zero hash is
// not used either, as it names no tree. leaves holds the node of each entry
// of idx.
func applyCacheTree(root *node, kids map[childKey]*node, leaves []*node, idx *index.Index) {
	trees, ok := cacheTrees(idx.Cache.Entries, root, kids)
	if !ok || len(trees) == 0 {
		return
	}

	type span struct {
		entries int
		untreed bool
	}
	spans := make(map[*node]*span, len(trees))
	for dir := range trees {
		spans[dir] = &span{}
	}

	for i, e := range idx.Entries {
		untreed := e.Stage != 0 || e.IntentToAdd
		for dir := leaves[i].parent; dir != nil; dir = dir.parent {
			if s, ok := spans[dir]; ok {
				s.entries++
				s.untreed = s.untreed || untreed
			}
		}
	}

	for n, t := range trees {
		s := spans[n]
		if !n.isDir || t.Hash.IsZero() || s.untreed || s.entries != t.Entries {
			continue
		}
		n.treeHash = t.Hash
		n.hasTree = true
	}
}

// cacheTrees returns the valid entries of a cache-tree by directory node,
// for the directories below root. It reports false when the entries do not
// form a single tree in pre-order, or when two subtrees of a directory have
// the same name, so that none of them can be placed.
//
// The walk is iterative and looks directories up by parent and name, so a
// crafted cache-tree nested far deeper than the index, or one that matches a
// deep index, is walked in time and memory linear in its depth.
func cacheTrees(entries []index.TreeEntry, root *node, kids map[childKey]*node) (map[*node]index.TreeEntry, bool) {
	if len(entries) == 0 || entries[0].Path != "" || entries[0].Trees < 0 {
		return nil, false
	}

	type frame struct {
		// dir is the directory's node, if it is one of the index.
		dir   *node
		trees int
	}

	trees := make(map[*node]index.TreeEntry)
	placed := make(map[*node]struct{})
	if entries[0].Entries > 0 {
		trees[root] = entries[0]
	}
	stack := []frame{{dir: root, trees: entries[0].Trees}}
	pos := 1
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.trees == 0 {
			stack = stack[:len(stack)-1]
			continue
		}
		top.trees--

		if pos >= len(entries) {
			return nil, false
		}
		e := entries[pos]
		pos++
		name := e.Path
		if name == "" || name == "." || name == ".." || strings.Contains(name, "/") || e.Trees < 0 {
			return nil, false
		}

		child := frame{trees: e.Trees}
		if top.dir != nil {
			if n, ok := kids[childKey{top.dir, name}]; ok && n.isDir {
				if _, dup := placed[n]; dup {
					return nil, false
				}
				placed[n] = struct{}{}
				child.dir = n
				if e.Entries > 0 {
					trees[n] = e
				}
			}
		}
		stack = append(stack, child)
	}

	if pos != len(entries) {
		return nil, false
	}
	return trees, true
}

func (n *node) String() string {
	return n.path
}

func (n *node) Skip() bool {
	return n.skip
}

// Hash the hash of a filesystem is a 24-byte slice, is the result of
// concatenating the computed plumbing.Hash of the file as a Blob and its
// plumbing.FileMode; that way the difftree algorithm will detect changes in the
// contents of files and also in their mode.
//
// If the node is computed and not based on a index.Entry the hash is equals
// to a 24-bytes slices of zero values, unless RootNodeOptions.CacheTree gave
// it the hash of its tree, which is then followed by the directory mode, as
// a tree noder's is.
func (n *node) Hash() []byte {
	if n.entry == nil {
		if n.hasTree {
			return append(n.treeHash.Bytes(), filemode.Dir.Bytes()...)
		}
		return make([]byte, 24)
	}

	mode := n.entry.Mode
	if mode == filemode.Executable && !n.upholdExecutableBit {
		mode = filemode.Regular
	}

	return append(n.entry.Hash.Bytes(), mode.Bytes()...)
}

func (n *node) Name() string {
	return path.Base(n.path)
}

func (n *node) IsDir() bool {
	return n.isDir
}

func (n *node) Children() ([]noder.Noder, error) {
	return n.children, nil
}

func (n *node) NumChildren() (int, error) {
	return len(n.children), nil
}
