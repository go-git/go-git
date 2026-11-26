package transport

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage/memory"
)

// BenchmarkNegotiationLargeHistory answers the rounds of a multi_ack_detailed
// negotiation between a server with a long history and a client whose own
// long history shares only the root with it. The client sends commits from
// its history, newest first and each followed by one the server lacks, 32
// haves per round, so no round can end the negotiation early.
func BenchmarkNegotiationLargeHistory(b *testing.B) {
	for _, n := range []int{10000, 40000} {
		b.Run(fmt.Sprintf("commits=%d", n), func(b *testing.B) {
			st := memory.NewStorage()
			root := benchCommit(b, st, 1)
			var wants []plumbing.Hash
			var clientCommits []plumbing.Hash
			tip, clientTip := root, root
			for i := range n {
				tip = benchCommit(b, st, int64(2*i+2), tip)
				clientTip = benchCommit(b, st, int64(2*i+3), clientTip)
				clientCommits = append(clientCommits, clientTip)
				if i%(n/8) == n/8-1 {
					wants = append(wants, tip)
				}
			}
			unknown := plumbing.NewHash("1111111111111111111111111111111111111111")
			var haves []plumbing.Hash
			for i := len(clientCommits) - 1; i >= 0; i -= n / 250 {
				haves = append(haves, clientCommits[i], unknown)
			}

			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				c := mustSharedHaves(b, st, wants, nil)
				for round := haves; len(round) > 0; {
					k := min(32, len(round))
					if _, err := acknowledgeHaves(ctx, c, ackMultiDetailed, round[:k], false); err != nil {
						b.Fatal(err)
					}
					round = round[k:]
				}
			}
		})
	}
}
