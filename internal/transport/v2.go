package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

// ErrNoChange is returned by NegotiateV2 when every wanted object is already present
// in the client's haves and no shallow change was requested, so that there is
// nothing to ask the server for. transport.ErrNoChange aliases this value.
var ErrNoChange = errors.New("no change")

// Pacing of the have rounds, as measured from the git client (how many
// haves a round offers, not which haves they are): 16 new haves in the first
// round and twice as many in each round after it. Once a round has reached
// 16384 haves, the next is only a tenth larger, so that requests from a
// client that shares little with the server stop doubling.
// After a first acknowledgement the client stops offering haves when 256
// in a row have gone unacknowledged, and accepts a larger pack instead.
const (
	firstHaveBatch  = 16
	maxUnackedHaves = 256

	// largeHaveBatch is the batch size from which growth slows down.
	largeHaveBatch = 16384
)

// nextHaveBatch returns the size of the batch that follows one of count.
func nextHaveBatch(count int) int {
	if count < largeHaveBatch {
		return count * 2
	}
	return count * 11 / 10
}

// haveNegotiator decides which haves go into each round of a v2 fetch, and
// keeps what the server has acknowledged.
//
// A v2 fetch command stands on its own: the server remembers nothing from
// one round to the next, so every round repeats the haves acknowledged so
// far and adds a batch of new ones.
type haveNegotiator struct {
	// pending are the haves not offered yet, in the order the caller gave
	// them. They are taken from the front.
	pending []plumbing.Hash
	// batch is the number of new haves the next round offers.
	batch int
	// sent holds the haves offered so far. The server can only know of
	// those, so an acknowledgement of any other object is not taken in.
	sent map[plumbing.Hash]struct{}

	// common holds the haves the server reported as common.
	common map[plumbing.Hash]struct{}
	// repeat lists those haves in the order they were first reported, to
	// send again with every later round.
	repeat []plumbing.Hash
	// anyAcknowledged is set by the first acknowledgement. Only from then
	// on do unacknowledged haves count towards giving up.
	anyAcknowledged bool
	// unacknowledged counts the haves offered since the last
	// acknowledgement.
	unacknowledged int
}

// newHaveNegotiator returns a negotiator that offers haves in their order.
// It never writes to the slice.
func newHaveNegotiator(haves []plumbing.Hash) *haveNegotiator {
	return &haveNegotiator{
		pending: haves,
		batch:   firstHaveBatch,
		sent:    make(map[plumbing.Hash]struct{}),
		common:  make(map[plumbing.Hash]struct{}),
	}
}

// nextRound returns the haves of the next round: the common ones again,
// then a new batch. done reports whether the round is the last, because
// no have was left to offer or because too many in a row went
// unacknowledged.
func (n *haveNegotiator) nextRound() (haves []plumbing.Hash, done bool) {
	fresh := min(n.batch, len(n.pending))
	haves = slices.Clone(n.repeat)
	for _, have := range n.pending[:fresh] {
		haves = append(haves, have)
		n.sent[have] = struct{}{}
	}
	n.pending = n.pending[fresh:]
	n.unacknowledged += fresh
	n.batch = nextHaveBatch(n.batch)

	done = fresh == 0 || (n.anyAcknowledged && n.unacknowledged >= maxUnackedHaves)
	return haves, done
}

// acknowledge takes in the haves the server reported as common in its
// answer to a round.
//
// An acknowledgement of an object that was not offered as a have is passed
// over. Taking it in would put an object of the server's choosing among the
// haves every later round repeats, and so have the client vouch for an
// object it may not hold.
func (n *haveNegotiator) acknowledge(acks []plumbing.Hash) {
	for _, ack := range acks {
		if _, offered := n.sent[ack]; !offered {
			continue
		}
		if _, ok := n.common[ack]; !ok {
			n.common[ack] = struct{}{}
			n.repeat = append(n.repeat, ack)
		}
		n.anyAcknowledged = true
		n.unacknowledged = 0
	}
}

// CommandFunc runs a single Protocol v2 command: it encodes req into the
// request and decodes the response via resp. A session's Command method
// satisfies this signature, so the shared v2 helpers stay decoupled from the
// public transport.Commander interface (and the import cycle it would create).
type CommandFunc func(ctx context.Context, cmd string, req packp.CommandArgs, resp packp.Decoder) error

// ClientCapabilities returns the capabilities a v2 client sends with each
// command: the agent and the server's object-format echoed back so both sides
// agree on the hash algorithm. server is the capability advertisement the
// server sent during the handshake.
//
// Both are gated on the server having advertised them: upstream git only sends
// agent when the server advertised agent, and object-format when the server
// advertised object-format (fetch-pack.c). This keeps the client a conformant
// peer that never sends a capability the server did not offer.
func ClientCapabilities(server capability.List) capability.List {
	var caps capability.List
	if agent := server.Get(capability.Agent); len(agent) > 0 {
		caps.Set(capability.Agent, capability.DefaultAgent())
	}
	// A format go-git does not know is not echoed. The sessions' Command
	// methods, LsRefs and ReconcileObjectFormatV2 refuse such a server before
	// any command.
	if of := server.Get(capability.ObjectFormat); len(of) > 0 {
		switch f := formatcfg.ObjectFormat(of[0]); f {
		case formatcfg.SHA1, formatcfg.SHA256:
			caps.Set(capability.ObjectFormat, f.String())
		}
	}
	return caps
}

// CheckServerObjectFormat returns an error when the server advertised an
// object-format go-git does not know, including an empty value and a list
// such as "sha1 sha256". A v2 client runs it before each command. A server
// that advertised no object-format, or a bare object-format without "=",
// speaks sha1.
func CheckServerObjectFormat(server capability.List) error {
	of := server.Get(capability.ObjectFormat)
	if len(of) == 0 {
		return nil
	}
	switch formatcfg.ObjectFormat(of[0]) {
	case formatcfg.SHA1, formatcfg.SHA256:
		return nil
	}
	return fmt.Errorf("server advertised unsupported object-format %q", of[0])
}

// FetchSupports reports whether the server advertised the given fetch feature
// in its v2 capability advertisement (fetch=<feature>...).
func FetchSupports(server capability.List, feature string) bool {
	return commandSupports(server, capability.FetchCmd, feature)
}

// lsRefsSupportsUnborn reports whether the server advertised the ls-refs
// "unborn" feature (ls-refs=unborn).
func lsRefsSupportsUnborn(server capability.List) bool {
	return commandSupports(server, capability.LsRefs, "unborn")
}

// commandSupports reports whether the server listed feature in the
// space-separated value of command's capability.
func commandSupports(server capability.List, command capability.Capability, feature string) bool {
	for _, v := range server.Get(command) {
		if slices.Contains(strings.Fields(v), feature) {
			return true
		}
	}
	return false
}

// LsRefs lists references using the v2 ls-refs command run through cmd. It
// always requests peeled tags and symref targets so HEAD resolves to its
// branch, and requests unborn HEAD reporting when the server advertises it. An
// unborn HEAD is returned as a symbolic reference and named by UnbornHead. A
// server that advertised an object-format go-git does not know is refused
// before the command is sent.
func LsRefs(ctx context.Context, cmd CommandFunc, server capability.List, refPrefixes []string) (*packp.LsRefsOutput, error) {
	if err := CheckServerObjectFormat(server); err != nil {
		return nil, err
	}

	args := &packp.LsRefsArgs{
		Peel:        true,
		Symrefs:     true,
		Unborn:      lsRefsSupportsUnborn(server),
		RefPrefixes: refPrefixes,
	}

	out := &packp.LsRefsOutput{}
	if err := cmd(ctx, "ls-refs", args, out); err != nil {
		return nil, err
	}

	return out, nil
}

// IsEmptyLsRefs reports whether out advertises no reference with an object id,
// the v2 equivalent of an empty v0/v1 advertisement. An unborn HEAD is not a
// reference (connect.c process_ref_v2), and the decoder keeps it in References
// once at most. A symbolic HEAD that carries an object id is a reference, even
// when a ref-prefix left its target out of the result.
func IsEmptyLsRefs(out *packp.LsRefsOutput) bool {
	n := len(out.References)
	if out.UnbornHead != "" {
		n--
	}
	return n == 0
}

// wantsLocal reports whether every wanted object is already present in haves, so
// the fetch has nothing to retrieve.
func wantsLocal(wants, haves []plumbing.Hash) bool {
	if len(wants) == 0 {
		return false
	}
	have := make(map[plumbing.Hash]struct{}, len(haves))
	for _, h := range haves {
		have[h] = struct{}{}
	}
	for _, w := range wants {
		if _, ok := have[w]; !ok {
			return false
		}
	}
	return true
}

// FetchRound runs a single fetch command round with args and returns the
// decoded response. When out has Packfile set, packReader is positioned at
// the first pkt-line of the packfile section. Otherwise a packReader that
// implements io.Closer is drained and closed once the round is done, as an
// HTTP round owns its response body. A stream transport returns its
// persistent reader, which is not a Closer.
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
type FetchRound func(args *packp.FetchArgs) (out *packp.FetchOutput, packReader io.Reader, err error)

// FetchV2 drives the v2 fetch negotiation with [NegotiateV2] and stores the
// resulting packfile in st with [FetchPackV2].
func FetchV2(ctx context.Context, st storage.Storer, req *FetchRequest, round FetchRound) error {
	shallowInfo, packReader, err := NegotiateV2(ctx, st, req, round)
	if err != nil {
		return err
	}
	return FetchPackV2(ctx, st, packReader, shallowInfo, req)
}

// NegotiateV2 drives the have rounds of a v2 fetch through round. Each round
// sends the wants, the common commits acknowledged so far, and a growing
// batch of haves, until the server reports "ready" or the client stops
// offering haves and sends "done". It returns once the server starts the
// packfile section, with packReader positioned at it, and leaves st as it
// was.
//
// The caller owns packReader from then on. It holds the rest of the
// response: the packfile multiplexed on sideband-64k up to a flush-pkt.
// shallowInfo is the shallow update the server sent, if any. It has been
// checked against st's object format but not applied. [FetchPackV2] stores
// the pack and applies the update.
//
// It returns [ErrNoChange] without running a round when every want is among
// the haves and no deepening was asked for. The caller is responsible for
// validating optional features against the server advertisement (see
// FetchSupports) before requesting Filter or Depth.
func NegotiateV2(ctx context.Context, st storage.Storer, req *FetchRequest, round FetchRound) (shallowInfo *packp.ShallowUpdate, packReader io.Reader, err error) {
	if req.Depth == 0 && wantsLocal(req.Wants, req.Haves) {
		return nil, nil, ErrNoChange
	}

	baseArgs := &packp.FetchArgs{
		Wants:      req.Wants,
		OFSDelta:   true,
		NoProgress: req.Progress == nil,
		IncludeTag: req.IncludeTags,
	}
	if req.Filter != "" {
		baseArgs.Filter = req.Filter
	}
	if req.Depth > 0 {
		baseArgs.Deepen = req.Depth
		shallows, err := st.Shallow()
		if err != nil {
			return nil, nil, err
		}
		baseArgs.Shallows = shallows
	}

	negotiator := newHaveNegotiator(req.Haves)
	for {
		// The rounds run through round, which carries its own context, so
		// a cancelled ctx is only seen between them.
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}

		args := *baseArgs
		args.Wants = slices.Clone(baseArgs.Wants)
		args.Shallows = slices.Clone(baseArgs.Shallows)
		args.Haves, args.Done = negotiator.nextRound()

		out, packReader, err := round(&args)
		if err != nil {
			return nil, nil, err
		}
		// FetchPackV2 takes the filter from the request to tell whether the
		// server left objects out of the pack, so it cannot change here.
		if args.Filter != baseArgs.Filter {
			if c, ok := packReader.(io.Closer); ok {
				_ = c.Close()
			}
			return nil, nil, fmt.Errorf("transport: fetch round changed the filter to %q, set it in the request instead", args.Filter)
		}

		// A response without a section is the answer to a request without
		// wants. This one had wants, so its response was cut short.
		if out.Acknowledgments == nil && !out.Packfile {
			closeReader(packReader)
			return nil, nil, fmt.Errorf("transport: fetch response ended before its first section: %w", io.ErrUnexpectedEOF)
		}

		if out.ShallowInfo != nil {
			shallowInfo = &packp.ShallowUpdate{
				Shallows:   out.ShallowInfo.Shallows,
				Unshallows: out.ShallowInfo.Unshallows,
			}
			// A bad shallow line is refused before the pack is read, so a
			// rejected update stores nothing. The fetch fails, so the
			// response is closed without draining it for reuse.
			if err := CheckShallowUpdate(st, shallowInfo); err != nil {
				if c, ok := packReader.(io.Closer); ok {
					_ = c.Close()
				}
				return nil, nil, err
			}
		}

		if out.Acknowledgments != nil {
			negotiator.acknowledge(out.Acknowledgments.ACKs)
		}

		if out.Packfile {
			return shallowInfo, packReader, nil
		}

		closeReader(packReader)
		if args.Done {
			return nil, nil, fmt.Errorf("transport: server sent no packfile after done")
		}
	}
}

// FetchPackV2 stores the packfile section a v2 fetch response holds in st,
// reading packReader as [NegotiateV2] leaves it, and then applies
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
func FetchPackV2(ctx context.Context, st storage.Storer, packReader io.Reader, shallowInfo *packp.ShallowUpdate, req *FetchRequest) error {
	if shallowInfo != nil {
		if err := CheckShallowUpdate(st, shallowInfo); err != nil {
			if c, ok := packReader.(io.Closer); ok {
				_ = c.Close()
			}
			return err
		}
	}

	streamErr := streamPackfile(ctx, st, packReader, req.Progress, req.Filter)
	// streamPackfile wraps packReader in a NewContextReader, so whether this
	// may be closed is that wrapper's question to answer.
	if ReadFinished(ctx, streamErr) {
		closeReader(packReader)
	}
	if streamErr != nil {
		return streamErr
	}

	if shallowInfo != nil {
		return UpdateShallow(st, shallowInfo)
	}
	return nil
}

// streamPackfile demultiplexes the sideband-64k packfile stream into st.
//
// A non-empty filter means the server withheld the objects it matched, so the
// pack is recorded as coming from a promisor remote. Git reads unmarked
// absences as corruption: fsck reports broken links to them and gc fails.
func streamPackfile(ctx context.Context, st storage.Storer, packReader io.Reader, progress sideband.Progress, filter packp.Filter) error {
	reader := ioutil.NewContextReader(ctx, packReader)
	demuxer := sideband.NewDemuxer(sideband.Sideband64k, reader)
	if progress != nil {
		demuxer.Progress = progress
	}
	if filter != "" {
		// The marker is left empty. Git fills it with the refs it sought on
		// this path and leaves it empty when repacking, and accepts either,
		// because only the file's presence is ever consulted.
		if err := packfile.UpdatePromisorObjectStorage(st, demuxer, ""); err != nil {
			return err
		}
	} else if err := packfile.UpdateObjectStorage(st, demuxer); err != nil {
		return err
	}

	// Storage that parses the pack stops reading at its trailer, so read the
	// rest of the section here: an error the server sends after the pack
	// must fail the fetch, as must pack data after it, trailing progress
	// must reach the caller, and a stream session must be left after the
	// flush-pkt for its next command. The packfile section is always muxed,
	// and the demuxer stops at its closing flush-pkt.
	return DrainPackSection(demuxer)
}

// closeReader drains and closes r when it owns a closable resource (such as an
// HTTP response body). Draining any unread bytes (e.g. the v2 response-end
// pkt-line) before Close lets net/http reuse the connection across negotiation
// rounds. Persistent stream readers do not implement io.Closer and are left
// open for the next round.
func closeReader(r io.Reader) {
	if c, ok := r.(io.Closer); ok {
		_, _ = io.Copy(io.Discard, r)
		_ = c.Close()
	}
}

// CheckShallowUpdate returns an error when info holds an object ID that is
// not of st's object format. Call it before the pack is read, so that a
// rejected fetch leaves storage as it was.
func CheckShallowUpdate(st storage.Storer, info *packp.ShallowUpdate) error {
	cfg, err := st.Config()
	if err != nil {
		return err
	}
	format := formatcfg.DefaultObjectFormat
	if cfg != nil && cfg.Extensions.ObjectFormat != formatcfg.UnsetObjectFormat {
		format = cfg.Extensions.ObjectFormat
	}
	for _, hashes := range [][]plumbing.Hash{info.Shallows, info.Unshallows} {
		for _, h := range hashes {
			if h.HexSize() != format.HexSize() {
				return fmt.Errorf("shallow update: %s is not a %s object ID", h, format)
			}
		}
	}
	return nil
}

// UpdateShallow merges a shallow update into st's shallow boundary. The
// update must have passed [CheckShallowUpdate].
func UpdateShallow(st storage.Storer, info *packp.ShallowUpdate) error {
	shallows, err := st.Shallow()
	if err != nil {
		return err
	}

outer:
	for _, s := range info.Shallows {
		for _, old := range shallows {
			if s == old {
				continue outer
			}
		}
		shallows = append(shallows, s)
	}

	for _, s := range info.Unshallows {
		for i, old := range shallows {
			if s == old {
				shallows = append(shallows[:i], shallows[i+1:]...)
				break
			}
		}
	}

	return st.SetShallow(shallows)
}
