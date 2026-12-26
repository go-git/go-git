package packfile

import (
	"bufio"
	"io"
)

// scannerReader has the following characteristics:
//   - Provides an io.SeekReader impl for bufio.Reader, when the underlying
//     reader supports it.
//   - Keeps track of the current read position, for when the underlying reader
//     isn't an io.SeekReader, but we still want to know the current offset.
//   - Writes to the hash writer every byte that is consumed from rbuf, in
//     stream order. A nil hash writer disables this, and the buffering that
//     supports it.
//
// Bytes are captured as they enter rbuf, not as they leave it. That lets
// callers read from rbuf directly, which zlib needs to take the fast
// *bufio.Reader decode path. A byte that has entered rbuf is written to the
// hash writer only once it has been consumed, which is when the logical
// position (filled minus rbuf.Buffered) has moved past it. commit performs
// that write. It runs before every refill of rbuf and on Flush, so the hash
// writer always sees exactly the consumed bytes at object boundaries.
//
// scannerReader is not thread-safe.
type scannerReader struct {
	reader io.Reader
	crc    io.Writer
	rbuf   *bufio.Reader
	offset int64
	seeker io.Seeker

	src       teeSource
	base      int64
	filled    int64
	committed int64
	// pending[head:] holds bytes that entered rbuf but are not hashed yet.
	pending []byte
	head    int
}

// teeSource sits between rbuf and the underlying reader. It records every
// byte handed to rbuf so commit can hash it once it has been consumed.
type teeSource struct {
	sr *scannerReader
}

func (t *teeSource) Read(p []byte) (int, error) {
	sr := t.sr
	if err := sr.commit(); err != nil {
		return 0, err
	}
	// Every byte before head is hashed. A refill usually follows a fully
	// consumed buffer, so the slide below moves few or no bytes.
	if sr.head > 0 {
		n := copy(sr.pending, sr.pending[sr.head:])
		sr.pending = sr.pending[:n]
		sr.head = 0
	}
	n, err := sr.reader.Read(p)
	sr.filled += int64(n)
	if n > 0 && sr.crc != nil {
		sr.pending = append(sr.pending, p[:n]...)
	}
	return n, err
}

func newScannerReader(r io.Reader, h io.Writer, rbuf *bufio.Reader) *scannerReader {
	if rbuf == nil {
		rbuf = bufio.NewReader(nil)
	}

	sr := &scannerReader{
		rbuf: rbuf,
		crc:  h,
	}
	sr.src.sr = sr
	sr.Reset(r)

	return sr
}

func (r *scannerReader) resetTracking() {
	r.base = r.offset
	r.filled = 0
	r.committed = 0
	r.pending = r.pending[:0]
	r.head = 0
	r.rbuf.Reset(&r.src)
}

func (r *scannerReader) Reset(reader io.Reader) {
	r.reader = reader
	r.offset = 0

	seeker, ok := r.reader.(io.ReadSeeker)
	r.seeker = seeker

	if ok {
		r.offset, _ = seeker.Seek(0, io.SeekStart)
	}
	r.resetTracking()
}

// commit writes the consumed but not yet hashed bytes to the hash writer and
// brings offset up to date with reads that bypassed scannerReader.
func (r *scannerReader) commit() error {
	consumed := r.filled - int64(r.rbuf.Buffered())
	r.offset = r.base + consumed
	k := consumed - r.committed
	if k <= 0 {
		return nil
	}
	if r.crc == nil {
		// Nothing is recorded without a hash writer.
		r.committed = consumed
		return nil
	}
	_, err := r.crc.Write(r.pending[r.head : r.head+int(k)])
	r.head += int(k)
	r.committed = consumed
	return err
}

func (r *scannerReader) Read(p []byte) (n int, err error) {
	n, err = r.rbuf.Read(p)
	r.offset += int64(n)
	return n, err
}

func (r *scannerReader) ReadByte() (b byte, err error) {
	b, err = r.rbuf.ReadByte()
	if err == nil {
		r.offset++
	}
	return b, err
}

// Flush hashes every byte consumed so far.
func (r *scannerReader) Flush() error {
	return r.commit()
}

// Seek seeks to a location. If the underlying reader is not an io.ReadSeeker,
// then only whence=io.SeekCurrent is supported, any other operation fails.
func (r *scannerReader) Seek(offset int64, whence int) (int64, error) {
	if err := r.commit(); err != nil {
		return -1, err
	}

	if r.seeker == nil {
		if whence != io.SeekCurrent || offset != 0 {
			return -1, ErrSeekNotSupported
		}
	}

	if whence == io.SeekCurrent && offset == 0 {
		return r.offset, nil
	}

	// When checksum tracking is disabled and the target offset is already
	// within the unread portion of rbuf, advance inside the buffer to avoid
	// discarding buffered bytes and issuing another Seek+Read.
	// Requiring r.filled > 0 ensures a resetTracking() after a failed Seek
	// never matches this path and bypasses the underlying Seeker.
	if r.crc == nil && whence == io.SeekStart && r.filled > 0 && offset >= r.offset && offset <= r.base+r.filled {
		if delta := int(offset - r.offset); delta > 0 {
			if _, err := r.rbuf.Discard(delta); err != nil {
				return -1, err
			}
			r.offset = offset
			r.committed = r.filled - int64(r.rbuf.Buffered())
		}
		return r.offset, nil
	}

	var err error
	r.offset, err = r.seeker.Seek(offset, whence)
	r.resetTracking()

	return r.offset, err
}
