package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/test/gitenv"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

// negotiate serves a stateless v0/v1 request in a single round with git and
// with go-git, and returns the ACK and NAK lines of each. The request is
// written by hand because packp sorts wants and haves, and git's answers
// depend on their order. The haves u1 and u2 name objects the server does not
// have, and blob:X names the blob that commit X adds.
func negotiate(t testing.TB, r *canonicalRepo, mode string, wants, shallows []string, depth int, haves []string, done bool) (canonical, got []string) {
	t.Helper()
	unknown := map[string]plumbing.Hash{
		"u1": plumbing.NewHash("0123456789abcdef0123456789abcdef01234567"),
		"u2": plumbing.NewHash("1123456789abcdef0123456789abcdef01234567"),
	}

	var caps []string
	if mode != "" {
		caps = append(caps, mode)
	}
	if depth > 0 || len(shallows) > 0 {
		caps = append(caps, "shallow")
	}
	var req bytes.Buffer
	writeLine := func(format string, a ...any) {
		_, err := pktline.Writef(&req, format, a...)
		require.NoError(t, err)
	}
	for i, w := range r.hashes(wants) {
		if i == 0 && len(caps) > 0 {
			writeLine("want %s %s\n", w, strings.Join(caps, " "))
		} else {
			writeLine("want %s\n", w)
		}
	}
	for _, s := range r.hashes(shallows) {
		writeLine("shallow %s\n", s)
	}
	if depth > 0 {
		writeLine("deepen %d\n", depth)
	}
	require.NoError(t, pktline.WriteFlush(&req))
	for _, n := range haves {
		h, ok := unknown[n]
		if c, isBlob := strings.CutPrefix(n, "blob:"); isBlob {
			h = r.files[r.commits[c]][c]
		} else if !ok {
			h = r.commits[n]
		}
		writeLine("have %s\n", h)
	}
	if done {
		writeLine("done\n")
	} else {
		require.NoError(t, pktline.WriteFlush(&req))
	}

	// The shallow update is compared by the shallow tests, which do not
	// depend on its order.
	ackLines := func(raw []byte) []string {
		lines := slices.DeleteFunc(responseLines(t, raw), func(l string) bool {
			return strings.HasPrefix(l, "shallow ") || strings.HasPrefix(l, "unshallow ")
		})
		for i, l := range lines {
			lines[i] = strings.TrimSuffix(l, "\n")
		}
		return lines
	}
	return ackLines(canonicalUploadPack(t, r, req.Bytes())), ackLines(goGitUploadPack(t, r, req.Bytes()))
}

// requireReadinessAnswers skips the test unless git is at least 2.20. The
// answers these tests compare were recorded with git 2.54; older versions
// were not checked and may send "ready" or "continue" in other rounds.
func requireReadinessAnswers(t testing.TB) {
	t.Helper()
	requireGitAtLeast(t, 2, 20, "the readiness answers recorded in these tests")
}

func TestUploadPackV1NegotiationMatchesCanonical(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"", "multi_ack", "multi_ack_detailed"} {
		for _, tc := range []struct {
			name     string
			wants    []string
			haves    []string
			shallows []string
			depth    int
			// readinessAnswers marks cases whose ACKs depend on requireReadinessAnswers.
			readinessAnswers bool
		}{
			{name: "unknown have", wants: []string{"D"}, haves: []string{"u1"}},
			{name: "ancestor have", wants: []string{"D"}, haves: []string{"C"}},
			{name: "have on another branch", wants: []string{"Y"}, haves: []string{"C"}},
			// A have that is the parent of an earlier have is acknowledged but
			// does not end the plain ACKs: the binary keeps acknowledging.
			{name: "have and its parent", wants: []string{"D"}, haves: []string{"M", "C"}},
			{name: "parent before child", wants: []string{"D"}, haves: []string{"C", "M"}},
			{name: "unknown then ancestor", wants: []string{"D"}, haves: []string{"u1", "C"}},
			// Any object the server has counts as common, so the final ACK
			// after "done" can name a blob.
			{name: "ancestor then blob", wants: []string{"D"}, haves: []string{"C", "blob:A"}},
			{name: "blob then unknown", wants: []string{"D"}, haves: []string{"blob:A", "u1"}},
			{name: "two wants anchored through a parent", wants: []string{"D", "Y"}, haves: []string{"C"}},
			{name: "two wants, one unrelated", wants: []string{"D", "Z"}, haves: []string{"C"}},
			{name: "two wants through a shared ancestor", wants: []string{"D", "Y"}, haves: []string{"A"}},
			{name: "descendant of the want", wants: []string{"M"}, haves: []string{"D"}},
			// W2 is older than the common C2, and the binary still counts W2
			// as reaching its parent D, which the client has.
			{name: "want and its parent older than the common commit", wants: []string{"W1", "W2"}, haves: []string{"C2"}, readinessAnswers: true},
			{name: "want and its parent older than the common commit, parent first", wants: []string{"W2", "W1"}, haves: []string{"C2"}, readinessAnswers: true},
			// W3's only parent W2 is an older want that reaches D, and the
			// binary counts W3 as reaching D too.
			{name: "want whose only parent is an older want", wants: []string{"W3", "W2"}, haves: []string{"C2"}, readinessAnswers: true},
			// Deepening unshallows M, and the binary also requires M's parents
			// C and Y to reach a common commit before answering "ready".
			{name: "deepen a shallow clone", wants: []string{"D"}, haves: []string{"D"}, shallows: []string{"M"}, depth: 3},
			// The client's shallow D does not make its parent M, which F forks
			// from, count as had.
			{name: "fork below a shallow tip", wants: []string{"F"}, haves: []string{"D"}, shallows: []string{"D"}},
			{name: "fork below a shallow tip, then unknown", wants: []string{"F"}, haves: []string{"D", "u1"}, shallows: []string{"D"}},
			// The root K is already had as N's parent, so it adds no common
			// commit, but sending it lowers the cutoff below L, and V then
			// reaches K: the binary answers the second u1 with "ready".
			{name: "had root that lowers the cutoff", wants: []string{"V"}, haves: []string{"N", "u1", "K", "u1"}},
			// R moves no cutoff and has no parents, but is a new common
			// commit that W reaches: the binary answers the second u1 with
			// "ready".
			{name: "newer common root", wants: []string{"W"}, haves: []string{"O", "u1", "R", "u1"}},
		} {
			for _, done := range []bool{false, true} {
				name := mode + "/" + tc.name
				if done {
					name += "/done"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					// The gated cases send only known haves, for which the
					// binary reports readiness solely in the "ACK ready" that
					// multi_ack_detailed sends at a flush.
					if tc.readinessAnswers && mode == "multi_ack_detailed" && !done {
						requireReadinessAnswers(t)
					}
					r := mergeHistory(t)
					r.branch("side", "Y")
					r.branch("merge", "M")
					r.commit("Z")
					r.branch("z", "Z")
					r.commit("W2", "D")
					r.commit("C2", "D")
					r.commit("W1", "W2", "C2")
					r.commit("W3", "W2")
					r.branch("w1", "W1")
					r.branch("w2", "W2")
					r.branch("w3", "W3")
					r.commit("F", "M")
					r.branch("f", "F")
					r.commit("O")
					r.branch("o", "O")
					r.commit("R")
					r.commit("W", "R")
					r.branch("w", "W")
					r.commit("K")
					r.commit("L", "K")
					r.commit("N", "K")
					r.commit("V", "L")
					r.branch("n", "N")
					r.branch("v", "V")

					canonical, got := negotiate(t, r, mode, tc.wants, tc.shallows, tc.depth, tc.haves, done)
					require.Equal(t, canonical, got)
				})
			}
		}
	}
}

// TestUploadPackV1NegotiationOnSkewedHistoryMatchesCanonical covers commits
// dated before their parents, or at the same second as the cutoff. The binary
// then says "ready" for one have and not for a later one, and the order of the
// wants can change the answer.
func TestUploadPackV1NegotiationOnSkewedHistoryMatchesCanonical(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		build func(at func(minutes int, name string, parents ...string))
		wants []string
		haves []string
		// readinessAnswers marks cases whose ACKs depend on requireReadinessAnswers.
		readinessAnswers bool
	}{
		{
			// S is dated before its ancestor W2. After each unknown have the
			// binary decides afresh, so X leading to Cm through S for the
			// first one says nothing about T for the next.
			name: "commit that reached a common one in an earlier walk",
			build: func(at func(int, string, ...string)) {
				at(1, "A")
				at(2, "W2", "A")
				at(3, "Cm", "A")
				at(4, "X", "W2")
				at(-60, "S", "X", "Cm")
				at(11, "T", "X")
				at(12, "U", "Cm")
			},
			wants: []string{"S", "W2", "T"},
			haves: []string{"Cm", "u1", "U", "u2"},
		},
		{
			// Cm2 lowers the cutoff below W, and the binary withdraws the
			// "ready" it gave for the haves before it.
			name: "ready withdrawn after the cutoff moves earlier",
			build: func(at func(int, string, ...string)) {
				at(1, "A")
				at(2, "W", "A")
				at(3, "Cm2", "A")
				at(6, "X", "W")
				at(4, "Y", "X")
				at(5, "Cm", "A")
				at(-60, "S1", "Y", "Cm")
				at(10, "T", "X")
			},
			wants:            []string{"S1", "W", "T"},
			haves:            []string{"Cm", "u1", "Cm2", "u2"},
			readinessAnswers: true,
		},
		{
			// P has the parents C1, which leads to the common Cm, and C2,
			// which leads through X to the older want W. The binary does
			// not count T, whose parent is X, as reaching Cm.
			name: "parent walked after a sibling reached a common commit",
			build: func(at func(int, string, ...string)) {
				at(1, "A")
				at(2, "W", "A")
				at(3, "Cm", "A")
				at(6, "X", "W")
				at(5, "C1", "A")
				at(7, "C2", "X")
				at(8, "P", "C1", "C2")
				at(-60, "S", "P")
				at(10, "T", "X")
			},
			wants: []string{"S", "W", "T"},
			haves: []string{"Cm", "u1"},
		},
		{
			// As above, but the parent the client has comes first in P's
			// parent list. The binary still does not count T as reaching Cm.
			name: "parent walked after a sibling that the client has",
			build: func(at func(int, string, ...string)) {
				at(10, "A")
				at(20, "W", "A")
				at(30, "Cm", "A")
				at(60, "X", "W")
				at(70, "C2", "X")
				at(80, "P", "A", "C2")
				at(5, "S", "P")
				at(100, "T", "X")
			},
			wants: []string{"S", "W", "T"},
			haves: []string{"Cm", "u1"},
		},
		{
			// S, the oldest want, leads to V through its second parent and V
			// to the older want W1. V is asked for as well, and once W1 is
			// known to reach A the binary counts V as reaching it too.
			name: "want that an older want passed through",
			build: func(at func(int, string, ...string)) {
				at(10, "A")
				at(20, "W1", "A")
				at(30, "Cm", "A")
				at(40, "V", "W1")
				at(5, "S", "Cm", "V")
			},
			wants:            []string{"S", "W1", "V"},
			haves:            []string{"Cm", "u1"},
			readinessAnswers: true,
		},
		{
			// P is dated the same second as the common Cm. Only parents
			// dated before the cutoff are left out, so W reaches A
			// through P.
			name: "parent dated the same second as the cutoff",
			build: func(at func(int, string, ...string)) {
				at(1, "A")
				at(2, "Cm", "A")
				at(2, "P", "A")
				at(3, "W", "P")
			},
			wants: []string{"W"},
			haves: []string{"Cm", "u1"},
		},
		{
			// W1 and W2 are dated the same second, before the common Cm.
			// With W1 asked for first the binary says ready.
			name: "wants dated the same second, parent first",
			build: func(at func(int, string, ...string)) {
				at(1, "A")
				at(5, "Cm", "A")
				at(2, "W1", "A")
				at(2, "W2", "W1")
			},
			wants:            []string{"W1", "W2"},
			haves:            []string{"Cm", "u1"},
			readinessAnswers: true,
		},
		{
			// With W2 asked for first the binary withholds readiness.
			name: "wants dated the same second, child first",
			build: func(at func(int, string, ...string)) {
				at(1, "A")
				at(5, "Cm", "A")
				at(2, "W1", "A")
				at(2, "W2", "W1")
			},
			wants:            []string{"W2", "W1"},
			haves:            []string{"Cm", "u1"},
			readinessAnswers: true,
		},
	} {
		for _, mode := range []string{"", "multi_ack", "multi_ack_detailed"} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				// Only multi_ack and multi_ack_detailed answer an unknown
				// have with readiness.
				if tc.readinessAnswers && mode != "" {
					requireReadinessAnswers(t)
				}
				r := newCanonicalRepo(t)
				base := r.when
				tc.build(func(minutes int, name string, parents ...string) {
					r.when = base.Add(time.Duration(minutes-1) * time.Minute)
					r.commit(name, parents...)
				})
				for _, n := range slices.Concat(tc.wants, tc.haves) {
					if _, ok := r.commits[n]; ok {
						r.branch(strings.ToLower(n), n)
					}
				}

				canonical, got := negotiate(t, r, mode, tc.wants, nil, 0, tc.haves, false)
				require.Equal(t, canonical, got)
			})
		}
	}
}

// TestUploadPackV1NegotiationWithTagWantsMatchesCanonical checks how wants
// that are annotated tags count towards readiness. A tag counts as the
// commit it peels to, ordered by that commit's date: W2 reaches the common
// history only when the older W1 is wanted too, even through a tag. A tag
// of a blob asks for no history, and a tag of the unrelated Z holds
// readiness back as Z itself would.
func TestUploadPackV1NegotiationWithTagWantsMatchesCanonical(t *testing.T) {
	t.Parallel()
	requireReadinessAnswers(t)

	for _, tc := range []struct {
		name  string
		wants []string
		ready bool
	}{
		{name: "child alone", wants: []string{"W2"}},
		{name: "child, then tag of its parent", wants: []string{"W2", "tag:W1"}, ready: true},
		{name: "child, then tag of a tag of its parent", wants: []string{"W2", "tag:tag:W1"}, ready: true},
		{name: "commit and tag of a blob", wants: []string{"W1", "tag:blob"}, ready: true},
		{name: "commit and tag of an unrelated commit", wants: []string{"W1", "tag:Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newCanonicalRepo(t)
			r.commit("A")
			r.commit("W1", "A")
			r.commit("W2", "W1")
			r.commit("Z")
			r.commit("Cm", "A")
			tag := func(name, target string, typ plumbing.ObjectType) {
				tag := &object.Tag{Name: "t", Tagger: object.Signature{Name: "t", Email: "t@t"}, Target: r.commits[target], TargetType: typ}
				o := r.st.NewEncodedObject()
				require.NoError(t, tag.Encode(o))
				h, err := r.st.SetEncodedObject(o)
				require.NoError(t, err)
				r.commits[name] = h
			}
			r.commits["blob"] = r.files[r.commits["A"]]["A"]
			tag("tag:W1", "W1", plumbing.CommitObject)
			tag("tag:tag:W1", "tag:W1", plumbing.TagObject)
			tag("tag:Z", "Z", plumbing.CommitObject)
			tag("tag:blob", "blob", plumbing.BlobObject)
			for i, n := range tc.wants {
				r.branch(fmt.Sprintf("want-%d", i), n)
			}

			canonical, got := negotiate(t, r, "multi_ack_detailed", tc.wants, nil, 0, []string{"Cm", "u1"}, false)
			require.Equal(t, canonical, got)
			want := []string{"ACK " + r.commits["Cm"].String() + " common"}
			if tc.ready {
				want = append(want, "ACK 0123456789abcdef0123456789abcdef01234567 ready")
			}
			require.Equal(t, append(want, "NAK"), got)
		})
	}
}

// TestUploadPackV1NegotiationIgnoresCommitGraph records a known difference
// from git. The readiness check orders and bounds its walk by committer
// date. git does the same in a repository without a commit-graph file, but
// with one it can answer differently on a history whose dates run against
// its parent links: here the tip C2 is the oldest commit, and git 2.54
// answers "ready" once the file exists while it does not without it. go-git
// does not consult the commit-graph when negotiating, so its answer is the
// same in both cases. The difference is in which answers say "ready" or
// "continue"; whether it changes the pack the client receives was not
// measured.
func TestUploadPackV1NegotiationIgnoresCommitGraph(t *testing.T) {
	t.Parallel()
	requireReadinessAnswers(t)

	r := newCanonicalRepo(t)
	base := r.when
	at := func(minutes int, name string, parents ...string) {
		r.when = base.Add(time.Duration(minutes) * time.Minute)
		r.commit(name, parents...)
		r.branch(strings.ToLower(name), name)
	}
	at(6, "C0")
	at(4, "C1", "C0")
	at(2, "C2", "C1")
	wants, haves := []string{"C0", "C1", "C2"}, []string{"C0"}

	canonical, withoutGraph := negotiate(t, r, "multi_ack_detailed", wants, nil, 0, haves, false)
	require.Equal(t, canonical, withoutGraph)
	require.NotContains(t, strings.Join(withoutGraph, "\n"), " ready")

	out, err := gitenv.Command("git", "-C", r.dir, "commit-graph", "write", "--reachable").CombinedOutput()
	require.NoError(t, err, string(out))

	canonical, withGraph := negotiate(t, r, "multi_ack_detailed", wants, nil, 0, haves, false)
	require.Equal(t, withoutGraph, withGraph, "go-git must not depend on the commit-graph file")

	// Only checked against the git version this was observed with; older
	// ones are free to agree with go-git.
	requireGitAtLeast(t, 2, 54, "the commit-graph answer this test records")
	require.Contains(t, strings.Join(canonical, "\n"), " ready",
		"git no longer answers ready here with a commit-graph; update this test and the comment on sharedHaves")
}

// shallowServerHistory builds a repository that is itself shallow:
//
//	P - X - W   (main)
//	 \
//	  M         (m)
//	 /
//	Q
//
// with P deleted and X and M listed in its shallow file, so neither has
// parents for the binary.
func shallowServerHistory(t testing.TB) *canonicalRepo {
	t.Helper()
	r := newCanonicalRepo(t)
	p := r.commit("P")
	r.commit("Q")
	r.commit("M", "P", "Q")
	r.commit("X", "P")
	r.commit("W", "X")
	r.branch("main", "W")
	r.branch("m", "M")
	require.NoError(t, r.st.SetShallow(r.hashes([]string{"X", "M"})))
	hex := p.String()
	require.NoError(t, os.Remove(filepath.Join(r.dir, "objects", hex[:2], hex[2:])))
	// Serve from storage that never read P.
	r.st = filesystem.NewStorage(osfs.New(r.dir), cache.NewObjectLRUDefault())
	t.Cleanup(func() { _ = r.st.Close() })
	return r
}

// TestUploadPackV1NegotiationOnShallowServerMatchesCanonical checks that the
// server's own shallow commits count as parentless: M's real parent P is not
// had, so the walk from W stops at X without reaching a common commit, and
// the binary answers neither M nor the unknown have that follows it with
// readiness.
func TestUploadPackV1NegotiationOnShallowServerMatchesCanonical(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"", "multi_ack", "multi_ack_detailed"} {
		for _, haves := range [][]string{{"M"}, {"M", "u1"}} {
			t.Run(mode+"/"+strings.Join(haves, ","), func(t *testing.T) {
				t.Parallel()
				r := shallowServerHistory(t)
				canonical, got := negotiate(t, r, mode, []string{"W"}, nil, 0, haves, false)
				require.Equal(t, canonical, got)
				if mode == "multi_ack_detailed" {
					require.Equal(t, []string{"ACK " + r.commits["M"].String() + " common", "NAK"}, got)
				}
			})
		}
	}
}

// TestUploadPackV2NegotiationOnShallowServerMatchesCanonical is the v2
// counterpart of TestUploadPackV1NegotiationOnShallowServerMatchesCanonical.
func TestUploadPackV2NegotiationOnShallowServerMatchesCanonical(t *testing.T) {
	t.Parallel()
	// Versions before protocol v2 parse the command as a v0 want line.
	requireGitAtLeast(t, 2, 18, "protocol v2")
	r := shallowServerHistory(t)

	req, err := io.ReadAll(v2Request(t, "fetch", nil, []string{
		"want " + r.commits["W"].String(),
		"have " + r.commits["M"].String(),
	}))
	require.NoError(t, err)

	canonical := canonicalUploadPack(t, r, req, "GIT_PROTOCOL=version=2")
	got := serveUploadPackV2Test(t, r.st, io.NopCloser(bytes.NewReader(req)))
	require.Equal(t, string(canonical), got)
	require.NotContains(t, got, "ready")
}

// mustSharedHaves returns newSharedHaves(st, wants, grafts), failing tb on an
// error.
func mustSharedHaves(tb testing.TB, st storage.Storer, wants, grafts []plumbing.Hash) *sharedHaves {
	tb.Helper()
	c, err := newSharedHaves(st, wants, grafts)
	require.NoError(tb, err)
	return c
}

// countingStorer counts the objects read through it.
type countingStorer struct {
	storage.Storer
	reads int
}

func (s *countingStorer) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	s.reads++
	return s.Storer.EncodedObject(t, h)
}

func TestSharedHavesKeepsReadinessForHavesThatCannotChangeIt(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)
	st := &countingStorer{Storer: r.st}
	common := mustSharedHaves(t, st, r.hashes([]string{"C"}), nil)

	_, err := common.receive(r.commits["Y"])
	require.NoError(t, err)
	ready, err := common.knowsEnough(t.Context())
	require.NoError(t, err)
	require.False(t, ready)

	_, err = common.receive(r.commits["Y"])
	require.NoError(t, err)
	_, err = common.receive(r.files[r.commits["A"]]["A"])
	require.NoError(t, err)
	reads := st.reads
	ready, err = common.knowsEnough(t.Context())
	require.NoError(t, err)
	require.False(t, ready)
	require.Equal(t, reads, st.reads, "a repeated have or a blob must not trigger another walk")

	_, err = common.receive(r.commits["B"])
	require.NoError(t, err)
	ready, err = common.knowsEnough(t.Context())
	require.NoError(t, err)
	require.True(t, ready)

	_, err = common.receive(r.commits["B"])
	require.NoError(t, err)
	reads = st.reads
	ready, err = common.knowsEnough(t.Context())
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, reads, st.reads, "a repeated have must not trigger another walk")
}

func TestSharedHavesWalksAgainWithoutReadingCommitsAgain(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)
	st := &countingStorer{Storer: r.st}
	common := mustSharedHaves(t, st, r.hashes([]string{"D"}), nil)

	// A blob sets no cutoff, so the first walk reads all of D's history
	// without reaching a common commit.
	_, err := common.receive(r.files[r.commits["A"]]["A"])
	require.NoError(t, err)
	ready, err := common.knowsEnough(t.Context())
	require.NoError(t, err)
	require.False(t, ready)

	// Each new common commit forces another walk, but neither the have nor
	// the walk reads a commit the first walk already read.
	for _, n := range []string{"Y", "X", "C"} {
		reads := st.reads
		_, err = common.receive(r.commits[n])
		require.NoError(t, err)
		_, err = common.knowsEnough(t.Context())
		require.NoError(t, err)
		require.Equal(t, reads, st.reads, "walk after %s read commits again", n)
	}
	require.True(t, common.enough)
}

func TestSharedHavesStopsWalkingWhenContextIsDone(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)
	common := mustSharedHaves(t, r.st, r.hashes([]string{"D"}), nil)
	_, err := common.receive(r.files[r.commits["A"]]["A"])
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = common.knowsEnough(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

// TestSharedHavesReadsEachHaveOnce checks that a repeated have, common or not,
// is answered without reading it again.
func TestSharedHavesReadsEachHaveOnce(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)
	st := &countingStorer{Storer: r.st}
	common := mustSharedHaves(t, st, r.hashes([]string{"D"}), nil)

	blob := r.files[r.commits["A"]]["A"]
	unknown := plumbing.NewHash(strings.Repeat("1", 40))
	for range 80 {
		had, err := common.receive(blob)
		require.NoError(t, err)
		require.True(t, had)
		had, err = common.receive(unknown)
		require.NoError(t, err)
		require.False(t, had)
	}
	require.Equal(t, 2, st.reads)
	require.Equal(t, blob, common.latest)
}

// TestSharedHavesPeelsWantsOnce checks that wants that peel to no commit are
// not peeled again on every walk.
func TestSharedHavesPeelsWantsOnce(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)
	st := &countingStorer{Storer: r.st}
	common := mustSharedHaves(t, st, []plumbing.Hash{r.files[r.commits["A"]]["A"]}, nil)

	_, err := common.receive(r.commits["C"])
	require.NoError(t, err)
	_, err = common.knowsEnough(t.Context())
	require.NoError(t, err)

	_, err = common.receive(r.commits["X"])
	require.NoError(t, err)
	reads := st.reads
	_, err = common.knowsEnough(t.Context())
	require.NoError(t, err)
	require.Equal(t, reads, st.reads, "the wants were peeled again")
}

// TestSharedHavesIgnoresCommitDatedZero checks that a common commit dated at
// the epoch leaves the cutoff unset, as the binary does: after a have dated at
// the epoch, a later have sets the cutoff again.
func TestSharedHavesIgnoresCommitDatedZero(t *testing.T) {
	t.Parallel()
	r := newCanonicalRepo(t)
	r.when = time.Unix(0, 0).Add(-time.Minute)
	r.commit("A")
	r.when = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	r.commit("B", "A")
	r.commit("C", "B")
	common := mustSharedHaves(t, r.st, r.hashes([]string{"C"}), nil)

	_, err := common.receive(r.commits["A"])
	require.NoError(t, err)
	require.Zero(t, common.cutoff)
	require.False(t, common.cutoffSet)
	_, err = common.receive(r.commits["B"])
	require.NoError(t, err)
	require.Equal(t, r.when.Add(-time.Minute).Unix(), common.cutoff)
	require.True(t, common.cutoffSet)
}

// cancelingStorer cancels a context on its first object read.
type cancelingStorer struct {
	countingStorer
	cancel context.CancelFunc
}

func (s *cancelingStorer) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	s.cancel()
	return s.countingStorer.EncodedObject(t, h)
}

// TestUploadPackStopsReadingHavesWhenContextIsDone checks that the haves of a
// request are no longer looked up once its context is done.
func TestUploadPackStopsReadingHavesWhenContextIsDone(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)
	haves := make([]plumbing.Hash, 0, 100)
	for i := range 100 {
		haves = append(haves, plumbing.NewHash(fmt.Sprintf("%040x", i+1)))
	}
	req := encodeV1Request(t, &packp.UploadRequest{Wants: r.hashes([]string{"D"})}, haves...)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	st := &cancelingStorer{countingStorer: countingStorer{Storer: r.st}, cancel: cancel}
	err := UploadPack(ctx, st, io.NopCloser(bytes.NewReader(req)), ioutil.WriteNopCloser(io.Discard),
		&UploadPackRequest{GitProtocol: "version=1", StatelessRPC: true})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, st.reads, "haves were looked up after the context was done")
}

// blobRefusingStorer fails to read any blob, as reading one in full is what
// a have naming a large blob must not cost.
type blobRefusingStorer struct {
	*memory.Storage
}

func (s blobRefusingStorer) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	obj, err := s.Storage.EncodedObject(t, h)
	if err == nil && obj.Type() == plumbing.BlobObject {
		return nil, errors.New("blob read in full")
	}
	return obj, err
}

func TestSharedHavesLooksUpTheTypeOfABlobHave(t *testing.T) {
	t.Parallel()
	st := memory.NewStorage()
	blob := st.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)
	w, err := blob.Writer()
	require.NoError(t, err)
	_, err = w.Write([]byte("content"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	h, err := st.SetEncodedObject(blob)
	require.NoError(t, err)

	common := mustSharedHaves(t, blobRefusingStorer{st}, nil, nil)
	had, err := common.receive(h)
	require.NoError(t, err)
	assert.True(t, had)
}

// A have that is already implied, as an earlier have's parent, can still
// bring new parents, and so change readiness without moving the cutoff. The
// answer given before must not be reused.
func TestSharedHavesWalksAgainForNewParentsOfAKnownHave(t *testing.T) {
	t.Parallel()
	st := memory.NewStorage()
	root := benchCommit(t, st, 1)
	a := benchCommit(t, st, 2, root)
	want := benchCommit(t, st, 3, a)
	// x is newer than c, its child, so adding x does not move the cutoff.
	x := benchCommit(t, st, 20, a)
	c := benchCommit(t, st, 10, x)

	common := mustSharedHaves(t, st, []plumbing.Hash{want}, nil)
	had, err := common.receive(c)
	require.NoError(t, err)
	require.True(t, had)
	ready, err := common.knowsEnough(context.Background())
	require.NoError(t, err)
	require.False(t, ready, "want does not reach c or x")

	had, err = common.receive(x)
	require.NoError(t, err)
	require.True(t, had)
	ready, err = common.knowsEnough(context.Background())
	require.NoError(t, err)
	assert.True(t, ready, "x's parent a is the want's parent")
}

// A parent the server lacks still counts as had when the client has it, as
// the parent of a common commit.
func TestSharedHavesCountsAMissingParentTheClientHas(t *testing.T) {
	t.Parallel()
	st := memory.NewStorage()
	missing := plumbing.NewHash("1111111111111111111111111111111111111111")
	want := benchCommit(t, st, 3, missing)
	c := benchCommit(t, st, 2, missing)

	common := mustSharedHaves(t, st, []plumbing.Hash{want}, nil)
	had, err := common.receive(c)
	require.NoError(t, err)
	require.True(t, had)
	ready, err := common.knowsEnough(context.Background())
	require.NoError(t, err)
	assert.True(t, ready)
}

// unreadableStorer fails to read the object bad in full, as a corrupt or
// unreachable object would, while still telling its type.
type unreadableStorer struct {
	*memory.Storage
	bad plumbing.Hash
}

var errUnreadable = errors.New("object cannot be read")

func (s unreadableStorer) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	if h == s.bad {
		return nil, errUnreadable
	}
	return s.Storage.EncodedObject(t, h)
}

// tagObject stores an annotated tag of target, of type typ, and returns its
// hash.
func tagObject(t *testing.T, st *memory.Storage, target plumbing.Hash, typ plumbing.ObjectType) plumbing.Hash {
	t.Helper()
	tag := &object.Tag{Name: "t", Tagger: object.Signature{Name: "t", Email: "t@t"}, Target: target, TargetType: typ}
	o := st.NewEncodedObject()
	require.NoError(t, tag.Encode(o))
	h, err := st.SetEncodedObject(o)
	require.NoError(t, err)
	return h
}

// TestSharedHavesWantsThatDoNotPeelToACommit checks which wants knowsEnough
// leaves out, as the binary does: one that peels to an object that is not a
// commit, or to a tag whose target is missing. A want that cannot be read is
// an error rather than left out.
func TestSharedHavesWantsThatDoNotPeelToACommit(t *testing.T) {
	t.Parallel()
	st := memory.NewStorage()
	root := benchCommit(t, st, 1)
	want := benchCommit(t, st, 2, root)
	other := benchCommit(t, st, 3)
	blob := st.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)
	blobHash, err := st.SetEncodedObject(blob)
	require.NoError(t, err)
	missing := plumbing.NewHash("1111111111111111111111111111111111111111")
	otherTag := tagObject(t, st, other, plumbing.CommitObject)

	for _, tc := range []struct {
		name  string
		wants []plumbing.Hash
		bad   plumbing.Hash
		ready bool
		err   error
	}{
		{name: "commit", wants: []plumbing.Hash{want}, ready: true},
		{name: "unrelated commit", wants: []plumbing.Hash{want, other}},
		{name: "tag of an unrelated commit", wants: []plumbing.Hash{want, otherTag}},
		{name: "blob", wants: []plumbing.Hash{want, blobHash}, ready: true},
		{name: "tag of a blob", wants: []plumbing.Hash{want, tagObject(t, st, blobHash, plumbing.BlobObject)}, ready: true},
		{name: "tag of a missing object", wants: []plumbing.Hash{want, tagObject(t, st, missing, plumbing.CommitObject)}, ready: true},
		{name: "missing", wants: []plumbing.Hash{want, missing}, err: plumbing.ErrObjectNotFound},
		{name: "unreadable commit", wants: []plumbing.Hash{want, other}, bad: other, err: errUnreadable},
		{name: "unreadable tag", wants: []plumbing.Hash{want, otherTag}, bad: otherTag, err: errUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			common := mustSharedHaves(t, unreadableStorer{Storage: st, bad: tc.bad}, tc.wants, nil)
			had, err := common.receive(root)
			require.NoError(t, err)
			require.True(t, had)
			ready, err := common.knowsEnough(t.Context())
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				require.False(t, ready)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.ready, ready)
		})
	}
}

func TestUploadPackV2StopsReadingHavesWhenContextIsDone(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)
	args := make([]string, 0, 101)
	args = append(args, "want "+r.commits["D"].String())
	for i := range 100 {
		args = append(args, fmt.Sprintf("have %040x", i+1))
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	st := &cancelingStorer{countingStorer: countingStorer{Storer: r.st}, cancel: cancel}
	var out bytes.Buffer
	err := UploadPack(ctx, st, v2Request(t, "fetch", nil, args), ioutil.WriteNopCloser(&out),
		&UploadPackRequest{GitProtocol: "version=2", StatelessRPC: true})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, st.reads, "haves were looked up after the context was done")
}

// TestUploadPackV1NegotiationAfterAHaveDatedAtTheEpochMatchesCanonical checks
// that a have dated at the epoch leaves the cutoff unset, so that the "ready"
// the binary sends depends on the order of the haves: it is withheld when
// the epoch-dated c0 comes first, since c9 then sets the cutoff again, and
// when c9 is repeated after it.
func TestUploadPackV1NegotiationAfterAHaveDatedAtTheEpochMatchesCanonical(t *testing.T) {
	t.Parallel()
	requireReadinessAnswers(t)

	for _, haves := range [][]string{
		{"c9", "c0", "u1"},
		{"c9", "c0", "c9", "u1"},
		{"c0", "c9", "u1"},
		{"c0", "u1"},
	} {
		t.Run(strings.Join(haves, ","), func(t *testing.T) {
			t.Parallel()
			r := newCanonicalRepo(t)
			at := func(seconds int64, name string, parents ...string) {
				r.when = time.Unix(seconds, 0).UTC().Add(-time.Minute)
				r.commit(name, parents...)
			}
			at(0, "c0")
			at(7, "c1", "c0")
			at(15, "c2", "c1")
			at(23, "c3", "c2")
			at(30, "c4", "c2")
			at(46, "c6", "c3")
			at(53, "c7", "c4")
			at(61, "c8", "c7", "c0")
			at(69, "c9", "c8")
			r.branch("c6", "c6")

			canonical, got := negotiate(t, r, "multi_ack_detailed", []string{"c6"}, nil, 0, haves, false)
			require.Equal(t, canonical, got)
		})
	}
}

// TestSharedHavesNeedsSomethingSharedEvenForWantsThatAskForNoHistory checks
// that a want which is not a commit, with no have the server shares, does not
// make the server ready.
func TestSharedHavesNeedsSomethingSharedEvenForWantsThatAskForNoHistory(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)
	blob := r.files[r.commits["A"]]["A"]
	unknown := plumbing.NewHash(strings.Repeat("1", 40))
	common := mustSharedHaves(t, r.st, []plumbing.Hash{blob}, nil)

	_, err := common.receive(unknown)
	require.NoError(t, err)
	ready, err := common.knowsEnough(t.Context())
	require.NoError(t, err)
	require.False(t, ready)

	_, err = common.receive(r.commits["C"])
	require.NoError(t, err)
	ready, err = common.knowsEnough(t.Context())
	require.NoError(t, err)
	require.True(t, ready)
}
