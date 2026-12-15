package transport

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// historyCase is a random commit graph with a v0/v1 request over it.
type historyCase struct {
	parents [][]int
	dates   []int64
	wants   []string
	haves   []string
	mode    string
	done    bool
}

func (c historyCase) String() string {
	var b strings.Builder
	for i := range c.parents {
		fmt.Fprintf(&b, "c%d@%d<-%v ", i, c.dates[i], c.parents[i])
	}
	return fmt.Sprintf("%s mode=%q done=%v wants=%v haves=%v", b.String(), c.mode, c.done, c.wants, c.haves)
}

func randomHistoryCase(rng *rand.Rand) historyCase {
	n := 2 + rng.IntN(22)
	c := historyCase{parents: make([][]int, n), dates: make([]int64, n)}

	span := []int64{2, 4, 10, 100}[rng.IntN(4)]
	skew := rng.IntN(4) // 0 ordered, 1 equal, 2 random, 3 mostly ordered
	origin := int64(1_000_000)
	if rng.IntN(10) == 0 {
		origin = 0
	}
	for i := range n {
		switch skew {
		case 0:
			c.dates[i] = origin + int64(i)*span/int64(n)
		case 1:
			c.dates[i] = origin
		case 2:
			c.dates[i] = origin + rng.Int64N(span)
		default:
			c.dates[i] = origin + int64(i)*span/int64(n)
			if rng.IntN(3) == 0 {
				c.dates[i] = origin + rng.Int64N(span)
			}
		}
		if i == 0 || rng.IntN(12) == 0 {
			continue
		}
		pick := func() int {
			if rng.IntN(2) == 0 {
				return max(i-1-rng.IntN(3), 0)
			}
			return rng.IntN(i)
		}
		first := pick()
		c.parents[i] = []int{first}
		if rng.IntN(4) == 0 {
			if second := pick(); second != first {
				c.parents[i] = append(c.parents[i], second)
			}
		}
	}

	// Wants and haves lean on the graph so that the wants have ancestors to
	// reach and the haves sit among them. relatives picks a commit near
	// anchor: itself, an ancestor, a descendant or a random one.
	ancestorOf := func(x int) int {
		for range rng.IntN(4) {
			if len(c.parents[x]) == 0 {
				break
			}
			x = c.parents[x][rng.IntN(len(c.parents[x]))]
		}
		return x
	}
	descendantOf := func(x int) int {
		var children []int
		for i := x + 1; i < n; i++ {
			if slices.Contains(c.parents[i], x) {
				children = append(children, i)
			}
		}
		if len(children) == 0 {
			return x
		}
		return children[rng.IntN(len(children))]
	}
	relative := func(anchor int) int {
		switch rng.IntN(4) {
		case 0:
			return ancestorOf(anchor)
		case 1:
			return descendantOf(anchor)
		case 2:
			return ancestorOf(descendantOf(anchor))
		}
		return rng.IntN(n)
	}

	nWants := 1 + rng.IntN(5)
	anchor := rng.IntN(n)
	for tries := 0; len(c.wants) < nWants && tries < 20; tries++ {
		anchor = relative(anchor)
		target := fmt.Sprintf("c%d", anchor)
		switch k := rng.IntN(24); {
		case k < 1:
			target = "blob:" + target
		case k < 3:
			target = "tag:" + target
		case k < 4:
			target = "tag:tag:" + target
		case k < 5:
			target = "tag:blob:" + target
		}
		if !slices.Contains(c.wants, target) {
			c.wants = append(c.wants, target)
		}
	}
	haveAt := rng.IntN(n)
	for range 1 + rng.IntN(7) {
		haveAt = relative(haveAt)
		switch rng.IntN(14) {
		case 10:
			c.haves = append(c.haves, fmt.Sprintf("tag:c%d", haveAt))
		case 11:
			c.haves = append(c.haves, fmt.Sprintf("blob:c%d", haveAt))
		default:
			c.haves = append(c.haves, fmt.Sprintf("c%d", haveAt))
		}
		for rng.IntN(3) > 0 {
			c.haves = append(c.haves, "u"+strconv.Itoa(1+rng.IntN(2)))
		}
	}

	c.mode = []string{"", "multi_ack", "multi_ack_detailed", "multi_ack_detailed"}[rng.IntN(4)]
	c.done = rng.IntN(5) == 0
	return c
}

// build writes the history into a new repository and returns the names of
// the wants and haves as negotiate takes them.
func (c historyCase) build(t testing.TB) (r *canonicalRepo, wants, haves []string) {
	r = newCanonicalRepo(t)
	for i := range c.parents {
		parents := make([]string, 0, len(c.parents[i]))
		for _, p := range c.parents[i] {
			parents = append(parents, fmt.Sprintf("c%d", p))
		}
		r.when = time.Unix(c.dates[i], 0).UTC().Add(-time.Minute)
		r.commit(fmt.Sprintf("c%d", i), parents...)
	}
	tag := func(name string, target plumbing.Hash, typ plumbing.ObjectType) {
		tag := &object.Tag{Name: "t", Tagger: object.Signature{Name: "t", Email: "t@t"}, Target: target, TargetType: typ}
		o := r.st.NewEncodedObject()
		require.NoError(t, tag.Encode(o))
		h, err := r.st.SetEncodedObject(o)
		require.NoError(t, err)
		r.commits[name] = h
	}
	for _, h := range c.haves {
		if strings.HasPrefix(h, "tag:") {
			tag(h, r.commits[h[len("tag:"):]], plumbing.CommitObject)
		}
	}
	for i, w := range c.wants {
		name := w
		switch {
		case strings.HasPrefix(w, "blob:"):
			name = fmt.Sprintf("want-%d", i)
			r.commits[name] = r.files[r.commits[w[len("blob:"):]]][w[len("blob:"):]]
		case strings.HasPrefix(w, "tag:blob:"):
			name = fmt.Sprintf("want-%d", i)
			base := w[len("tag:blob:"):]
			tag(name, r.files[r.commits[base]][base], plumbing.BlobObject)
		case strings.HasPrefix(w, "tag:tag:"):
			name = fmt.Sprintf("want-%d", i)
			tag(name+"-inner", r.commits[w[len("tag:tag:"):]], plumbing.CommitObject)
			tag(name, r.commits[name+"-inner"], plumbing.TagObject)
		case strings.HasPrefix(w, "tag:"):
			name = fmt.Sprintf("want-%d", i)
			tag(name, r.commits[w[len("tag:"):]], plumbing.CommitObject)
		}
		wants = append(wants, name)
		r.branch(fmt.Sprintf("want-%d", i), name)
	}
	return r, wants, c.haves
}

// requestHash returns the hash that negotiate sends for name.
func (c historyCase) requestHash(r *canonicalRepo, name string) plumbing.Hash {
	switch {
	case name == "u1":
		return plumbing.NewHash("0123456789abcdef0123456789abcdef01234567")
	case name == "u2":
		return plumbing.NewHash("1123456789abcdef0123456789abcdef01234567")
	case strings.HasPrefix(name, "blob:"):
		commit := strings.TrimPrefix(name, "blob:")
		return r.files[r.commits[commit]][commit]
	}
	return r.commits[name]
}

// acknowledgments returns a v2 fetch response up to its packfile section.
func acknowledgments(response string) string {
	before, _, _ := strings.Cut(response, "packfile")
	return before
}

// TestUploadPackNegotiationOnRandomHistoriesMatchesCanonical compares go-git
// with git upload-pack on random histories, wants and haves: the ACK and NAK
// lines of a v0/v1 request in each acknowledgment mode, and the
// acknowledgments section of a v2 fetch. Histories are linear or merging,
// with commit dates in order, equal, or running against the parents, and
// wants that are tags or not commits.
//
// READINESS_FUZZ_HISTORIES sets how many histories to try, and
// READINESS_FUZZ_SEED the seed of the generator.
func TestUploadPackNegotiationOnRandomHistoriesMatchesCanonical(t *testing.T) {
	t.Parallel()
	requireReadinessAnswers(t)
	requireGitAtLeast(t, 2, 18, "protocol v2")

	total, seed := 150, uint64(1)
	if s := os.Getenv("READINESS_FUZZ_HISTORIES"); s != "" {
		v, err := strconv.Atoi(s)
		require.NoError(t, err)
		total = v
	}
	if s := os.Getenv("READINESS_FUZZ_SEED"); s != "" {
		v, err := strconv.ParseUint(s, 10, 64)
		require.NoError(t, err)
		seed = v
	}

	const batch = 25
	workers := min(runtime.GOMAXPROCS(0), max(total/batch, 1))
	for w := range workers {
		t.Run(fmt.Sprintf("worker-%d", w), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, uint64(w)))
			for done := 0; done < total/workers; done += batch {
				t.Run(fmt.Sprintf("from-%d", done), func(t *testing.T) {
					for range min(batch, total/workers-done) {
						c := randomHistoryCase(rng)
						r, wants, haves := c.build(t)

						canonical, got := negotiate(t, r, c.mode, wants, nil, 0, haves, c.done)
						if !slices.Equal(canonical, got) {
							t.Errorf("v0/v1: %s\n git: %q\n got: %q", c, canonical, got)
						}

						var args []string
						for _, name := range wants {
							args = append(args, "want "+c.requestHash(r, name).String())
						}
						for _, name := range haves {
							args = append(args, "have "+c.requestHash(r, name).String())
						}
						req, err := io.ReadAll(v2Request(t, "fetch", nil, args))
						require.NoError(t, err)
						canonicalV2 := acknowledgments(string(canonicalUploadPack(t, r, req, "GIT_PROTOCOL=version=2")))
						gotV2 := acknowledgments(serveUploadPackV2Test(t, r.st, io.NopCloser(bytes.NewReader(req))))
						if canonicalV2 != gotV2 {
							t.Errorf("v2: %s\n git: %q\n got: %q", c, canonicalV2, gotV2)
						}
					}
				})
			}
		})
	}
}
