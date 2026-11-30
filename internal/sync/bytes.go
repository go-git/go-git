package sync

import (
	"bytes"
	"sync"
)

// maxBytesBufferCap is the largest buffer capacity kept in the bytesBuffer
// pool, matching the 64 KiB cap used by the Go standard library (see
// https://go.dev/issue/23199).
const maxBytesBufferCap = 64 << 10

var (
	size = 32 * 1024

	byteSlice = sync.Pool{
		New: func() any {
			b := make([]byte, size)
			return &b
		},
	}
	bytesBuffer = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(nil)
		},
	}
)

// GetByteSlice returns a *[]byte that is managed by a sync.Pool.
// The initial slice length will be 32768 (32kb).
//
// After use, the *[]byte should be put back into the sync.Pool
// by calling PutByteSlice.
func GetByteSlice() *[]byte {
	buf := byteSlice.Get().(*[]byte)
	b := *buf
	if len(b) < size {
		b = b[:cap(b)]
	}

	clear(b)
	return &b
}

// PutByteSlice puts buf back into its sync.Pool.
func PutByteSlice(buf *[]byte) {
	if buf == nil {
		return
	}

	byteSlice.Put(buf)
}

// GetBytesBuffer returns a *bytes.Buffer that is managed by a sync.Pool.
// Returns a buffer that is reset and ready for use.
//
// After use, the *bytes.Buffer should be put back into the sync.Pool
// by calling PutBytesBuffer.
func GetBytesBuffer() *bytes.Buffer {
	buf := bytesBuffer.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

// PutBytesBuffer puts buf back into its sync.Pool. Buffers whose capacity
// exceeds maxBytesBufferCap are discarded so occasional large objects do not
// retain oversized backing arrays in the pool.
func PutBytesBuffer(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > maxBytesBufferCap {
		return
	}
	buf.Reset()
	bytesBuffer.Put(buf)
}
