// Package transport exposes parts of the fetch protocol that
// plumbing/transport only runs as a whole, for callers that drive a fetch
// themselves. It is experimental: expect its API to change without
// following semantic versioning.
package transport

import (
	"context"
	"io"

	internal "github.com/go-git/go-git/v6/internal/transport"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage"
)

// FetchRound runs a single Protocol v2 fetch command round with args and
// returns the decoded response. When out has Packfile set, packReader is
// positioned at the first pkt-line of the packfile section. Otherwise a
// packReader that implements io.Closer is drained and closed once the round
// is done, as an HTTP round owns its response body. A stream transport
// returns its persistent reader, which is not a Closer.
//
// args is a copy made for the round, its slices included. The function may
// add arguments the server advertised before sending, such as ThinPack when
// the caller resolves thin packs itself. Storage of go-git cannot complete a
// thin pack, so a thin pack is not for [FetchPackV2]. The filter belongs in
// the request instead: [FetchPackV2] decides from it how to store the pack,
// so [NegotiateV2] fails a round that changes it. Other arguments are best
// left as they are.
//
// Send args.Haves unchanged. [NegotiateV2] records the haves of a round
// before it calls the function and only counts an acknowledgement for one
// of them, so a have added here is dropped from later rounds even when the
// server shares it. Supply every have through the request's Haves instead.
// The haves already repeat the ones acknowledged in earlier rounds, which a
// server that remembers nothing of those rounds needs again.
//
// A function that returns an error closes any response it opened, as
// [NegotiateV2] then has no reader to close.
type FetchRound = internal.FetchRound

// NegotiateV2 performs the pack negotiation of a Protocol v2 fetch, running
// each round through round. It offers req.Haves in their order, so put
// first the ones the server most likely shares. It returns once the server
// starts the packfile section, with packReader positioned at it, and leaves
// st as it was.
//
// The caller owns packReader from then on. It holds the rest of the
// response: the packfile multiplexed on sideband-64k up to a flush-pkt.
// shallowInfo is the shallow update the server sent, if any. It has been
// checked against st's object format but not applied. [FetchPackV2] stores
// the pack and applies the update.
//
// It returns [transport.ErrNoChange] without running a round when every want
// is among the haves and no deepening was asked for. req.Filter and
// req.Depth are sent as they are, so the caller has to check that the
// server advertised the filter and shallow fetch features first. The
// caller also has to align st's object format with the server's before
// the first round, with [transport.ReconcileObjectFormatV2], as the v2
// sessions of plumbing/transport do. Otherwise [FetchPackV2] may read a
// pack in one object format into a storer set up for the other.
func NegotiateV2(ctx context.Context, st storage.Storer, req *transport.FetchRequest, round FetchRound) (shallowInfo *packp.ShallowUpdate, packReader io.Reader, err error) {
	return internal.NegotiateV2(ctx, st, req, round)
}

// FetchPackV2 stores the packfile section a Protocol v2 fetch response holds
// in st, reading packReader as [NegotiateV2] leaves it, and then applies
// shallowInfo. An error the server sends after the pack fails the fetch, as
// does pack data the storage left unread after the pack trailer.
//
// A packReader that implements io.Closer is drained and closed before
// FetchPackV2 returns, with two exceptions. When shallowInfo holds an object
// ID of another object format than st's, or st's configuration cannot be
// read to tell, FetchPackV2 fails before reading the pack and closes
// packReader without draining it, as the response is not reused after a
// failed fetch. When cancelling ctx ended a read of packReader, that read
// may still be blocked, so packReader is left open, and the caller should
// tie it to ctx so that cancelling ctx also closes it.
func FetchPackV2(ctx context.Context, st storage.Storer, packReader io.Reader, shallowInfo *packp.ShallowUpdate, req *transport.FetchRequest) error {
	return internal.FetchPackV2(ctx, st, packReader, shallowInfo, req)
}
