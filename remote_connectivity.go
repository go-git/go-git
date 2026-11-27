package git

import (
	"bytes"
	"container/heap"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage"
)

// Marks on the commits of a fetchCheck. A commit can carry both: it is then
// part of what the repository held, and where the fetched history joins it.
const (
	// fetched marks a commit that a wanted object reaches.
	fetched uint8 = 1 << iota
	// held marks a commit that a local reference reached before the fetch.
	held
)

// fetchCheck looks for the objects a fetch should have brought: every
// commit, tree and blob that the wanted objects reach and that the local
// references did not reach before the fetch.
//
// An object that is merely in storage counts for nothing, as a fetch that
// failed earlier leaves its objects behind without a reference to them. Only
// history under a local reference, and an object found complete by this
// check, is taken as complete.
//
// The work follows what was fetched, not the size of the repository or the
// number of its references. Which commits are new is settled on the commit
// graph alone. Of a new commit's tree only the entries that differ from the
// trees of the parents the repository held are read.
type fetchCheck struct {
	s       storage.Storer
	shallow map[plumbing.Hash]struct{}

	// known are the objects local references pointed at before the fetch
	// that the walk has not come across. They cost nothing while they
	// stay here: a fetch that continues a local branch finds that branch's
	// commit by its hash and never reads the others.
	known map[plumbing.Hash]struct{}

	// queue holds the commits whose parents are still to be marked, the
	// newest first, and marks what is known of each commit so far.
	queue commitsByDate
	marks map[plumbing.Hash]uint8
	// queued counts the entries of queue per commit, and unsettled those
	// of commits marked fetched only: the walk goes on while one is left.
	queued    map[plumbing.Hash]int
	unsettled int

	// candidates are the commits that left the queue marked fetched only,
	// in that order, and orphans the parents that could not be read. What
	// either means is settled by the marks at the end of the walk.
	candidates []fetchedCommit
	orphans    []missingParent

	// complete holds the trees and blobs this check has found complete.
	complete map[plumbing.Hash]struct{}
}

// missingParent is a parent commit that is not in storage. That is no fault
// in history the repository held, which may end early.
type missingParent struct {
	child, parent plumbing.Hash
	err           error
}

// fetchedCommit is what the check keeps of a commit it may have to verify.
type fetchedCommit struct {
	hash, tree plumbing.Hash
	parents    []plumbing.Hash
}

// commitsByDate is a heap of commits with the newest on top.
type commitsByDate []*object.Commit

func (q commitsByDate) Len() int           { return len(q) }
func (q commitsByDate) Less(i, j int) bool { return q[i].Committer.When.After(q[j].Committer.When) }
func (q commitsByDate) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *commitsByDate) Push(c any)        { *q = append(*q, c.(*object.Commit)) }
func (q *commitsByDate) Pop() any {
	last := len(*q) - 1
	c := (*q)[last]
	(*q)[last] = nil
	*q = (*q)[:last]
	return c
}

// missingObject reports that the object hash, needed as described by what, is
// not in storage. Any other failure to read it is returned as it is: only an
// absent object says that the remote did not send it.
func missingObject(what string, hash plumbing.Hash, err error) error {
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return fmt.Errorf("%w: missing %s %s: %w", ErrIncompleteFetch, what, hash, err)
	}
	return fmt.Errorf("reading %s %s: %w", what, hash, err)
}

// readsPerCommit is how many references' commits the walk may leave unread
// for every commit it takes for fetched. Checking a commit means reading its
// changed trees and those of its parents, several reads where marking a
// reference costs one.
const readsPerCommit = 16

// run checks the history that wants reach.
func (c *fetchCheck) run(wants []plumbing.Hash) error {
	for _, want := range wants {
		if err := c.want(want); err != nil {
			return err
		}
	}
	if err := c.walk(false); err != nil {
		return err
	}

	err := c.verify()
	if !errors.Is(err, ErrIncompleteFetch) || (len(c.known) == 0 && c.queue.Len() == 0) {
		return err
	}
	// The walk stopped as soon as it could, and may not have looked at
	// every reference. A commit taken for fetched can then be one the
	// repository held, and what is missing below it no fault of this
	// fetch. Settle that before reporting it.
	if err := c.markKnown(); err != nil {
		return err
	}
	if err := c.walk(true); err != nil {
		return err
	}
	return c.verify()
}

// walk marks the parents of the queued commits, the newest commit first. It
// ends when no queued commit is marked fetched only: whatever such a commit
// reaches is then known to be held. With all set it empties the queue.
func (c *fetchCheck) walk(all bool) error {
	for c.queue.Len() > 0 && (all || c.unsettled > 0) {
		commit := heap.Pop(&c.queue).(*object.Commit)
		if c.queued[commit.Hash]--; c.queued[commit.Hash] == 0 {
			delete(c.queued, commit.Hash)
		}
		mark := c.marks[commit.Hash]
		if mark == fetched {
			c.unsettled--
			c.candidates = append(c.candidates, fetchedCommit{commit.Hash, commit.TreeHash, commit.ParentHashes})

			// A branch that starts at a commit below every reference
			// runs on into history the repository held. Reading the
			// local references' commits shows where that history
			// begins; it is put off until the commits taken for
			// fetched would cost as much to check.
			if len(c.known) > 0 && len(c.candidates)*readsPerCommit > len(c.known) {
				if err := c.markKnown(); err != nil {
					return err
				}
			}
		}

		if _, shallow := c.shallow[commit.Hash]; shallow {
			continue
		}
		for _, parent := range commit.ParentHashes {
			parentMark := mark
			if _, ok := c.known[parent]; ok {
				delete(c.known, parent)
				parentMark |= held
			}
			if c.marks[parent]|parentMark == c.marks[parent] {
				continue
			}
			parentCommit, err := object.GetCommit(c.s, parent)
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				c.orphans = append(c.orphans, missingParent{commit.Hash, parent, err})
				continue
			}
			if err != nil {
				return missingObject("commit", parent, err)
			}
			c.mark(parentCommit, parentMark)
		}
	}
	return nil
}

// verify checks every commit that the walk left marked fetched only: that
// its parents are there, and its tree with all that the tree holds.
func (c *fetchCheck) verify() error {
	for _, orphan := range c.orphans {
		if c.marks[orphan.child]&held == 0 {
			return missingObject("parent commit", orphan.parent, orphan.err)
		}
	}

	// The oldest first, so that a commit finds the trees it shares with
	// its fetched parents complete already.
	for _, commit := range slices.Backward(c.candidates) {
		if c.marks[commit.hash]&held != 0 {
			continue
		}
		var heldTrees []plumbing.Hash
		if _, shallow := c.shallow[commit.hash]; !shallow {
			for _, parent := range commit.parents {
				if c.marks[parent]&held == 0 {
					continue
				}
				parentCommit, err := object.GetCommit(c.s, parent)
				if err != nil {
					return err
				}
				heldTrees = append(heldTrees, parentCommit.TreeHash)
			}
		}
		if err := c.tree(commit.tree, heldTrees); err != nil {
			return err
		}
	}
	return nil
}

// want puts a wanted object into the check. A tag leads to the object it
// points at; a tree or a blob wanted for itself is checked at once.
func (c *fetchCheck) want(hash plumbing.Hash) error {
	for {
		o, err := c.s.EncodedObject(plumbing.AnyObject, hash)
		if err != nil {
			return missingObject("wanted object", hash, err)
		}
		switch o.Type() {
		case plumbing.TagObject:
			tag, err := object.DecodeTag(c.s, o)
			if err != nil {
				return err
			}
			hash = tag.Target
		case plumbing.CommitObject:
			commit, err := object.DecodeCommit(c.s, o)
			if err != nil {
				return err
			}
			mark := fetched
			if _, ok := c.known[hash]; ok {
				delete(c.known, hash)
				mark |= held
			}
			c.mark(commit, mark)
			return nil
		case plumbing.TreeObject:
			return c.tree(hash, nil)
		default:
			return nil
		}
	}
}

// mark adds mark to what is known of commit and queues it, so that its
// parents get the mark too.
func (c *fetchCheck) mark(commit *object.Commit, mark uint8) {
	before := c.marks[commit.Hash]
	after := before | mark
	if after == before {
		return
	}
	c.marks[commit.Hash] = after
	if before == fetched {
		c.unsettled -= c.queued[commit.Hash]
	}
	heap.Push(&c.queue, commit)
	c.queued[commit.Hash]++
	if after == fetched {
		c.unsettled++
	}
}

// markKnown marks the commits that local references pointed at as held, and
// queues them. A reference to an object that is not there, or that leads to
// no commit, marks nothing.
func (c *fetchCheck) markKnown() error {
	for hash := range c.known {
		for {
			o, err := c.s.EncodedObject(plumbing.AnyObject, hash)
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				break
			}
			if err != nil {
				return err
			}
			if o.Type() == plumbing.TagObject {
				tag, err := object.DecodeTag(c.s, o)
				if err != nil {
					return err
				}
				hash = tag.Target
				continue
			}
			if o.Type() == plumbing.CommitObject {
				commit, err := object.DecodeCommit(c.s, o)
				if err != nil {
					return err
				}
				c.mark(commit, held)
			}
			break
		}
	}
	c.known = nil
	return nil
}

// tree checks that the tree hash is complete: that it is in storage with
// every tree and blob below it. heldTrees are the trees at the same path in
// the commits the repository held. An entry that one of them has too, under
// the same name, is complete with that tree and is not looked at.
//
// The tree is read as it is stored, entry by entry, as a "mode name\0id"
// record each. Building an object.Tree of it takes several allocations an
// entry, which on a whole history is most of what this check would allocate.
func (c *fetchCheck) tree(hash plumbing.Hash, heldTrees []plumbing.Hash) error {
	if _, ok := c.complete[hash]; ok || slices.Contains(heldTrees, hash) {
		return nil
	}

	o, err := c.s.EncodedObject(plumbing.TreeObject, hash)
	if err != nil {
		return missingObject("tree", hash, err)
	}
	reader, err := o.Reader()
	if err != nil {
		return err
	}
	entries := make([]byte, o.Size())
	_, err = io.ReadFull(reader, entries)
	if closeErr := reader.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("reading tree %s: %w", hash, err)
	}

	before := make([]*object.Tree, 0, len(heldTrees))
	for _, heldTree := range heldTrees {
		t, err := object.GetTree(c.s, heldTree)
		// A held tree that is not there cannot vouch for anything. That
		// is a fault of the repository, not of this fetch.
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		before = append(before, t)
	}

	for len(entries) > 0 {
		space := bytes.IndexByte(entries, ' ')
		end := bytes.IndexByte(entries, 0)
		if space < 0 || end < space || len(entries) < end+1+hash.Size() {
			return fmt.Errorf("%w: tree %s", object.ErrMalformedTree, hash)
		}
		var mode filemode.FileMode
		for _, digit := range entries[:space] {
			mode = mode<<3 | filemode.FileMode(digit-'0')
		}
		name := entries[space+1 : end]
		id, _ := plumbing.FromBytes(entries[end+1 : end+1+hash.Size()])
		entries = entries[end+1+hash.Size():]

		// The type bits of the mode: a directory, or a commit of
		// another repository, which is not part of this one.
		const typeBits = 0o170000
		isTree := mode&typeBits == filemode.Dir
		if mode&typeBits == filemode.Submodule {
			continue
		}
		if _, ok := c.complete[id]; ok {
			continue
		}

		unchanged := false
		var heldBelow []plumbing.Hash
		for _, t := range before {
			was, err := t.FindEntry(string(name))
			if err != nil || (was.Mode == filemode.Dir) != isTree {
				continue
			}
			if was.Hash == id {
				unchanged = true
				break
			}
			heldBelow = append(heldBelow, was.Hash)
		}
		if unchanged {
			continue
		}

		if isTree {
			if err := c.tree(id, heldBelow); err != nil {
				return err
			}
			continue
		}
		if err := c.s.HasEncodedObject(id); err != nil {
			return missingObject("blob", id, err)
		}
		c.complete[id] = struct{}{}
	}

	c.complete[hash] = struct{}{}
	return nil
}
