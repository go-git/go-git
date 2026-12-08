package git

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol"
	"github.com/go-git/go-git/v6/storage/memory"
)

// servePack serves a repository over smart HTTP whose only reference, ref,
// is at tip, and answers every fetch with pack, whatever the client asked
// for. It speaks protocol v0 and, to a client that asks for it, v2. A fetch
// with a depth is answered with the lines of shallowInfo.
func servePack(s *RemoteSuite, ref plumbing.ReferenceName, tip plumbing.Hash, pack []byte, shallowInfo ...string) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v2 := strings.Contains(r.Header.Get("Git-Protocol"), "version=2")
		body, _ := io.ReadAll(r.Body)

		switch {
		case strings.HasSuffix(r.URL.Path, "/info/refs") && v2:
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			for _, line := range []string{"version 2\n", "ls-refs\n", "fetch=shallow\n"} {
				_, _ = pktline.WriteString(w, line)
			}
			_ = pktline.WriteFlush(w)
		case strings.HasSuffix(r.URL.Path, "/info/refs"):
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = pktline.WriteString(w, "# service=git-upload-pack\n")
			_ = pktline.WriteFlush(w)
			_, _ = pktline.WriteString(w, tip.String()+" "+ref.String()+"\x00multi_ack_detailed shallow\n")
			_ = pktline.WriteFlush(w)
		case bytes.Contains(body, []byte("command=ls-refs")):
			_, _ = pktline.WriteString(w, tip.String()+" "+ref.String()+"\n")
			_ = pktline.WriteFlush(w)
		case v2:
			if bytes.Contains(body, []byte("deepen ")) {
				_, _ = pktline.WriteString(w, "shallow-info\n")
				for _, line := range shallowInfo {
					_, _ = pktline.WriteString(w, line+"\n")
				}
				_ = pktline.WriteDelim(w)
			}
			_, _ = pktline.WriteString(w, "packfile\n")
			_, _ = pktline.Write(w, append([]byte{1}, pack...))
			_ = pktline.WriteFlush(w)
		default:
			if bytes.Contains(body, []byte("deepen ")) {
				for _, line := range shallowInfo {
					_, _ = pktline.WriteString(w, line)
				}
				_ = pktline.WriteFlush(w)
			}
			_, _ = pktline.WriteString(w, "NAK\n")
			_, _ = w.Write(pack)
		}
	}))
	s.T().Cleanup(server.Close)
	return server.URL
}

// fetchedHistory is a small history to fetch parts of:
//
//	grand - parent - tip - merge     tag -> tip, oldTag -> grand
//	     \     \         /
//	      \     moved   /
//	       side -------
//
// Every commit has the file a. parent adds the directory d with the file x,
// tip the file b, side the file s. moved has d a second time, as e.
type fetchedHistory struct {
	objects *memory.Storage

	a, b, x, s, d plumbing.Hash

	grand, parent, tip, side, merge, moved                         plumbing.Hash
	grandTree, parentTree, tipTree, sideTree, mergeTree, movedTree plumbing.Hash
	tag, oldTag                                                    plumbing.Hash
}

func newFetchedHistory(s *RemoteSuite) *fetchedHistory {
	h := &fetchedHistory{objects: memory.NewStorage()}
	store := func(encode func(plumbing.EncodedObject) error) plumbing.Hash {
		o := h.objects.NewEncodedObject()
		s.Require().NoError(encode(o))
		hash, err := h.objects.SetEncodedObject(o)
		s.Require().NoError(err)
		return hash
	}
	blob := func(content string) plumbing.Hash {
		return store(func(o plumbing.EncodedObject) error {
			o.SetType(plumbing.BlobObject)
			w, err := o.Writer()
			if err != nil {
				return err
			}
			if _, err := w.Write([]byte(content)); err != nil {
				return err
			}
			return w.Close()
		})
	}
	// Entries are given in the order git sorts them.
	tree := func(entries ...object.TreeEntry) plumbing.Hash {
		return store((&object.Tree{Entries: entries}).Encode)
	}
	file := func(name string, hash plumbing.Hash) object.TreeEntry {
		return object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: hash}
	}
	dir := func(name string, hash plumbing.Hash) object.TreeEntry {
		return object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: hash}
	}
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1700000000, 0).UTC()}
	commit := func(message string, treeHash plumbing.Hash, parents ...plumbing.Hash) plumbing.Hash {
		// A commit is a minute younger than the one made before it.
		sig.When = sig.When.Add(time.Minute)
		c := &object.Commit{Author: sig, Committer: sig, Message: message, TreeHash: treeHash, ParentHashes: parents}
		return store(c.Encode)
	}
	annotatedTag := func(name string, target plumbing.Hash) plumbing.Hash {
		t := &object.Tag{Name: name, Tagger: sig, Message: name, TargetType: plumbing.CommitObject, Target: target}
		return store(t.Encode)
	}

	h.a, h.b, h.x, h.s = blob("a\n"), blob("b\n"), blob("x\n"), blob("s\n")
	h.d = tree(file("x", h.x))

	h.grandTree = tree(file("a", h.a))
	h.parentTree = tree(file("a", h.a), dir("d", h.d))
	h.tipTree = tree(file("a", h.a), file("b", h.b), dir("d", h.d))
	h.sideTree = tree(file("a", h.a), file("s", h.s))
	h.mergeTree = tree(file("a", h.a), file("b", h.b), dir("d", h.d), file("s", h.s))
	h.movedTree = tree(file("a", h.a), dir("d", h.d), dir("e", h.d))

	h.grand = commit("grand", h.grandTree)
	h.parent = commit("parent", h.parentTree, h.grand)
	h.side = commit("side", h.sideTree, h.grand)
	h.tip = commit("tip", h.tipTree, h.parent)
	h.moved = commit("moved", h.movedTree, h.parent)
	h.merge = commit("merge", h.mergeTree, h.tip, h.side)

	h.tag = annotatedTag("v1", h.tip)
	h.oldTag = annotatedTag("v0", h.grand)
	return h
}

// A remote that answers a fetch with a pack that lacks objects the fetched
// reference needs must not get a local reference set to it. git checks what
// it received down to every commit, tree and blob the new history reaches,
// and fails with "did not send all necessary objects"; so does the fetch
// here, with ErrIncompleteFetch. What did arrive stays in storage, as it
// does with git, without a reference to it.
//
// What the repository held before the fetch is not looked at again, only
// what is new: an object that is in storage, but under no local reference,
// is no proof that its history is there.
func (s *RemoteSuite) TestFetchRefusesIncompletePack() {
	h := newFetchedHistory(s)

	// What each commit adds to the history below it.
	grand := []plumbing.Hash{h.grand, h.grandTree, h.a}
	parent := []plumbing.Hash{h.parent, h.parentTree, h.d, h.x}
	tip := []plumbing.Hash{h.tip, h.tipTree, h.b}
	side := []plumbing.Hash{h.side, h.sideTree, h.s}
	merge := []plumbing.Hash{h.merge, h.mergeTree}
	moved := []plumbing.Hash{h.moved, h.movedTree}
	all := slices.Concat(tip, parent, grand)

	without := func(hashes []plumbing.Hash, missing ...plumbing.Hash) []plumbing.Hash {
		return slices.DeleteFunc(slices.Clone(hashes), func(hash plumbing.Hash) bool {
			return slices.Contains(missing, hash)
		})
	}
	shallowAt := func(hash plumbing.Hash) []string { return []string{"shallow " + hash.String()} }
	deepened := []string{"shallow " + h.parent.String(), "unshallow " + h.tip.String()}

	tests := []struct {
		name string
		// ref is the remote's reference, refs/heads/main unless set, and
		// want the object it is at, the tip unless set.
		ref  plumbing.ReferenceName
		want plumbing.Hash
		// pack holds the objects the remote sends.
		pack []plumbing.Hash
		// depth is the depth asked for, and shallowInfo what the remote
		// says about shallow commits in its answer.
		depth       int
		shallowInfo []string
		// held are objects the client has before the fetch, with a branch
		// of its own at the first of them, and shallow its shallow commits.
		held    []plumbing.Hash
		shallow []plumbing.Hash
		// promisor says that the client's remote is a promisor remote, as
		// after a partial clone.
		promisor bool
		complete bool
	}{
		{name: "complete pack", pack: all, complete: true},
		{name: "empty pack"},
		{name: "tree of the tip missing", pack: without(all, h.tipTree)},
		{name: "blob of the tip missing", pack: without(all, h.b)},
		{name: "parent commit missing", pack: without(all, h.parent)},
		{name: "tree below the parent's tree missing", pack: without(all, h.d)},
		{name: "blob of the grandparent missing", pack: without(all, h.a)},

		// With a depth of one the tip is a shallow commit: its parent is
		// left out on purpose, its own tree and blobs are not.
		{
			name: "shallow, parent commit left out", pack: without(all, h.parent, h.parentTree, h.grand, h.grandTree),
			depth: 1, shallowInfo: shallowAt(h.tip), complete: true,
		},
		{
			name: "shallow, tree of the tip missing", pack: without(all, h.tipTree),
			depth: 1, shallowInfo: shallowAt(h.tip),
		},
		// A client that is shallow at the tip asks for one commit more.
		// Its branch stays at the tip, and the history below the tip is
		// what the fetch is for, so the branch does not end the check.
		{
			name: "deepened, parent sent", pack: []plumbing.Hash{h.parent, h.parentTree},
			depth: 2, shallowInfo: deepened,
			held: slices.Concat(tip, []plumbing.Hash{h.a, h.d, h.x}), shallow: []plumbing.Hash{h.tip}, complete: true,
		},
		{
			name:  "deepened, parent commit missing",
			depth: 2, shallowInfo: deepened,
			held: slices.Concat(tip, []plumbing.Hash{h.a, h.d, h.x}), shallow: []plumbing.Hash{h.tip},
		},
		// A shallow client fetches without a depth: its shallow commit
		// stays one, and what is below it is not asked for.
		{
			name: "shallow client, new commit on its branch", pack: tip,
			held: slices.Concat(parent, []plumbing.Hash{h.a}), shallow: []plumbing.Hash{h.parent}, complete: true,
		},
		{
			name: "shallow client, new history that reaches below its shallow commit", pack: slices.Concat(tip, side),
			want: h.merge,
			held: slices.Concat(parent, []plumbing.Hash{h.a}), shallow: []plumbing.Hash{h.parent},
		},

		{name: "parent held, and left out", pack: tip, held: slices.Concat(parent, grand), complete: true},
		{name: "parent held, blob of the tip missing", pack: without(tip, h.b), held: slices.Concat(parent, grand)},
		// The parent commit is in storage, as after an earlier fetch that
		// failed, but no branch is at it and its tree is not there. All
		// that the tip's own tree holds is.
		{
			name: "parent in storage without a reference to it, nor its tree", pack: tip,
			held: []plumbing.Hash{h.grand, h.grandTree, h.a, h.parent, h.d, h.x},
		},

		// The merge joins the branch the client has with one it has not.
		{name: "merge, other branch sent", want: h.merge, pack: slices.Concat(merge, side), held: all, complete: true},
		{name: "merge, other branch missing", want: h.merge, pack: merge, held: all},
		{name: "merge, blob of the other branch missing", want: h.merge, pack: without(slices.Concat(merge, side), h.s), held: all},
		{
			name: "merge, both branches held", want: h.merge, pack: merge,
			held: slices.Concat([]plumbing.Hash{h.side}, all, side), complete: true,
		},

		// The client has the parent, but the blob x is not in its storage.
		// A new commit that keeps the directory d as the parent has it is
		// not held to account for that. One that has the same directory
		// in a new place is: there the directory is part of what is new.
		{name: "held directory with a missing blob, kept", pack: tip, held: without(slices.Concat(parent, grand), h.x), complete: true},
		{name: "held directory with a missing blob, used again elsewhere", want: h.moved, pack: moved, held: without(slices.Concat(parent, grand), h.x)},
		{name: "held directory used again elsewhere", want: h.moved, pack: moved, held: slices.Concat(parent, grand), complete: true},

		// A tag object is wanted: a new one at the new tip, and a new one
		// at a commit below the client's branch.
		{name: "tag at the tip", ref: "refs/tags/v1", want: h.tag, pack: slices.Concat([]plumbing.Hash{h.tag}, all), complete: true},
		{name: "tag at the tip, tip missing", ref: "refs/tags/v1", want: h.tag, pack: without(slices.Concat([]plumbing.Hash{h.tag}, all), h.tip)},
		{name: "tag at the tip, blob missing", ref: "refs/tags/v1", want: h.tag, pack: without(slices.Concat([]plumbing.Hash{h.tag}, all), h.b)},
		{name: "tag at held history", ref: "refs/tags/v0", want: h.oldTag, pack: []plumbing.Hash{h.oldTag}, held: all, complete: true},
		{name: "tag at history that is not there", ref: "refs/tags/v0", want: h.oldTag, pack: []plumbing.Hash{h.oldTag}, held: slices.Concat(tip, parent)},
		// The client's own history lacks a blob. That is not for a fetch to
		// report that brings nothing but a tag at that history.
		{name: "tag at held history that lacks a blob", ref: "refs/tags/v0", want: h.oldTag, pack: []plumbing.Hash{h.oldTag}, held: without(all, h.a), complete: true},

		// A promisor remote hands out objects when they are asked for, so
		// only the tip itself has to be there.
		{name: "promisor remote, blobs left out", pack: without(all, h.a, h.b, h.x), promisor: true, complete: true},
		{name: "promisor remote, empty pack", promisor: true},
	}

	for _, protocolVersion := range []protocol.Version{protocol.V0, protocol.V2} {
		for _, tc := range tests {
			s.Run(protocolVersion.String()+", "+tc.name, func() {
				ref, want := tc.ref, tc.want
				if ref == "" {
					ref = "refs/heads/main"
				}
				if want.IsZero() {
					want = h.tip
				}

				var pack bytes.Buffer
				_, err := packfile.NewEncoder(&pack, h.objects, false).Encode(tc.pack, 0)
				s.Require().NoError(err)

				local := memory.NewStorage()
				cfg, err := local.Config()
				s.Require().NoError(err)
				cfg.Protocol.Version = protocolVersion
				remoteConfig := &config.RemoteConfig{
					Name:     DefaultRemoteName,
					URLs:     []string{servePack(s, ref, want, pack.Bytes(), tc.shallowInfo...)},
					Promisor: tc.promisor,
				}
				cfg.Remotes[DefaultRemoteName] = remoteConfig
				s.Require().NoError(local.SetConfig(cfg))

				for _, hash := range tc.held {
					o, err := h.objects.EncodedObject(plumbing.AnyObject, hash)
					s.Require().NoError(err)
					_, err = local.SetEncodedObject(o)
					s.Require().NoError(err)
				}
				if len(tc.held) > 0 {
					s.Require().NoError(local.SetReference(plumbing.NewHashReference("refs/heads/local", tc.held[0])))
				}
				s.Require().NoError(local.SetShallow(tc.shallow))

				fetched := plumbing.ReferenceName("refs/fetched")
				r := NewRemote(local, remoteConfig)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				err = r.FetchContext(ctx, &FetchOptions{
					RefSpecs: []config.RefSpec{config.RefSpec("+" + ref.String() + ":" + fetched.String())},
					Depth:    tc.depth,
					Tags:     plumbing.NoTags,
				})

				got, refErr := local.Reference(fetched)
				if tc.complete {
					s.Require().NoError(err)
					s.Require().NoError(refErr)
					s.Equal(want, got.Hash())
					return
				}

				s.Require().ErrorIs(err, ErrIncompleteFetch)
				s.ErrorIs(refErr, plumbing.ErrReferenceNotFound)
				shallows, err := local.Shallow()
				s.Require().NoError(err)
				s.ElementsMatch(tc.shallow, shallows, "the shallow commits are those from before the fetch")
				if len(tc.pack) > 0 {
					s.NoError(local.HasEncodedObject(tc.pack[0]), "what the remote did send stays in storage")
				}
			})
		}
	}
}

// unreadableStorage fails every read of one object with err.
type unreadableStorage struct {
	*memory.Storage
	unreadable plumbing.Hash
	err        error
}

func (s *unreadableStorage) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	if h == s.unreadable {
		return nil, s.err
	}
	return s.Storage.EncodedObject(t, h)
}

// Only an object that is not there says that the remote left it out. When
// the storage fails to read what the fetch brought, the fetch fails with
// that error, and no reference is updated either.
func (s *RemoteSuite) TestFetchReturnsReadErrorOfTheCompletenessCheck() {
	h := newFetchedHistory(s)
	var pack bytes.Buffer
	_, err := packfile.NewEncoder(&pack, h.objects, false).Encode([]plumbing.Hash{
		h.tip, h.tipTree, h.b, h.parent, h.parentTree, h.d, h.x, h.grand, h.grandTree, h.a,
	}, 0)
	s.Require().NoError(err)

	for _, protocolVersion := range []protocol.Version{protocol.V0, protocol.V2} {
		s.Run(protocolVersion.String(), func() {
			errRead := errors.New("disk on fire")
			local := &unreadableStorage{Storage: memory.NewStorage(), unreadable: h.parent, err: errRead}
			cfg, err := local.Config()
			s.Require().NoError(err)
			cfg.Protocol.Version = protocolVersion
			s.Require().NoError(local.SetConfig(cfg))

			r := NewRemote(local, &config.RemoteConfig{
				Name: DefaultRemoteName,
				URLs: []string{servePack(s, "refs/heads/main", h.tip, pack.Bytes())},
			})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			err = r.FetchContext(ctx, &FetchOptions{
				RefSpecs: []config.RefSpec{"+refs/heads/main:refs/fetched"},
			})

			s.Require().ErrorIs(err, errRead)
			s.NotErrorIs(err, ErrIncompleteFetch)
			_, err = local.Reference("refs/fetched")
			s.ErrorIs(err, plumbing.ErrReferenceNotFound)
		})
	}
}
