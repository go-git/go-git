package sync

import (
	"bytes"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetAndPutByteSlice(t *testing.T) {
	t.Parallel()
	slice := GetByteSlice()
	require.NotNil(t, slice)

	wantLen := 32 * 1024
	assert.Len(t, *slice, wantLen)

	PutByteSlice(slice)
}

func TestGetAndPutBytesBuffer(t *testing.T) {
	t.Parallel()

	PutBytesBuffer(nil)

	buf := GetBytesBuffer()
	require.NotNil(t, buf)
	assert.Zero(t, buf.Len())

	buf.WriteString("payload")
	PutBytesBuffer(buf)

	next := GetBytesBuffer()
	require.NotNil(t, next)
	assert.Zero(t, next.Len())
	PutBytesBuffer(next)
}

// drainBytesBufferPool empties bytesBuffer until it only produces fresh
// buffers, returning the count of reused buffers, their total capacity, and
// the largest capacity seen.
func drainBytesBufferPool() (used, totalCap, maxCap int) {
	for fresh := 0; fresh < 64; {
		buf := GetBytesBuffer()
		if buf.Cap() == 0 {
			fresh++
			continue
		}
		fresh = 0
		used++
		totalCap += buf.Cap()
		maxCap = max(maxCap, buf.Cap())
	}
	return used, totalCap, maxCap
}

func TestPutBytesBufferCapsRetainedCapacity(t *testing.T) { //nolint:paralleltest // mutates GOMAXPROCS, GC and package-level pool
	prevProcs := runtime.GOMAXPROCS(1)
	prevGC := debug.SetGCPercent(-1)
	t.Cleanup(func() {
		drainBytesBufferPool()
		debug.SetGCPercent(prevGC)
		runtime.GOMAXPROCS(prevProcs)
	})

	cases := []struct {
		name         string
		bufCap       int
		wantRetained bool
	}{
		{name: "below cap", bufCap: maxBytesBufferCap - 1, wantRetained: true},
		{name: "at cap", bufCap: maxBytesBufferCap, wantRetained: true},
		{name: "above cap", bufCap: maxBytesBufferCap + 1, wantRetained: false},
		{name: "large", bufCap: 1 << 20, wantRetained: false},
	}

	for _, tc := range cases { //nolint:paralleltest // subtests share mutated GOMAXPROCS, GC and package-level pool
		t.Run(tc.name, func(t *testing.T) {
			drainBytesBufferPool()

			// Under -race, sync.Pool.Put randomly drops 1/4 of items; putting
			// 32 copies makes retaining at least one deterministic.
			for range 32 {
				PutBytesBuffer(bytes.NewBuffer(make([]byte, 0, tc.bufCap)))
			}

			used, _, maxCap := drainBytesBufferPool()
			if tc.wantRetained {
				assert.Positive(t, used)
				assert.Equal(t, tc.bufCap, maxCap)
			} else {
				assert.Zero(t, used)
				assert.Zero(t, maxCap)
			}
		})
	}
}

func BenchmarkBytesBufferPool(b *testing.B) {
	b.Run("small_only", func(b *testing.B) {
		payload := make([]byte, 4<<10)
		drainBytesBufferPool()
		b.ReportAllocs()
		for b.Loop() {
			buf := GetBytesBuffer()
			buf.Write(payload)
			PutBytesBuffer(buf)
		}
		_, poolCap, _ := drainBytesBufferPool()
		b.ReportMetric(float64(poolCap), "pool-retained-B")
	})

	b.Run("large_and_small", func(b *testing.B) {
		const (
			smallCount = 64
			smallSize  = 1 << 10
			largeSize  = 1 << 20
		)
		smallPayload := make([]byte, smallSize)
		largePayload := make([]byte, largeSize)
		var bufs [smallCount + 1]*bytes.Buffer

		drainBytesBufferPool()
		var totalSmallCap int64
		iter := 0
		b.ReportAllocs()
		for b.Loop() {
			largeIdx := iter % len(bufs)
			iter++
			for i := range bufs {
				buf := GetBytesBuffer()
				if i == largeIdx {
					buf.Write(largePayload)
				} else {
					buf.Write(smallPayload)
					totalSmallCap += int64(buf.Cap())
				}
				bufs[i] = buf
			}
			for _, buf := range bufs {
				PutBytesBuffer(buf)
			}
		}
		_, poolCap, maxCap := drainBytesBufferPool()
		b.ReportMetric(float64(totalSmallCap)/float64(b.N), "small-buf-cap-B/op")
		b.ReportMetric(float64(poolCap), "pool-retained-B")
		b.ReportMetric(float64(maxCap), "pool-max-buf-B")
	})
}
