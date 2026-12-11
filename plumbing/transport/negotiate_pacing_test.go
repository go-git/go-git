package transport

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/test/gitenv"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

// The number of haves git 2.54.0 has offered by the end of each round of a
// v0 fetch, taken from packet traces of clients whose commits the server
// lacks: 300000 of them over smart HTTP, 6000 over file://.
func TestNextHaveTotalFollowsGit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		statelessRPC bool
		measured     []int
	}{
		{
			name:         "stateless",
			statelessRPC: true,
			measured: []int{
				16, 32, 64, 128, 256, 512, 1024, 2048, 4096, 8192, 16384,
				18022, 19824, 21806, 23986, 26384, 29022, 31924, 35116, 38627, 42489,
			},
		},
		{
			name:     "stateful",
			measured: []int{16, 32, 64, 96, 128, 160, 192, 224, 256, 288},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			total := firstHaveBatch
			for round, want := range tc.measured {
				assert.Equal(t, want, total, "round %d", round+1)
				total = nextHaveTotal(tc.statelessRPC, total)
			}
		})
	}
}

// answerScript holds the server's answers to a negotiation. It notes a read
// made after the last answer was taken, which a plain buffer would report as
// the end of the stream and a decoder as an empty answer.
type answerScript struct {
	bytes.Buffer
	overread bool
}

func (s *answerScript) Read(p []byte) (int, error) {
	if s.Len() == 0 {
		s.overread = true
	}
	return s.Buffer.Read(p)
}

// requireAllAnswersRead fails unless the client read every answer and asked
// for no more.
func requireAllAnswersRead(t *testing.T, s *answerScript) {
	t.Helper()
	require.Zero(t, s.Len(), "answers left unread")
	require.False(t, s.overread, "an answer was read that the server never sent")
}

// haveRounds returns the number of have lines in each round of a written
// negotiation. A round ends at the flush or the "done" that follows its
// haves.
func haveRounds(t *testing.T, written []byte) []int {
	t.Helper()

	var rounds []int
	haves := 0
	s := pktline.NewScanner(bytes.NewReader(written))
	for s.Scan() {
		line := string(s.Bytes())
		switch {
		case strings.HasPrefix(line, "have "):
			haves++
		case strings.HasPrefix(line, "done"), s.Len() == pktline.Flush && haves > 0:
			rounds = append(rounds, haves)
			haves = 0
		}
	}
	require.NoError(t, s.Err())
	return rounds
}

// Fetches traced from git 2.54.0 with GIT_TRACE_PACKET and
// protocol.version=0, by a client whose commits the server has none of: the
// haves per round over smart HTTP and over file://. The last round carries
// "done". When the haves run out in the middle of a round, that round is the
// last; when they run out exactly at the end of one, "done" follows in a
// round without haves.
func TestNegotiatePackHaveRoundsFollowGit(t *testing.T) {
	t.Parallel()

	stateful := slices.Concat([]int{16, 16}, slices.Repeat([]int{32}, 186), []int{16})

	tests := []struct {
		name         string
		statelessRPC bool
		haves        int
		rounds       []int
	}{
		{"stateless", true, 6000, []int{16, 16, 32, 64, 128, 256, 512, 1024, 2048, 1904}},
		{"stateful", false, 6000, stateful},
		{"stateful, haves end inside the second round", false, 20, []int{16, 4}},
		{"stateful, haves end inside the third round", false, 48, []int{16, 16, 16}},
		{"stateful, haves end with the first round", false, 16, []int{16, 0}},
		{"stateful, haves end with the second round", false, 32, []int{16, 16, 0}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reader := &answerScript{}
			// One answer per round.
			for range tc.rounds {
				_, err := pktline.WriteString(reader, "NAK\n")
				require.NoError(t, err)
			}
			haves := make([]plumbing.Hash, tc.haves)
			for i := range haves {
				haves[i] = plumbing.NewHash(fmt.Sprintf("%040x", i+1))
			}
			writer := newMockWriteCloser(nil)
			req := &FetchRequest{
				Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
				Haves: haves,
			}

			_, err := NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, tc.statelessRPC, reader, writer, req)
			require.NoError(t, err)

			assert.Equal(t, tc.rounds, haveRounds(t, writer.writeBuf.Bytes()))
			requireAllAnswersRead(t, reader)
		})
	}
}

// Fetches traced from git 2.54.0 over smart HTTP with protocol.version=0, in
// which the server acknowledges one have as common and nothing after it: the
// first have offered, and the 131st. The client had 6000 further commits the
// server lacks, and the server a branch the client shares nothing with, so
// that it never answers "ready".
//
// git checks the unacknowledged haves between rounds. The round that takes
// them past 256 is sent whole, and "done" follows in a request with no new
// haves; exactly 256 is not enough to stop. Every request repeats the common
// have, which is the extra have counted from the round after the
// acknowledgement on.
func TestNegotiatePackGivesUpLikeGit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// common is the position, counted from 1, of the have the server
		// acknowledges, and ackRound the round it is offered in.
		common, ackRound int
		rounds           []int
	}{
		{"first have common", 1, 1, []int{16, 16 + 1, 32 + 1, 64 + 1, 128 + 1, 256 + 1, 0 + 1}},
		{"131st have common", 131, 5, []int{16, 16, 32, 64, 128, 256 + 1, 512 + 1, 0 + 1}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			haves := make([]plumbing.Hash, 6001)
			for i := range haves {
				haves[i] = plumbing.NewHash(fmt.Sprintf("%040x", i+1))
			}
			common := haves[tc.common-1]

			reader := &answerScript{}
			for round := 1; round <= len(tc.rounds); round++ {
				if round == tc.ackRound {
					_, err := pktline.WriteString(reader, "ACK "+common.String()+" common\n")
					require.NoError(t, err)
				}
				_, err := pktline.WriteString(reader, "NAK\n")
				require.NoError(t, err)
			}
			writer := newMockWriteCloser(nil)
			req := &FetchRequest{
				Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
				Haves: haves,
			}

			_, err := NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, true, reader, writer, req)
			require.NoError(t, err)

			written := writer.writeBuf.Bytes()
			assert.Equal(t, tc.rounds, haveRounds(t, written))
			assert.Equal(t, 1, strings.Count(string(written), "done\n"), "done is sent once, in the last request")
			requireAllAnswersRead(t, reader)
		})
	}
}

// Fetches traced from git 2.54.0 over file:// with protocol.version=0. The
// client had 6000 commits the server lacks, offered newest first, with one
// or two commits the server has placed among them; the server had a branch
// the client shares nothing with, so that it never answers "ready".
//
// On a stateful connection git writes a round before it has read the answer
// to the one before. An acknowledgement is therefore seen one round late,
// and the count of unacknowledged haves starts again when it is read, the
// round already written included. Nine more rounds of 32 take the count
// past 256, and "done" follows in a round of its own.
func TestNegotiatePackStatefulGivesUpLikeGit(t *testing.T) {
	t.Parallel()

	rounds := func(of32 int) []int {
		return slices.Concat([]int{16, 16}, slices.Repeat([]int{32}, of32), []int{0})
	}

	tests := []struct {
		name string
		// common are the positions, counted from 1, of the haves the
		// server acknowledges.
		common []int
		rounds []int
	}{
		{"1st have", []int{1}, rounds(9)},
		{"16th have, last of the first round", []int{16}, rounds(9)},
		{"17th have, first of the second round", []int{17}, rounds(10)},
		{"33rd have", []int{33}, rounds(11)},
		{"131st have", []int{131}, rounds(14)},
		{"300th have, after more than 256 unacknowledged", []int{300}, rounds(19)},
		{"1st and 200th have", []int{1, 200}, rounds(16)},
		{"20th and 40th have", []int{20, 40}, rounds(11)},
		{"1st and 320th have, the second in the last round offered", []int{1, 320}, rounds(9)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			haves := make([]plumbing.Hash, 6001)
			for i := range haves {
				haves[i] = plumbing.NewHash(fmt.Sprintf("%040x", i+1))
			}

			// One answer per round of haves, then the answer to "done".
			reader := &answerScript{}
			offered := 0
			for _, n := range tc.rounds[:len(tc.rounds)-1] {
				for _, pos := range tc.common {
					if pos > offered && pos <= offered+n {
						_, err := pktline.WriteString(reader, "ACK "+haves[pos-1].String()+" common\n")
						require.NoError(t, err)
					}
				}
				offered += n
				_, err := pktline.WriteString(reader, "NAK\n")
				require.NoError(t, err)
			}
			_, err := pktline.WriteString(reader, "NAK\n")
			require.NoError(t, err)

			writer := newMockWriteCloser(nil)
			req := &FetchRequest{
				Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
				Haves: haves,
			}

			_, err = NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, false, reader, writer, req)
			require.NoError(t, err)

			assert.Equal(t, tc.rounds, haveRounds(t, writer.writeBuf.Bytes()))
			requireAllAnswersRead(t, reader)
		})
	}
}

// A server that is offered neither multi_ack nor multi_ack_detailed answers a
// round with NAK until a have is common, then with one acknowledgement
// without a status. The answers are those of git upload-pack 2.54.0, and the
// rounds on a stateful connection those of the git client against it.
//
// On a stateful connection nothing follows that acknowledgement, not even
// for "done": the next bytes are the pack. The client may have a round or
// "done" itself on the wire by the time it reads the acknowledgement, and
// whatever it has written, it reads no further answer.
//
// A stateless server starts anew with every request, so it does answer the
// request that carries "done". That request repeats the acknowledged have,
// which is the one more have counted in its round, and the server
// acknowledges it again.
func TestNegotiatePackStopsAtAcknowledgementWithoutStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		statelessRPC bool
		haves        int
		// common is the position, counted from 1, of the have the server
		// acknowledges.
		common  int
		answers []string
		rounds  []int
	}{
		{"stateful, acknowledged while done is on the wire", false, 16, 1, []string{"ACK"}, []int{16, 0}},
		{"stateful, acknowledged while the last haves are on the wire", false, 20, 1, []string{"ACK"}, []int{16, 4}},
		{"stateful, acknowledged in the round before the last", false, 40, 20, []string{"NAK", "ACK"}, []int{16, 16, 8}},
		{"stateful, acknowledged in the last round", false, 40, 40, []string{"NAK", "NAK", "ACK"}, []int{16, 16, 8}},
		{"stateful, acknowledged with haves left to offer", false, 100, 20, []string{"NAK", "ACK"}, []int{16, 16, 32, 0}},
		{"stateless, acknowledged in the first request", true, 16, 1, []string{"ACK", "ACK"}, []int{16, 0 + 1}},
		{"stateless, acknowledged in the second request", true, 100, 20, []string{"NAK", "ACK", "ACK"}, []int{16, 16, 0 + 1}},
		{"stateless, acknowledged in the last request", true, 100, 100, []string{"NAK", "NAK", "NAK", "ACK"}, []int{16, 16, 32, 36}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			haves := make([]plumbing.Hash, tc.haves)
			for i := range haves {
				haves[i] = plumbing.NewHash(fmt.Sprintf("%040x", i+1))
			}
			common := haves[tc.common-1]

			reader := &answerScript{}
			for _, answer := range tc.answers {
				if answer == "ACK" {
					answer += " " + common.String()
				}
				_, err := pktline.WriteString(reader, answer+"\n")
				require.NoError(t, err)
			}

			writer := newMockWriteCloser(nil)
			req := &FetchRequest{
				Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
				Haves: haves,
			}

			_, err := NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, tc.statelessRPC, reader, writer, req)
			require.NoError(t, err)

			assert.Equal(t, tc.rounds, haveRounds(t, writer.writeBuf.Bytes()))
			requireAllAnswersRead(t, reader)
		})
	}
}

// A stateless server that knows no multi-ack has forgotten its acknowledgement
// by the time "done" arrives in a request of its own. Unless that request
// names the acknowledged have, the server builds a pack of everything the
// wants reach.
func TestNegotiatePackStatelessRepeatsHaveAcknowledgedWithoutStatus(t *testing.T) {
	t.Parallel()

	haves := makeSyntheticHaves(40)
	common := haves[2]

	reader := &answerScript{}
	for range 2 {
		_, err := pktline.WriteString(reader, "ACK "+common.String()+"\n")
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
	requireAllAnswersRead(t, reader)
}

// After its first acknowledgement without a status a server can send more of
// them, for haves of a round the client had already written, and the pack
// follows the last. With a reader that can look ahead the client reads them
// all and leaves the reader at the pack.
func TestNegotiatePackReadsEveryAcknowledgementAheadOfThePack(t *testing.T) {
	t.Parallel()

	const pack = "PACK\x00\x00\x00\x02\x00\x00\x00\x00 and the rest of a pack"

	haves := makeSyntheticHaves(100)
	tip, parent, grandparent := haves[0], haves[1], haves[19]

	var answers bytes.Buffer
	for _, common := range []plumbing.Hash{tip, parent, grandparent} {
		_, err := pktline.WriteString(&answers, "ACK "+common.String()+"\n")
		require.NoError(t, err)
	}
	answers.WriteString(pack)
	reader := bufio.NewReader(&answers)

	writer := newMockWriteCloser(nil)
	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Haves: haves,
	}

	_, err := NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, false, reader, writer, req)
	require.NoError(t, err)

	assert.Equal(t, []int{16, 16, 0}, haveRounds(t, writer.writeBuf.Bytes()))
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, pack, string(rest))
}

// linearHistory returns a repository with a branch main of 23 commits, each
// the child of the one before, and their names from the oldest on.
func linearHistory(t *testing.T) (*canonicalRepo, []string) {
	t.Helper()

	repo := newCanonicalRepo(t)
	history := make([]string, 0, 23)
	for i := range 23 {
		name := fmt.Sprintf("commit%02d", i)
		// The first commit has no parent, every other one the commit before.
		repo.commit(name, history[max(i-1, 0):]...)
		history = append(history, name)
	}
	repo.branch("main", "commit22")
	return repo, history
}

// statelessUploadPack answers every request with a git upload-pack of its
// own, as a smart HTTP server does: the server keeps nothing from one request
// to the next, and what is left unread of an answer is dropped when the next
// request goes out.
type statelessUploadPack struct {
	repo    *canonicalRepo
	request bytes.Buffer
	*bufio.Reader
}

func (s *statelessUploadPack) Write(p []byte) (int, error) { return s.request.Write(p) }

func (s *statelessUploadPack) Close() error {
	cmd := gitenv.Command("git", "upload-pack", "--stateless-rpc", s.repo.dir)
	cmd.Stdin = bytes.NewReader(s.request.Bytes())
	response, err := cmd.Output()
	s.request.Reset()
	s.Reader = bufio.NewReader(bytes.NewReader(response))
	return err
}

// A client that asks for neither multi_ack nor multi_ack_detailed fetches
// from git upload-pack over a stateless connection. When the server has a
// have, the pack holds only what that have does not reach; when it has none,
// the pack holds the whole history.
func TestNegotiatePackStatelessWithoutMultiAckFetchesOnlyWhatIsMissing(t *testing.T) {
	t.Parallel()

	repo, history := linearHistory(t)
	// A shared commit, offered right before its parent.
	child := 19
	pair := repo.hashes([]string{history[child], history[child-1]})
	unknown := makeSyntheticHaves(20)

	tests := []struct {
		name  string
		haves []plumbing.Hash
		// commits are the commits expected in the pack.
		commits []string
	}{
		// Twenty or more haves do not fit the first request, so "done" goes
		// out in a second one.
		{"one have shared, done in a second request", slices.Concat([]plumbing.Hash{repo.commits["commit19"]}, unknown), history[20:]},
		{"a commit and its parent shared, done in a second request", slices.Concat(pair, unknown), history[child+1:]},
		{"a commit and its parent shared, done in the same request", pair, history[child+1:]},
		{"nothing shared", unknown, history},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := &statelessUploadPack{repo: repo}
			req := &FetchRequest{Wants: []plumbing.Hash{repo.commits["commit22"]}, Haves: tc.haves}

			_, err := NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, true, server, server, req)
			require.NoError(t, err)

			pack := memory.NewStorage()
			require.NoError(t, packfile.UpdateObjectStorage(pack, server))
			assert.Equal(t, tc.commits, repo.commitNames(pack))
			// A commit, its tree and the one file it adds.
			assert.Len(t, pack.Objects, 3*len(tc.commits))
		})
	}
}

// The same client fetches from git upload-pack over a stateful connection
// while it shares a linear history with the server. The server acknowledges
// more than one have without a status, and the pack that follows them is read
// from where they end.
func TestNegotiatePackStatefulWithoutMultiAckFetchesLinearHistory(t *testing.T) {
	t.Parallel()

	repo, history := linearHistory(t)
	child := 19

	tests := []struct {
		name    string
		haves   []plumbing.Hash
		commits []string
	}{
		{"all of the shared history offered", repo.hashes(history[:20]), history[20:]},
		{"a commit and its parent offered", repo.hashes([]string{history[child], history[child-1]}), history[child+1:]},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cmd := gitenv.CommandContext(t.Context(), "git", "upload-pack", repo.dir)
			toServer, err := cmd.StdinPipe()
			require.NoError(t, err)
			fromServer, err := cmd.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())
			t.Cleanup(func() { _ = cmd.Wait() })

			reader := bufio.NewReader(fromServer)
			require.NoError(t, (&packp.AdvRefs{}).Decode(reader))

			req := &FetchRequest{Wants: []plumbing.Hash{repo.commits["commit22"]}, Haves: tc.haves}
			_, err = NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, false, reader, toServer, req)
			require.NoError(t, err)

			pack := memory.NewStorage()
			require.NoError(t, packfile.UpdateObjectStorage(pack, reader))
			assert.Equal(t, tc.commits, repo.commitNames(pack))
			assert.Len(t, pack.Objects, 3*len(tc.commits))
		})
	}
}

// The wait for what follows the last acknowledgement ends with the context,
// as the reads before it do.
func TestNegotiatePackStopsWaitingAfterDoneWhenContextIsCancelled(t *testing.T) {
	t.Parallel()

	fromServer, serverWrites := io.Pipe()
	t.Cleanup(func() { _ = serverWrites.Close() })
	reader := bufio.NewReader(fromServer)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	req := &FetchRequest{Wants: []plumbing.Hash{plumbing.NewHash("1111111111111111111111111111111111111111")}}
	errs := make(chan error, 1)
	go func() {
		_, err := NegotiatePack(ctx, memory.NewStorage(), capability.List{}, false, reader, ioutil.WriteNopCloser(io.Discard), req)
		errs <- err
	}()

	_, err := io.WriteString(serverWrites, "0008NAK\n")
	require.NoError(t, err)
	// Long enough for the client to have read the answer and be waiting.
	time.AfterFunc(200*time.Millisecond, cancel)

	select {
	case err := <-errs:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("NegotiatePack did not return after the context was cancelled")
	}
}

// The haves are offered in the order the caller gives them, so a caller that
// knows which of its commits the server is likely to share can put those
// first and reach "ready" in fewer rounds.
func TestNegotiatePackOffersHavesInTheOrderGiven(t *testing.T) {
	t.Parallel()

	// Descending, so that haves sorted on their way out would show.
	haves := make([]plumbing.Hash, 100)
	for i := range haves {
		haves[i] = plumbing.NewHash(fmt.Sprintf("%040x", len(haves)-i))
	}
	reader := &answerScript{}
	for range 4 {
		_, err := pktline.WriteString(reader, "NAK\n")
		require.NoError(t, err)
	}

	writer := newMockWriteCloser(nil)
	req := &FetchRequest{
		Wants: []plumbing.Hash{plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")},
		Haves: slices.Clone(haves),
	}
	_, err := NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, true, reader, writer, req)
	require.NoError(t, err)
	requireAllAnswersRead(t, reader)

	var offered []plumbing.Hash
	s := pktline.NewScanner(bytes.NewReader(writer.writeBuf.Bytes()))
	for s.Scan() {
		if line, ok := strings.CutPrefix(string(s.Bytes()), "have "); ok {
			offered = append(offered, plumbing.NewHash(strings.TrimSuffix(line, "\n")))
		}
	}
	require.NoError(t, s.Err())
	assert.Equal(t, haves, offered)
	assert.Equal(t, haves, req.Haves)
}

// Encoding the upload request sorts its wants in place. When the wants and
// the haves share an array, that must not change which haves are offered,
// or the client would offer an object it only wants and the server would
// leave it out of the pack.
func TestNegotiatePackOffersHavesOfSliceSharedWithWants(t *testing.T) {
	t.Parallel()

	shared := makeSyntheticHaves(17)
	wantOnly := plumbing.NewHash("0000000000000000000000000000000000000001")
	shared = append(shared, wantOnly)
	last := shared[16]
	reader := &answerScript{}
	for range 2 {
		_, err := pktline.WriteString(reader, "NAK\n")
		require.NoError(t, err)
	}

	writer := newMockWriteCloser(nil)
	req := &FetchRequest{
		Wants: shared[16:18],
		Haves: shared[:17],
	}
	_, err := NegotiatePack(context.Background(), memory.NewStorage(), capability.List{}, true, reader, writer, req)
	require.NoError(t, err)

	out := writer.writeBuf.String()
	assert.Contains(t, out, "have "+last.String())
	assert.NotContains(t, out, "have "+wantOnly.String())
}
