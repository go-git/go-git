package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage/memory"
)

// The batch sizes git 2.54.0 sends in a v2 fetch, taken from a packet
// trace of a client with 300000 commits the server lacks.
func TestNextHaveBatchFollowsGit(t *testing.T) {
	t.Parallel()

	measured := []int{
		16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192, 16384,
		18022, 19824, 21806, 23986, 26384, 29022, 31924, 35116, 38627,
	}

	batch := firstHaveBatch
	for round, want := range measured {
		assert.Equal(t, want, batch, "round %d", round+1)
		batch = nextHaveBatch(batch)
	}
}

// errStopAfterDone ends a negotiation once the client has sent "done";
// the tests here look at the requests, not at a pack.
var errStopAfterDone = errors.New("stop after done")

// traceHaveRounds runs FetchV2 with count haves against a server that
// acknowledges the haves in acked, and returns for each round how many
// haves it offered for the first time, and whether it carried "done".
func traceHaveRounds(t *testing.T, count int, acked ...int) (newHaves []int, done []bool) {
	t.Helper()

	haves := make([]plumbing.Hash, count)
	for i := range haves {
		haves[i] = plumbing.NewHash(fmt.Sprintf("%040x", i+1))
	}
	ackable := map[plumbing.Hash]bool{}
	for _, n := range acked {
		ackable[plumbing.NewHash(fmt.Sprintf("%040x", n))] = true
	}

	offered := map[plumbing.Hash]bool{}
	acknowledged := map[plumbing.Hash]bool{}
	round := func(args *packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
		acks := &packp.Acknowledgments{}
		fresh := 0
		for _, h := range args.Haves {
			if !offered[h] {
				offered[h] = true
				fresh++
			}
			if ackable[h] {
				acks.ACKs = append(acks.ACKs, h)
			}
		}
		// The server keeps nothing between requests, so every request has
		// to carry the haves acknowledged before it again.
		require.Equal(t, len(acknowledged), len(args.Haves)-fresh,
			"round %d repeats the haves acknowledged so far", len(newHaves)+1)
		for _, h := range acks.ACKs {
			acknowledged[h] = true
		}
		newHaves = append(newHaves, fresh)
		done = append(done, args.Done)
		if args.Done {
			return nil, nil, errStopAfterDone
		}
		return &packp.FetchOutput{Acknowledgments: acks}, nil, nil
	}

	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Haves: haves,
	}
	err := FetchV2(context.Background(), memory.NewStorage(), req, round)
	require.ErrorIs(t, err, errStopAfterDone)
	return newHaves, done
}

// Each case is a fetch traced from git 2.54.0 with GIT_TRACE_PACKET, over
// file:// and over smart HTTP alike: the new haves per request, and the
// request that carried "done".
func TestFetchV2HaveRoundsFollowGit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		haves    int
		acked    []int
		newHaves []int
	}{
		{
			name:     "nothing in common",
			haves:    6000,
			newHaves: []int{16, 32, 64, 128, 256, 512, 1024, 2048, 1920, 0},
		},
		{
			name:     "first have acknowledged, the rest unknown to the server",
			haves:    6001,
			acked:    []int{1},
			newHaves: []int{16, 32, 64, 128, 256},
		},
		{
			name:     "acknowledgement in the fourth round, then exactly 256 unacknowledged",
			haves:    6001,
			acked:    []int{131},
			newHaves: []int{16, 32, 64, 128, 256},
		},
		{
			name:     "fewer haves than the first batch",
			haves:    5,
			newHaves: []int{5, 0},
		},
		{
			name:     "as many haves as the first batch",
			haves:    16,
			newHaves: []int{16, 0},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			newHaves, done := traceHaveRounds(t, tc.haves, tc.acked...)
			assert.Equal(t, tc.newHaves, newHaves)
			assert.Equal(t, len(done)-1, slices.Index(done, true), "only the last round carries done")
		})
	}
}

// A server acknowledges an object the client never offered as a have: the
// commit the client wants, or one it has never heard of. The client sends
// what it sends to a server that acknowledges nothing: it does not repeat
// the object as a have, and does not start counting towards giving up as it
// does after a have of its own was acknowledged.
func TestFetchV2PassesOverAcknowledgementOfHaveNotOffered(t *testing.T) {
	t.Parallel()

	wanted := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
	unknown := plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881")

	requests := func(t *testing.T, acknowledged ...plumbing.Hash) [][]plumbing.Hash {
		t.Helper()

		haves := make([]plumbing.Hash, 1000)
		for i := range haves {
			haves[i] = plumbing.NewHash(fmt.Sprintf("%040x", i+1))
		}
		var sent [][]plumbing.Hash
		round := func(args *packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
			sent = append(sent, args.Haves)
			if args.Done {
				return nil, nil, errStopAfterDone
			}
			return &packp.FetchOutput{Acknowledgments: &packp.Acknowledgments{ACKs: acknowledged}}, nil, nil
		}

		req := &FetchRequest{Wants: []plumbing.Hash{wanted}, Haves: haves}
		err := FetchV2(context.Background(), memory.NewStorage(), req, round)
		require.ErrorIs(t, err, errStopAfterDone)
		return sent
	}

	unacknowledged := requests(t)
	for _, acknowledged := range []plumbing.Hash{wanted, unknown} {
		assert.Equal(t, unacknowledged, requests(t, acknowledged))
	}
}

// The haves are offered in the order the caller gives them, so a caller that
// knows which of its commits the server is likely to share can put those
// first and reach "ready" in fewer rounds.
func TestFetchV2OffersHavesInTheOrderGiven(t *testing.T) {
	t.Parallel()

	haves := make([]plumbing.Hash, 100)
	for i := range haves {
		haves[i] = plumbing.NewHash(fmt.Sprintf("%040x", i+1))
	}
	var offered []plumbing.Hash
	round := func(args *packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
		offered = append(offered, args.Haves...)
		if args.Done {
			return nil, nil, errStopAfterDone
		}
		return &packp.FetchOutput{Acknowledgments: &packp.Acknowledgments{}}, nil, nil
	}

	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Haves: slices.Clone(haves),
	}
	err := FetchV2(context.Background(), memory.NewStorage(), req, round)
	require.ErrorIs(t, err, errStopAfterDone)
	assert.Equal(t, haves, offered)
	assert.Equal(t, haves, req.Haves)
}
