package git

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol"
	"github.com/go-git/go-git/v6/storage/memory"
)

// A smart HTTP server reports the commit the client wants as common, although
// the client never offered it. Were that taken at face value, the client
// would repeat the commit as a have of its own, find every want among its
// haves and end the fetch as up to date: the ref is then set to a commit the
// server never sent. The client has to go on to "done" and take the pack.
func (s *RemoteSuite) TestFetchV0FetchesCommitTheServerCallsCommon() {
	remote := memory.NewStorage()
	wanted := storeCommits(s, remote, "remote", 1)
	var pack bytes.Buffer
	_, err := packfile.NewEncoder(&pack, remote, false).Encode([]plumbing.Hash{wanted}, 0)
	s.Require().NoError(err)

	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/info/refs") {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = pktline.WriteString(w, "# service=git-upload-pack\n")
			_ = pktline.WriteFlush(w)
			_, _ = pktline.WriteString(w, wanted.String()+" refs/heads/main\x00multi_ack_detailed\n")
			_ = pktline.WriteFlush(w)
			return
		}

		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(body))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		if !bytes.Contains(body, []byte("done\n")) {
			_, _ = pktline.WriteString(w, "ACK "+wanted.String()+" common\n")
			_, _ = pktline.WriteString(w, "NAK\n")
			return
		}
		_, _ = pktline.WriteString(w, "NAK\n")
		_, _ = w.Write(pack.Bytes())
	}))
	defer server.Close()

	local := memory.NewStorage()
	cfg, err := local.Config()
	s.Require().NoError(err)
	cfg.Protocol.Version = protocol.V0
	s.Require().NoError(local.SetConfig(cfg))

	// More haves than fit in the first request, so that the server gets to
	// answer before the client says "done".
	tip := storeCommits(s, local, "local", 20)
	s.Require().NoError(local.SetReference(plumbing.NewHashReference("refs/heads/local", tip)))

	r := NewRemote(local, &config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{server.URL}})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = r.FetchContext(ctx, &FetchOptions{
		RefSpecs: []config.RefSpec{"+refs/heads/main:refs/remotes/origin/main"},
	})
	s.Require().NoError(err)

	mu.Lock()
	defer mu.Unlock()
	for _, request := range requests {
		s.NotContains(request, "have "+wanted.String())
	}
	s.Contains(requests[len(requests)-1], "done\n")

	ref, err := local.Reference("refs/remotes/origin/main")
	s.Require().NoError(err)
	s.Equal(wanted, ref.Hash())
	_, err = local.EncodedObject(plumbing.CommitObject, wanted)
	s.NoError(err, "refs/remotes/origin/main points at a commit that was not fetched")
}

// storeCommits stores a chain of n commits with an empty tree in st and
// returns the last one.
func storeCommits(s *RemoteSuite, st *memory.Storage, message string, n int) plumbing.Hash {
	tree := st.NewEncodedObject()
	s.Require().NoError((&object.Tree{}).Encode(tree))
	treeHash, err := st.SetEncodedObject(tree)
	s.Require().NoError(err)

	sig := object.Signature{Name: "t", Email: "t@example.com"}
	var tip plumbing.Hash
	for i := range n {
		sig.When = time.Unix(int64(1700000000+i), 0).UTC()
		c := &object.Commit{Author: sig, Committer: sig, Message: fmt.Sprintf("%s %d", message, i), TreeHash: treeHash}
		if !tip.IsZero() {
			c.ParentHashes = []plumbing.Hash{tip}
		}
		o := st.NewEncodedObject()
		s.Require().NoError(c.Encode(o))
		tip, err = st.SetEncodedObject(o)
		s.Require().NoError(err)
	}
	return tip
}
