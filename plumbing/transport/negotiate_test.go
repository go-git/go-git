package transport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage/memory"
)

func TestNegotiatePackCloseBehavior(t *testing.T) {
	t.Parallel()

	hashA := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
	hashB := plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881")

	tests := []struct {
		name            string
		reader          []byte
		closeErr        error
		req             *FetchRequest
		wantErrIs       error
		wantErrText     string
		wantFlush       string
		wantNoErr       bool
		wantShallowsNil bool
	}{
		{
			name:      "no_change_eof_on_close",
			closeErr:  io.EOF,
			req:       &FetchRequest{Wants: []plumbing.Hash{hashA}, Haves: []plumbing.Hash{hashA}},
			wantErrIs: ErrNoChange,
			wantFlush: "0000",
		},
		{
			name:        "no_change_non_eof_on_close",
			closeErr:    io.ErrUnexpectedEOF,
			req:         &FetchRequest{Wants: []plumbing.Hash{hashA}, Haves: []plumbing.Hash{hashA}},
			wantErrText: "closing writer",
			wantFlush:   "0000",
		},
		{
			name:            "complete_eof_on_close",
			reader:          []byte("0008NAK\n"),
			closeErr:        io.EOF,
			req:             &FetchRequest{Wants: []plumbing.Hash{hashA}, Haves: []plumbing.Hash{hashB}},
			wantNoErr:       true,
			wantShallowsNil: true,
		},
		{
			name:            "complete_non_eof_on_close",
			reader:          []byte("0008NAK\n"),
			closeErr:        io.ErrUnexpectedEOF,
			req:             &FetchRequest{Wants: []plumbing.Hash{hashA}, Haves: []plumbing.Hash{hashB}},
			wantErrText:     "closing writer",
			wantShallowsNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			writer := newMockWriteCloser(nil)
			writer.closeErr = tt.closeErr

			shallows, err := NegotiatePack(
				context.TODO(),
				memory.NewStorage(),
				capability.List{},
				false,
				bytes.NewReader(tt.reader),
				writer,
				tt.req,
			)

			switch {
			case tt.wantNoErr:
				require.NoError(t, err)
			case tt.wantErrIs != nil:
				require.ErrorIs(t, err, tt.wantErrIs)
			default:
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrText)
				assert.ErrorIs(t, err, tt.closeErr)
			}

			if tt.wantFlush != "" {
				assert.Equal(t, tt.wantFlush, writer.writeBuf.String())
			}
			if tt.wantShallowsNil {
				assert.Nil(t, shallows)
			}
		})
	}
}

func TestNegotiatePackMultiRound(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		statelessRPC bool
		wantCount    int
		haveCount    int
		flushCount   int
	}{
		{
			name:         "stateful",
			statelessRPC: false,
			wantCount:    1,
			haveCount:    17,
			flushCount:   2,
		},
		{
			name:         "stateless",
			statelessRPC: true,
			wantCount:    2,
			haveCount:    17,
			flushCount:   3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			writer := negotiatePackMultiRound(t, tt.statelessRPC)
			out := writer.writeBuf.String()

			assert.Equal(t, tt.wantCount, strings.Count(out, "want "))
			assert.Equal(t, tt.haveCount, strings.Count(out, "have "))
			assert.Equal(t, tt.flushCount, strings.Count(out, "0000"))
		})
	}
}

func TestNegotiatePackStatelessRequeuesACKCommon(t *testing.T) {
	t.Parallel()

	commonHash := plumbing.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	reader := bytes.NewBuffer(nil)
	_, err := pktline.WriteString(reader, "ACK "+commonHash.String()+" common\n")
	require.NoError(t, err)
	_, err = pktline.WriteString(reader, "NAK\n")
	require.NoError(t, err)
	_, err = pktline.WriteString(reader, "NAK\n")
	require.NoError(t, err)

	writer := newMockWriteCloser(nil)
	haves := append([]plumbing.Hash{plumbing.NewHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}, makeSyntheticHaves(15)...)
	haves = append(haves, commonHash)
	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Haves: haves,
	}

	_, err = NegotiatePack(context.TODO(), memory.NewStorage(), capability.List{}, true, reader, writer, req)
	require.NoError(t, err)

	assert.Equal(t, 2, strings.Count(writer.writeBuf.String(), "have "+commonHash.String()), "ACK_common haves should be re-sent on subsequent stateless rounds")
}

func TestApplyServerACKs(t *testing.T) {
	t.Parallel()

	commonHash := plumbing.NewHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

	tests := []struct {
		name                   string
		statelessRPC           bool
		acks                   []packp.ACK
		initialCommon          map[plumbing.Hash]struct{}
		initialStatelessCommon []plumbing.Hash
		initialGotContinue     bool
		initialGotReady        bool
		initialInVein          int
		wantGotContinue        bool
		wantGotReady           bool
		wantInVein             int
		wantStatelessCommon    []plumbing.Hash
		wantCommonContains     []plumbing.Hash
	}{
		{
			name:                "ack_continue_resets_in_vein",
			acks:                []packp.ACK{{Status: packp.ACKContinue}},
			initialCommon:       map[plumbing.Hash]struct{}{},
			initialInVein:       123,
			wantGotContinue:     true,
			wantGotReady:        false,
			wantInVein:          0,
			wantStatelessCommon: nil,
		},
		{
			name:                "stateless_ack_common_requeues_and_resets",
			statelessRPC:        true,
			acks:                []packp.ACK{{Hash: commonHash, Status: packp.ACKCommon}},
			initialCommon:       map[plumbing.Hash]struct{}{},
			initialInVein:       77,
			wantGotContinue:     true,
			wantGotReady:        false,
			wantInVein:          0,
			wantStatelessCommon: []plumbing.Hash{commonHash},
			wantCommonContains:  []plumbing.Hash{commonHash},
		},
		{
			name:                   "duplicate_stateless_ack_common_does_not_duplicate",
			statelessRPC:           true,
			acks:                   []packp.ACK{{Hash: commonHash, Status: packp.ACKCommon}, {Hash: commonHash, Status: packp.ACKCommon}},
			initialCommon:          map[plumbing.Hash]struct{}{commonHash: {}},
			initialStatelessCommon: []plumbing.Hash{commonHash},
			initialGotContinue:     true,
			initialInVein:          55,
			wantGotContinue:        true,
			wantGotReady:           false,
			wantInVein:             55,
			wantStatelessCommon:    []plumbing.Hash{commonHash},
			wantCommonContains:     []plumbing.Hash{commonHash},
		},
		{
			name:                "ack_ready_sets_ready_and_resets",
			acks:                []packp.ACK{{Status: packp.ACKReady}},
			initialCommon:       map[plumbing.Hash]struct{}{},
			initialInVein:       42,
			wantGotContinue:     true,
			wantGotReady:        true,
			wantInVein:          0,
			wantStatelessCommon: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			answers := haveNegotiator{
				statelessRPC:    tt.statelessRPC,
				sent:            map[plumbing.Hash]struct{}{plumbing.ZeroHash: {}, commonHash: {}},
				common:          mapsClone(tt.initialCommon),
				repeat:          append([]plumbing.Hash(nil), tt.initialStatelessCommon...),
				anyAcknowledged: tt.initialGotContinue,
				ready:           tt.initialGotReady,
				unacknowledged:  tt.initialInVein,
			}

			answers.record(tt.acks)

			assert.Equal(t, tt.wantGotContinue, answers.anyAcknowledged)
			assert.Equal(t, tt.wantGotReady, answers.ready)
			assert.Equal(t, tt.wantInVein, answers.unacknowledged)
			assert.Equal(t, tt.wantStatelessCommon, answers.repeat)
			for _, h := range tt.wantCommonContains {
				assert.Contains(t, answers.common, h)
			}
		})
	}
}

func TestNegotiatePackStopsImmediatelyOnACKReady(t *testing.T) {
	t.Parallel()

	haves := makeSyntheticHaves(40)
	// Haves are offered from the end of the list.
	readyHash := haves[len(haves)-1]
	reader := bytes.NewBuffer(nil)
	_, err := pktline.WriteString(reader, "ACK "+readyHash.String()+" ready\n")
	require.NoError(t, err)

	writer := newMockWriteCloser(nil)
	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Haves: haves,
	}

	_, err = NegotiatePack(context.TODO(), memory.NewStorage(), capability.List{}, true, reader, writer, req)
	require.NoError(t, err)

	out := writer.writeBuf.String()
	assert.Equal(t, 2, strings.Count(out, "want "), "ACK_ready should send only the terminal done request after the first round")
	assert.Equal(t, firstHaveBatch, strings.Count(out, "have "), "ACK_ready should stop after the first batch")
}

// A fetch traced from git 2.54.0 over smart HTTP with protocol.version=0,
// against a server that does not advertise no-done. The server acknowledges
// one have of the first request as common and answers "ready" for a later
// one it lacks. The request that follows carries the wants, the common have
// and "done": the server has forgotten the first request, and builds the
// pack from the haves of the last one alone.
func TestNegotiatePackRepeatsCommonHavesAfterReady(t *testing.T) {
	t.Parallel()

	haves := makeSyntheticHaves(40)
	// Haves are offered from the end of the list.
	common, unknown := haves[len(haves)-3], haves[len(haves)-4]

	reader := bytes.NewBuffer(nil)
	for _, line := range []string{
		"ACK " + common.String() + " common\n",
		"ACK " + unknown.String() + " ready\n",
		"NAK\n",
		"ACK " + common.String() + "\n",
	} {
		_, err := pktline.WriteString(reader, line)
		require.NoError(t, err)
	}

	writer := newMockWriteCloser(nil)
	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Haves: haves,
	}

	_, err := NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, true, reader, writer, req)
	require.NoError(t, err)

	requests := strings.SplitAfter(writer.writeBuf.String(), "0000")
	require.Len(t, requests, 4, "two requests, each a want section and a have section")
	assert.Equal(t, "0032have "+common.String()+"\n0009done\n", requests[3])
}

// A server acknowledges an object the client never offered as a have: the
// commit the client wants, or one it has never heard of. Whatever the status
// of the acknowledgement, the client sends what it sends to a server that
// acknowledges nothing. In particular it does not offer the object as a have,
// which over a stateless connection would tell the server that the client
// holds it, and it does not take a wanted commit for one it already has.
func TestNegotiatePackPassesOverAcknowledgementOfHaveNotOffered(t *testing.T) {
	t.Parallel()

	wanted := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
	unknown := plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881")

	// 40 haves go out in three rounds, the last with "done", and every
	// round is answered.
	negotiate := func(t *testing.T, statelessRPC bool, answers ...string) string {
		t.Helper()

		reader := &answerScript{}
		for _, answer := range answers {
			for line := range strings.SplitAfterSeq(answer, "\n") {
				if line != "" {
					_, err := pktline.WriteString(reader, line)
					require.NoError(t, err)
				}
			}
		}
		writer := newMockWriteCloser(nil)
		req := &FetchRequest{Wants: []plumbing.Hash{wanted}, Haves: makeSyntheticHaves(40)}

		_, err := NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, statelessRPC, reader, writer, req)
		require.NoError(t, err)
		requireAllAnswersRead(t, reader)
		return writer.writeBuf.String()
	}

	for _, statelessRPC := range []bool{true, false} {
		for _, acknowledged := range []plumbing.Hash{wanted, unknown} {
			// An acknowledgement with a status is followed by NAK in the
			// same answer; one without a status is all of its answer.
			for _, answer := range []string{
				"ACK " + acknowledged.String() + " common\nNAK\n",
				"ACK " + acknowledged.String() + " continue\nNAK\n",
				"ACK " + acknowledged.String() + " ready\nNAK\n",
				"ACK " + acknowledged.String() + "\n",
			} {
				name := fmt.Sprintf("stateless %t, %q", statelessRPC, answer)
				t.Run(name, func(t *testing.T) {
					t.Parallel()

					unacknowledged := negotiate(t, statelessRPC, "NAK\n", "NAK\n", "NAK\n")
					written := negotiate(t, statelessRPC, answer, answer, "NAK\n")

					assert.Equal(t, unacknowledged, written)
					assert.NotContains(t, written, "have "+acknowledged.String())
				})
			}
		}
	}
}

func negotiatePackMultiRound(t *testing.T, statelessRPC bool) *mockWriteCloser {
	t.Helper()

	caps := capability.List{}
	reader := bytes.NewReader([]byte("0008NAK\n0008NAK\n"))
	writer := newMockWriteCloser(nil)

	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Haves: makeSyntheticHaves(17),
	}

	storer := memory.NewStorage()
	_, err := NegotiatePack(context.TODO(), storer, caps, statelessRPC, reader, writer, req)
	require.NoError(t, err)
	return writer
}

func makeSyntheticHaves(n int, keep ...plumbing.Hash) []plumbing.Hash {
	haves := make([]plumbing.Hash, 0, n)
	haves = append(haves, keep...)
	for i := len(haves); i < n; i++ {
		hash := fmt.Sprintf("%040x", i+1)
		haves = append(haves, plumbing.NewHash(strings.ReplaceAll(hash, "0", "a")))
	}
	return haves
}

func mapsClone(in map[plumbing.Hash]struct{}) map[plumbing.Hash]struct{} {
	out := make(map[plumbing.Hash]struct{}, len(in))
	maps.Copy(out, in)
	return out
}

// mockWriteCloser implements io.WriteCloser for testing.
type mockWriteCloser struct {
	writeBuf *bytes.Buffer
	writeErr error
	closeErr error
	closed   bool
}

func newMockWriteCloser(_ []byte) *mockWriteCloser {
	return &mockWriteCloser{
		writeBuf: &bytes.Buffer{},
	}
}

func (rw *mockWriteCloser) Write(p []byte) (int, error) {
	if rw.writeErr != nil {
		return 0, rw.writeErr
	}
	return rw.writeBuf.Write(p)
}

func (rw *mockWriteCloser) Close() error {
	rw.closed = true
	return rw.closeErr
}

func TestReconcileObjectFormatV2(t *testing.T) {
	t.Parallel()

	withFormat := func(v string) capability.List {
		var caps capability.List
		caps.Set(capability.ObjectFormat, v)
		return caps
	}

	t.Run("unknown algorithm is rejected", func(t *testing.T) {
		t.Parallel()
		err := ReconcileObjectFormatV2(memory.NewStorage(), withFormat("sha999"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported object-format")
	})

	t.Run("empty value is accepted for an sha1 client", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, ReconcileObjectFormatV2(memory.NewStorage(), withFormat("")))
	})

	t.Run("empty value rejects a sha256 client", func(t *testing.T) {
		t.Parallel()
		st := memory.NewStorage()
		cfg, err := st.Config()
		require.NoError(t, err)
		cfg.Extensions.ObjectFormat = formatcfg.SHA256
		require.NoError(t, st.SetConfig(cfg))

		err = ReconcileObjectFormatV2(st, withFormat(""))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not support algorithm")
	})

	t.Run("sha1 server with unset client is accepted", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, ReconcileObjectFormatV2(memory.NewStorage(), withFormat("sha1")))
	})

	t.Run("no advertisement is accepted for an sha1 client", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, ReconcileObjectFormatV2(memory.NewStorage(), capability.List{}))
	})
}

// TestNegotiatePackReturnsShallowDecodeError covers a v0/v1 depth fetch over an
// unbuffered stream, like the file transport's pipes, whose server sends a
// shallow-update the client cannot decode. The decode error must reach the
// caller rather than leave both ends blocked writing to each other.
func TestNegotiatePackReturnsShallowDecodeError(t *testing.T) {
	t.Parallel()

	toServer, clientW := io.Pipe()
	clientR, toClient := io.Pipe()
	// Unblock the fake server however the test ends.
	t.Cleanup(func() {
		_ = toServer.Close()
		_ = clientR.Close()
	})

	go func() {
		var upreq packp.UploadRequest
		if err := upreq.Decode(toServer); err != nil {
			return
		}
		if _, err := pktline.WriteString(toClient, "shallow not-a-hash\n"); err != nil {
			return
		}
		if err := pktline.WriteFlush(toClient); err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, toServer)
	}()

	caps := capability.List{}
	caps.Set(capability.Shallow)
	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Haves: makeSyntheticHaves(1),
		Depth: 1,
	}

	errc := make(chan error, 1)
	go func() {
		_, err := NegotiatePack(context.Background(), memory.NewStorage(), caps, false, clientR, clientW, req)
		errc <- err
	}()

	select {
	case err := <-errc:
		require.ErrorContains(t, err, "decoding shallow-update")
	case <-time.After(10 * time.Second):
		t.Fatal("NegotiatePack did not return the shallow-update decode error")
	}
}
