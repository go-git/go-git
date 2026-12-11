package transport

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	internal "github.com/go-git/go-git/v6/internal/transport"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/memory"
)

const basicMasterHash = "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"

func TestV2FetchClone(t *testing.T) {
	t.Parallel()
	serverSt := basicV2Storage(t)
	want := plumbing.NewHash(basicMasterHash)

	clientSt := memory.NewStorage()
	s := newV2Session(t, serveUploadPackV2Once(serverSt))

	err := s.Fetch(context.TODO(), clientSt, &FetchRequest{Wants: []plumbing.Hash{want}})
	require.NoError(t, err)

	obj, err := clientSt.EncodedObject(plumbing.CommitObject, want)
	require.NoError(t, err)
	require.Equal(t, want, obj.Hash())
}

func TestV2FetchManyRounds(t *testing.T) {
	t.Parallel()
	serverSt := basicV2Storage(t)
	want := plumbing.NewHash(basicMasterHash)

	// More haves than the initial batch (16) so negotiation needs several
	// rounds: round 1 sends 16, round 2 the remainder, round 3 sends "done".
	haves := make([]plumbing.Hash, 20)
	for i := range haves {
		haves[i] = plumbing.NewHash("b029517f6300c2da0f4b651b8642506cd6aaf45d")
	}

	var rounds int
	serve := func(serverConn net.Conn) (err error) {
		defer func() { _ = serverConn.Close() }()

		w := serverConn
		for _, line := range []string{"version 2\n", "agent=test\n", "fetch=shallow\n", "object-format=sha1\n"} {
			if _, err := pktline.WriteString(w, line); err != nil {
				return err
			}
		}
		if err := pktline.WriteFlush(w); err != nil {
			return err
		}

		rd := bufio.NewReader(serverConn)
		for {
			req := &packp.CommandRequest{Args: &packp.FetchArgs{}}
			if err := req.Decode(rd); err != nil {
				return err
			}
			rounds++
			args := req.Args.(*packp.FetchArgs)
			if args.Done {
				return writeV2PackfileSection(w, serverSt, args.Wants, args.Haves)
			}
			if _, err := pktline.WriteString(w, "acknowledgments\n"); err != nil {
				return err
			}
			if _, err := pktline.WriteString(w, "NAK\n"); err != nil {
				return err
			}
			if err := pktline.WriteFlush(w); err != nil {
				return err
			}
		}
	}

	clientSt := memory.NewStorage()
	s := newV2Session(t, serve)

	err := s.Fetch(context.TODO(), clientSt, &FetchRequest{
		Wants: []plumbing.Hash{want},
		Haves: haves,
	})
	require.NoError(t, err)
	require.Greater(t, rounds, 2, "incremental have batching should take more than two rounds")

	_, err = clientSt.EncodedObject(plumbing.CommitObject, want)
	require.NoError(t, err)
}

func TestV2FetchNegotiationRounds(t *testing.T) {
	t.Parallel()
	serverSt := basicV2Storage(t)
	want := plumbing.NewHash(basicMasterHash)
	have := plumbing.NewHash("b029517f6300c2da0f4b651b8642506cd6aaf45d")

	var sawNegotiation bool
	serve := func(serverConn net.Conn) (err error) {
		defer func() { _ = serverConn.Close() }()

		w := serverConn
		for _, line := range []string{"version 2\n", "agent=test\n", "fetch=shallow\n", "object-format=sha1\n"} {
			if _, err := pktline.WriteString(w, line); err != nil {
				return err
			}
		}
		if err := pktline.WriteFlush(w); err != nil {
			return err
		}

		rd := bufio.NewReader(serverConn)

		first := &packp.CommandRequest{Args: &packp.FetchArgs{}}
		if err := first.Decode(rd); err != nil {
			return err
		}
		if first.Args.(*packp.FetchArgs).Done {
			return errors.New("expected negotiation round without done")
		}
		sawNegotiation = true
		if _, err := pktline.WriteString(w, "acknowledgments\n"); err != nil {
			return err
		}
		if _, err := pktline.WriteString(w, "NAK\n"); err != nil {
			return err
		}
		if err := pktline.WriteFlush(w); err != nil {
			return err
		}

		second := &packp.CommandRequest{Args: &packp.FetchArgs{}}
		if err := second.Decode(rd); err != nil {
			return err
		}
		args := second.Args.(*packp.FetchArgs)
		if !args.Done {
			return errors.New("expected done on second round")
		}
		return writeV2PackfileSection(w, serverSt, args.Wants, args.Haves)
	}

	clientSt := memory.NewStorage()
	s := newV2Session(t, serve)

	err := s.Fetch(context.TODO(), clientSt, &FetchRequest{
		Wants: []plumbing.Hash{want},
		Haves: []plumbing.Hash{have},
	})
	require.NoError(t, err)
	require.True(t, sawNegotiation)

	_, err = clientSt.EncodedObject(plumbing.CommitObject, want)
	require.NoError(t, err)
}

func TestV2FetchUnsupportedFeatures(t *testing.T) {
	t.Parallel()

	// A v2 session whose server advertised no fetch features.
	s := &StreamSession{version: protocol.V2}

	err := s.Fetch(context.TODO(), memory.NewStorage(), &FetchRequest{
		Wants:  []plumbing.Hash{plumbing.NewHash(basicMasterHash)},
		Filter: "blob:none",
	})
	require.ErrorIs(t, err, ErrFilterNotSupported)

	err = s.Fetch(context.TODO(), memory.NewStorage(), &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash(basicMasterHash)},
		Depth: 1,
	})
	require.ErrorIs(t, err, ErrShallowNotSupported)
}

// The server reads the haves of a round in the order the caller gave them.
// git sends its haves newest first rather than sorted.
func TestV2FetchSendsHavesInTheOrderGiven(t *testing.T) {
	t.Parallel()
	serverSt := basicV2Storage(t)
	want := plumbing.NewHash(basicMasterHash)
	haves := []plumbing.Hash{
		plumbing.NewHash("3333333333333333333333333333333333333333"),
		plumbing.NewHash("1111111111111111111111111111111111111111"),
		plumbing.NewHash("2222222222222222222222222222222222222222"),
	}

	var received []plumbing.Hash
	serve := func(serverConn net.Conn) (err error) {
		defer func() { _ = serverConn.Close() }()

		w := serverConn
		for _, line := range []string{"version 2\n", "agent=test\n", "fetch=shallow\n", "object-format=sha1\n"} {
			if _, err := pktline.WriteString(w, line); err != nil {
				return err
			}
		}
		if err := pktline.WriteFlush(w); err != nil {
			return err
		}

		rd := bufio.NewReader(serverConn)
		for {
			req := &packp.CommandRequest{Args: &packp.FetchArgs{}}
			if err := req.Decode(rd); err != nil {
				return err
			}
			args := req.Args.(*packp.FetchArgs)
			if args.Done {
				return writeV2PackfileSection(w, serverSt, args.Wants, args.Haves)
			}
			received = args.Haves
			for _, line := range []string{"acknowledgments\n", "NAK\n"} {
				if _, err := pktline.WriteString(w, line); err != nil {
					return err
				}
			}
			if err := pktline.WriteFlush(w); err != nil {
				return err
			}
		}
	}

	s := newV2Session(t, serve)
	err := s.Fetch(context.TODO(), memory.NewStorage(), &FetchRequest{
		Wants: []plumbing.Hash{want},
		Haves: slices.Clone(haves),
	})
	require.NoError(t, err)
	require.Equal(t, haves, received)
}

func writeV2PackfileSection(w net.Conn, st storage.Storer, wants, haves []plumbing.Hash) error {
	if _, err := pktline.WriteString(w, "packfile\n"); err != nil {
		return err
	}
	objs, err := objectsToUpload(st, wants, haves)
	if err != nil {
		return err
	}
	mux := sideband.NewMuxer(sideband.Sideband64k, w)
	e := packfile.NewEncoder(mux, st, false)
	if _, err := e.Encode(objs, 10); err != nil {
		return err
	}
	return pktline.WriteFlush(w)
}

// A caller that drives the negotiation itself with NegotiateV2 and stores the
// pack with FetchPackV2, as x/plumbing/transport lets it, ends up where Fetch
// does.
func TestNegotiateV2ThenFetchPackV2(t *testing.T) {
	t.Parallel()
	serverSt := basicV2Storage(t)
	want := plumbing.NewHash(basicMasterHash)

	s := newV2Session(t, serveUploadPackV2Once(serverSt))
	round := func(args *packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
		out := &packp.FetchOutput{}
		if err := s.Command(context.TODO(), "fetch", args, out); err != nil {
			return nil, nil, err
		}
		return out, s.r, nil
	}

	clientSt := memory.NewStorage()
	req := &FetchRequest{Wants: []plumbing.Hash{want}}
	shallowInfo, packReader, err := internal.NegotiateV2(context.TODO(), clientSt, req, round)
	require.NoError(t, err)
	_, err = clientSt.EncodedObject(plumbing.CommitObject, want)
	require.ErrorIs(t, err, plumbing.ErrObjectNotFound)

	require.NoError(t, internal.FetchPackV2(context.TODO(), clientSt, packReader, shallowInfo, req))
	obj, err := clientSt.EncodedObject(plumbing.CommitObject, want)
	require.NoError(t, err)
	require.Equal(t, want, obj.Hash())
}
