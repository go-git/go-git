package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage"
)

// objectKind is what a lookup found behind a hash.
type objectKind uint8

const (
	kindUnknown  objectKind = iota // not looked up yet
	kindAbsent                     // the server does not have it
	kindCommit                     // a commit, read into date and parents
	kindOtherObj                   // an object that is not a commit
)

// evalVerdict is what one evaluation concluded about a commit.
type evalVerdict uint8

const (
	verdictNone    evalVerdict = iota // not part of this evaluation
	verdictPending                    // discovered, not decided yet
	verdictReaches                    // has a parent the client has, or a parent that reaches
	verdictMisses                     // none of the above
)

// seenObject is what the server learned about one hash, from a have, a want
// or a parent link. Hashes are numbered in the order they are first seen, and
// parent links use the numbers.
type seenObject struct {
	date    int64   // committer time of a commit
	parents []int32 // the commit's parents, none for a commit whose history is cut
	kind    objectKind

	// implied is set on every have the client sent and on the parents of its
	// commit haves, which the client is taken to have too. isHave is set on
	// the commit haves themselves, whose parents were then marked.
	implied bool
	isHave  bool

	// verdict holds for the evaluation numbered round only, and so does
	// firstChild, the head of the list of region commits that name this
	// one as a parent (see sharedHaves.links), or -1.
	round      uint32
	verdict    evalVerdict
	firstChild int32
}

// childLink is one element of a list of children, see sharedHaves.links.
type childLink struct{ child, next int32 }

// sharedHaves follows a v0/v1 or v2 negotiation: which of the haves the
// client has sent are objects the server has, which of them a client with
// only the earlier ones would have made redundant, and whether the server
// knows enough to stop negotiating.
//
// The server knows enough once the client has sent some object the server
// has, and every want that peels to a commit is a commit the client has or
// leads to one through parent links. Parent links are not
// followed into a commit older than the oldest commit the client has sent,
// except from a want itself. A want reaching an older want therefore only
// counts when that older want was settled earlier in the same evaluation, so
// the answer depends on the order of the wants; the binary shows it in the
// cases of TestUploadPackV1NegotiationOnSkewedHistoryMatchesCanonical.
//
// The answers are those of git in a repository without a commit-graph file.
// With one, git can answer in another round on a history whose dates run
// against its parent links, and sharedHaves does not read the file, see
// TestUploadPackV1NegotiationIgnoresCommitGraph.
type sharedHaves struct {
	st storage.Storer

	// fresh lists the shared haves that no earlier have implied, in the
	// order they came, and latest is the last shared have of any kind.
	fresh  []plumbing.Hash
	latest plumbing.Hash

	objects []seenObject
	hashes  []plumbing.Hash // hashes[i] is the hash of objects[i]

	// parentIDs backs the parents of all commits read so far, so that reading
	// a commit does not allocate for its parent list.
	parentIDs []int32
	index     map[plumbing.Hash]int32
	cut       map[plumbing.Hash]struct{}

	// cutoff is the oldest committer time among the commit haves, and
	// cutoffSet says whether there is one. A have dated at the epoch leaves
	// it unset, which is what the binary does, see
	// TestUploadPackV1NegotiationAfterAHaveDatedAtTheEpochMatchesCanonical;
	// the next have then sets it.
	cutoff    int64
	cutoffSet bool

	wants      []plumbing.Hash
	wantsReady bool
	byDate     []int32 // wants that peel to a commit, oldest first

	// stale says that haves came in since the last evaluation that can
	// change its answer, and enough holds the answer of that evaluation.
	stale  bool
	enough bool
	round  uint32

	// Scratch space of one evaluation, kept to avoid allocating it again.
	region []int32
	spread []int32

	// links holds the parent-to-child edges of the region as linked lists:
	// link i says that child links[i].child names, as a parent, the commit
	// whose list it is on, and links[i].next is the next link on that list.
	links []childLink
}

// newSharedHaves starts the negotiation for wants. A commit in cut, or one
// the repository itself marks as shallow, is taken to have no parents.
func newSharedHaves(st storage.Storer, wants, cut []plumbing.Hash) (*sharedHaves, error) {
	shallows, err := st.Shallow()
	if err != nil {
		return nil, fmt.Errorf("reading shallow commits: %w", err)
	}
	s := &sharedHaves{
		st:    st,
		wants: wants,
		index: map[plumbing.Hash]int32{},
		cut:   make(map[plumbing.Hash]struct{}, len(cut)+len(shallows)),
		stale: true,
	}
	for _, h := range slices.Concat(cut, shallows) {
		s.cut[h] = struct{}{}
	}
	return s, nil
}

// number returns the number of h, allocating one when h is new.
func (s *sharedHaves) number(h plumbing.Hash) int32 {
	if id, ok := s.index[h]; ok {
		return id
	}
	id := int32(len(s.objects))
	s.objects = append(s.objects, seenObject{firstChild: -1})
	s.hashes = append(s.hashes, h)
	s.index[h] = id
	return id
}

// look finds out once what object id is: a commit is read, anything else is
// only checked for existence, so that naming a large blob costs no read of it.
func (s *sharedHaves) look(id int32) error {
	if s.objects[id].kind != kindUnknown {
		return nil
	}
	h := s.hashes[id]
	obj, err := s.st.EncodedObject(plumbing.CommitObject, h)
	switch {
	case err == nil:
		commit, err := object.DecodeCommit(s.st, obj)
		if err != nil {
			return fmt.Errorf("decoding commit %s: %w", h, err)
		}
		var parents []int32
		if _, cut := s.cut[h]; !cut {
			first := len(s.parentIDs)
			for _, p := range commit.ParentHashes {
				id := s.number(p)
				s.parentIDs = append(s.parentIDs, id)
			}
			parents = s.parentIDs[first:len(s.parentIDs):len(s.parentIDs)]
		}
		s.objects[id].kind = kindCommit
		s.objects[id].date = commit.Committer.When.Unix()
		s.objects[id].parents = parents
	case errors.Is(err, plumbing.ErrObjectNotFound):
		switch err := s.st.HasEncodedObject(h); {
		case err == nil:
			s.objects[id].kind = kindOtherObj
		case errors.Is(err, plumbing.ErrObjectNotFound):
			s.objects[id].kind = kindAbsent
		default:
			return fmt.Errorf("looking up %s: %w", h, err)
		}
	default:
		return fmt.Errorf("reading %s: %w", h, err)
	}
	return nil
}

// receive takes one have from the client and reports whether the server has
// the object. A commit have implies its parents too, which the client then
// has as well.
func (s *sharedHaves) receive(h plumbing.Hash) (bool, error) {
	id := s.number(h)
	if err := s.look(id); err != nil {
		return false, err
	}
	o := &s.objects[id]
	if o.kind == kindAbsent {
		return false, nil
	}

	s.latest = h
	if !o.implied {
		o.implied = true
		s.fresh = append(s.fresh, h)
	}
	if o.kind != kindCommit {
		return true, nil
	}

	if !o.isHave {
		o.isHave = true
		s.stale = true
	}
	if !s.cutoffSet || o.date < s.cutoff {
		set := o.date != 0
		s.stale = s.stale || s.cutoff != o.date || s.cutoffSet != set
		s.cutoff, s.cutoffSet = o.date, set
	}
	for _, p := range o.parents {
		s.objects[p].implied = true
	}
	return true, nil
}

// knowsEnough reports whether the haves received so far are enough for the
// server to stop negotiating. The answer is reused until a commit have comes
// in that was not received before.
func (s *sharedHaves) knowsEnough(ctx context.Context) (bool, error) {
	if len(s.fresh) == 0 {
		return false, nil
	}
	if !s.stale {
		return s.enough, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !s.wantsReady {
		if err := s.peelWants(); err != nil {
			return false, err
		}
	}

	s.round++
	enough := true
	for _, want := range s.byDate {
		reaches, err := s.settle(ctx, want)
		if err != nil {
			return false, err
		}
		if !reaches {
			enough = false
			break
		}
	}
	s.enough, s.stale = enough, false
	return enough, nil
}

// peelWants resolves the wants to commits, once, and orders them by commit
// date, wants of one date in the order they were asked for. A want that is
// not a commit and does not lead to one through tags asks for no history, so
// it is left out, and so is a tag whose target the server lacks. A want the
// server lacks altogether is an error.
func (s *sharedHaves) peelWants() error {
	var peeled []int32
	for _, want := range s.wants {
		h := want
		for {
			id := s.number(h)
			if err := s.look(id); err != nil {
				return err
			}
			kind := s.objects[id].kind
			if kind == kindCommit {
				peeled = append(peeled, id)
				break
			}
			if kind == kindAbsent {
				if h == want {
					return fmt.Errorf("want %s: %w", want, plumbing.ErrObjectNotFound)
				}
				break
			}
			obj, err := s.st.EncodedObject(plumbing.TagObject, h)
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				break
			}
			if err != nil {
				return fmt.Errorf("reading %s: %w", h, err)
			}
			tag, err := object.DecodeTag(s.st, obj)
			if err != nil {
				return fmt.Errorf("decoding tag %s: %w", h, err)
			}
			h = tag.Target
		}
	}
	slices.SortStableFunc(peeled, func(a, b int32) int {
		return cmp.Compare(s.objects[a].date, s.objects[b].date)
	})
	s.byDate, s.wantsReady = peeled, true
	return nil
}

// settle decides whether the commit want reaches a commit the client has, and
// records that verdict for every commit it looked at, so that a later want
// meeting one of them takes the verdict as it stands, whether or not the
// commit would reach a common one now that more commits are decided.
//
// It looks at the region of commits that can be entered from want: the
// parents of an entered commit that are not implied by the client, not yet
// decided in this evaluation, and not older than the cutoff. The want itself
// is entered whatever its date. A commit in the region reaches if one of its
// parents is implied or reaches, so the verdicts follow from the commits
// that have an implied or already reaching parent, spread down the region's
// child links.
func (s *sharedHaves) settle(ctx context.Context, want int32) (bool, error) {
	if s.objects[want].implied {
		return true, nil
	}
	if s.objects[want].round == s.round && s.objects[want].verdict == verdictReaches {
		return true, nil
	}

	s.region = append(s.region[:0], want)
	s.links = s.links[:0]
	s.spread = s.spread[:0]
	s.enter(want)
	for next := 0; next < len(s.region); next++ {
		if next%256 == 255 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		x := s.region[next]
		reaches := false
		for _, p := range s.objects[x].parents {
			if s.objects[p].kind == kindUnknown {
				if err := s.look(p); err != nil {
					return false, err
				}
			}
			po := &s.objects[p]
			switch {
			case po.implied:
				reaches = true
			case po.round == s.round && po.verdict == verdictPending:
				s.link(p, x)
			case po.round == s.round:
				reaches = reaches || po.verdict == verdictReaches
			case po.kind == kindCommit && (!s.cutoffSet || po.date >= s.cutoff):
				s.enter(p)
				s.region = append(s.region, p)
				s.link(p, x)
			}
		}
		if reaches {
			s.reach(x)
		}
	}

	for len(s.spread) > 0 {
		x := s.spread[len(s.spread)-1]
		s.spread = s.spread[:len(s.spread)-1]
		for i := s.objects[x].firstChild; i >= 0; i = s.links[i].next {
			s.reach(s.links[i].child)
		}
	}
	for _, x := range s.region {
		if s.objects[x].verdict == verdictPending {
			s.objects[x].verdict = verdictMisses
		}
	}
	return s.objects[want].verdict == verdictReaches, nil
}

// enter adds x to the region of the current evaluation.
func (s *sharedHaves) enter(x int32) {
	s.objects[x].round = s.round
	s.objects[x].verdict = verdictPending
	s.objects[x].firstChild = -1
}

// link records that child names parent as one of its parents.
func (s *sharedHaves) link(parent, child int32) {
	s.links = append(s.links, childLink{child: child, next: s.objects[parent].firstChild})
	s.objects[parent].firstChild = int32(len(s.links) - 1)
}

// reach records that x reaches a commit the client has, once.
func (s *sharedHaves) reach(x int32) {
	if s.objects[x].verdict == verdictPending {
		s.objects[x].verdict = verdictReaches
		s.spread = append(s.spread, x)
	}
}
