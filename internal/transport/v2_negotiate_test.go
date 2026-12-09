package transport

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage/memory"
)

// NegotiateV2 stops at the packfile section and hands it to the caller with
// the shallow update, so the caller decides what to do with the pack. The
// storage is left as it was.
func TestNegotiateV2LeavesThePackToTheCaller(t *testing.T) {
	t.Parallel()

	shallow := plumbing.NewHash("1111111111111111111111111111111111111111")
	body := &unreadBody{t: t}
	round := func(*packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
		return &packp.FetchOutput{
			ShallowInfo: &packp.ShallowInfo{Shallows: []plumbing.Hash{shallow}},
			Packfile:    true,
		}, body, nil
	}
	st := memory.NewStorage()
	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Depth: 1,
	}

	shallowInfo, packReader, err := NegotiateV2(context.Background(), st, req, round)
	require.NoError(t, err)
	assert.Same(t, body, packReader)
	assert.False(t, body.closed, "pack response closed")
	assert.Equal(t, &packp.ShallowUpdate{Shallows: []plumbing.Hash{shallow}}, shallowInfo)

	shallows, err := st.Shallow()
	require.NoError(t, err)
	assert.Empty(t, shallows)
}

// The round function gets the arguments of each round to send, and may add
// to them, as a caller that resolves thin packs does with ThinPack.
func TestNegotiateV2SendsTheArgumentsTheRoundSets(t *testing.T) {
	t.Parallel()

	var thin []bool
	round := func(args *packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
		thin = append(thin, args.ThinPack)
		args.ThinPack = true
		if args.Done {
			return nil, nil, errStopAfterDone
		}
		return &packp.FetchOutput{Acknowledgments: &packp.Acknowledgments{}}, nil, nil
	}
	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Haves: []plumbing.Hash{plumbing.NewHash("1111111111111111111111111111111111111111")},
	}

	_, _, err := NegotiateV2(context.Background(), memory.NewStorage(), req, round)
	require.ErrorIs(t, err, errStopAfterDone)
	assert.Equal(t, []bool{false, false}, thin, "each round starts from the request")
}

// The slices of the arguments are the round's own too, so a round that
// writes to them changes neither the request nor the rounds after it.
func TestNegotiateV2GivesEachRoundItsOwnSlices(t *testing.T) {
	t.Parallel()

	want := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
	shallow := plumbing.NewHash("2222222222222222222222222222222222222222")
	st := memory.NewStorage()
	require.NoError(t, st.SetShallow([]plumbing.Hash{shallow}))

	var wants, shallows []plumbing.Hash
	round := func(args *packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
		wants = append(wants, args.Wants[0])
		shallows = append(shallows, args.Shallows[0])
		args.Wants[0] = plumbing.ZeroHash
		args.Shallows[0] = plumbing.ZeroHash
		if args.Done {
			return nil, nil, errStopAfterDone
		}
		return &packp.FetchOutput{Acknowledgments: &packp.Acknowledgments{}}, nil, nil
	}
	req := &FetchRequest{
		Wants: []plumbing.Hash{want},
		Haves: []plumbing.Hash{plumbing.NewHash("1111111111111111111111111111111111111111")},
		Depth: 1,
	}

	_, _, err := NegotiateV2(context.Background(), st, req, round)
	require.ErrorIs(t, err, errStopAfterDone)
	assert.Equal(t, []plumbing.Hash{want, want}, wants)
	assert.Equal(t, []plumbing.Hash{shallow, shallow}, shallows)
	assert.Equal(t, []plumbing.Hash{want}, req.Wants)
}

// FetchPackV2 takes the filter from the request to record a filtered pack as
// coming from a promisor remote. A round that sets a filter of its own would
// have that pack stored as a whole one, so the negotiation fails instead.
func TestNegotiateV2RejectsFilterSetByRound(t *testing.T) {
	t.Parallel()

	body := &unreadBody{t: t}
	round := func(args *packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
		args.Filter = packp.FilterBlobNone()
		return &packp.FetchOutput{Packfile: true}, body, nil
	}
	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
	}

	_, packReader, err := NegotiateV2(context.Background(), memory.NewStorage(), req, round)
	require.ErrorContains(t, err, "changed the filter")
	assert.Nil(t, packReader)
	assert.True(t, body.closed, "pack response left open")
}
