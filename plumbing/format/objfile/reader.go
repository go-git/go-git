package objfile

import (
	"bufio"
	"errors"
	"io"
	"strconv"

	"github.com/go-git/go-git/v6/internal/sync"
	"github.com/go-git/go-git/v6/plumbing"
	format "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/packfile"
)

// Errors returned by the objfile package.
var (
	ErrClosed        = errors.New("objfile: already closed")
	ErrHeader        = errors.New("objfile: invalid header")
	ErrHeaderTooLong = errors.New("objfile: header exceeds maximum length")
	ErrHeaderNotRead = errors.New("objfile: Header must be called before Read")
	ErrNegativeSize  = errors.New("objfile: negative object size")
	// ErrTrailingData is returned by Reader.Read when data follows the zlib
	// stream of a loose object. Detecting it relies on the zlib reader
	// stopping at the end of its stream, as the standard library does.
	ErrTrailingData = errors.New("objfile: data after end of zlib stream")
)

// maxHeaderLen mirrors canonical Git's MAX_HEADER_LEN [1]. The type,
// delimiter, size, and trailing NUL of a loose-object header must fit
// within this many inflated bytes.
//
// [1]: https://github.com/git/git/blob/v2.54.0/object-file.c#L34
const maxHeaderLen = 32

// Reader reads and decodes compressed objfile data from a provided io.Reader.
// Reader implements io.ReadCloser. Close should be called when finished with
// the Reader. Close will not close the underlying io.Reader. Reader may read
// past the end of the object from the underlying io.Reader.
type Reader struct {
	multi        io.Reader
	src          *bufio.Reader // buffers the underlying io.Reader for zlib and checkEnd
	zlib         *sync.ZLibReader
	hasher       plumbing.Hasher
	objectFormat format.ObjectFormat
	pending      int64 // number of unread bytes of the declared size
	readErr      error // returned by every Read after the stream ends or fails
	closed       bool

	// The result of the first Header call, returned by every later call.
	headerRead bool
	typ        plumbing.ObjectType
	size       int64
	headerErr  error
}

// NewReader returns a new Reader reading from r and hashing objects with the
// given object format.
func NewReader(r io.Reader, objectFormat format.ObjectFormat) (*Reader, error) {
	if r == nil {
		return nil, packfile.ErrZLib.AddDetails("source reader is nil")
	}

	// A zlib reader given an io.ByteReader reads no further than the end of
	// the zlib stream, which lets checkEnd find data that follows it.
	src := sync.GetBufioReader(r)
	zlib, err := sync.GetZlibReader(src)
	if err != nil {
		sync.PutZlibReader(zlib)
		sync.PutBufioReader(src)
		return nil, packfile.ErrZLib.AddDetails("%s", err.Error())
	}

	return &Reader{
		src:          src,
		zlib:         zlib,
		objectFormat: objectFormat,
	}, nil
}

// Header reads the type and the size of object, and prepares the reader for read.
// Like canonical Git, it accepts only a size written as plain decimal digits,
// and returns ErrHeader for a sign, a leading zero or any other byte. It
// returns ErrClosed if the Reader has been closed.
//
// Header reads the header only once. Later calls return the result of the
// first call, so a header-like sequence in the object data cannot replace
// the declared size.
func (r *Reader) Header() (t plumbing.ObjectType, size int64, err error) {
	if r.closed {
		return t, size, ErrClosed
	}
	if !r.headerRead {
		r.headerRead = true
		r.typ, r.size, r.headerErr = r.readHeader()
		if r.headerErr == nil {
			r.prepareForRead(r.typ, r.size)
		}
	}
	return r.typ, r.size, r.headerErr
}

func (r *Reader) readHeader() (t plumbing.ObjectType, size int64, err error) {
	budget := maxHeaderLen

	var raw []byte
	raw, budget, err = r.readUntil(' ', budget)
	if err != nil {
		return t, size, err
	}

	t, err = plumbing.ParseObjectType(string(raw))
	if err != nil {
		return t, size, err
	}

	raw, _, err = r.readUntil(0, budget)
	if err != nil {
		return t, size, err
	}

	if len(raw) == 0 || (raw[0] == '0' && len(raw) > 1) {
		return t, 0, ErrHeader
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return t, 0, ErrHeader
		}
	}
	size, err = strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return t, 0, ErrHeader
	}
	return t, size, nil
}

// readUntil reads one inflated byte at a time from r.zlib until it encounters
// delim, the budget is exhausted, or an error. budget caps the total number
// of bytes consumed from r.zlib, including delim; it mirrors canonical Git's
// MAX_HEADER_LEN bound applied across the full loose-object header.
func (r *Reader) readUntil(delim byte, budget int) ([]byte, int, error) {
	var buf [1]byte
	value := make([]byte, 0, 16)
	for {
		if budget <= 0 {
			return nil, 0, ErrHeaderTooLong
		}
		if n, err := r.zlib.Read(buf[:]); err != nil && (err != io.EOF || n == 0) {
			if err == io.EOF {
				return nil, 0, ErrHeader
			}
			return nil, 0, err
		}
		budget--

		if buf[0] == delim {
			return value, budget, nil
		}

		value = append(value, buf[0])
	}
}

func (r *Reader) prepareForRead(t plumbing.ObjectType, size int64) {
	r.hasher = plumbing.NewHasher(r.objectFormat, t, size)
	r.multi = io.TeeReader(r.zlib, r.hasher)
	r.pending = size
}

// Read reads up to len(p) bytes of the object data into p. It never returns
// more bytes than the size declared in the header, and returns
// io.ErrUnexpectedEOF if the data stream holds fewer.
//
// Once the declared size has been read, the next Read returns io.EOF if the
// object ends there, ErrOverflow if the data stream holds more bytes, and
// ErrTrailingData if data follows the zlib stream. A caller that stops after
// the declared size, as io.ReadFull does, skips these checks. After an error,
// every later call returns the same error.
//
// Read returns ErrHeaderNotRead if Header has not been called successfully,
// and ErrClosed if the Reader has been closed.
func (r *Reader) Read(p []byte) (n int, err error) {
	if r.closed {
		return 0, ErrClosed
	}
	if r.multi == nil {
		return 0, ErrHeaderNotRead
	}
	if r.readErr != nil {
		return 0, r.readErr
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.pending == 0 {
		r.readErr = r.checkEnd()
		return 0, r.readErr
	}

	if int64(len(p)) > r.pending {
		p = p[:r.pending]
	}
	n, err = r.multi.Read(p)
	r.pending -= int64(n)
	if err == io.EOF {
		if r.pending > 0 {
			err = io.ErrUnexpectedEOF
		} else {
			// The last declared bytes came with the end of the data stream.
			// Return them now and leave checkEnd to the next Read, because
			// it reads from the source and may block until more data comes.
			err = nil
		}
	}
	if err != nil {
		r.readErr = err
	}
	return n, err
}

// checkEnd reports whether the object ends exactly at the declared size.
// The data stream must end there, and no data may follow the zlib stream.
// It reads past the hasher, so any extra byte does not affect Hash.
//
// This is stricter than canonical Git. When Git reads a whole loose object,
// it misses an excess small enough to be inflated together with the header,
// and its blob streaming path checks neither the size nor trailing data.
func (r *Reader) checkEnd() error {
	var buf [1]byte
	n, err := io.ReadFull(r.zlib, buf[:])
	if n > 0 {
		return ErrOverflow
	}
	if err != io.EOF {
		return err
	}
	if _, err := r.src.ReadByte(); err != io.EOF {
		if err != nil {
			return err
		}
		return ErrTrailingData
	}
	return io.EOF
}

// Hash returns the hash of the object data stream that has been read so far.
// It returns a zero plumbing.Hash carrying the Reader's configured object
// format if Header has not been called successfully — the format matters
// because [plumbing.Hash] encodes it internally and the result feeds
// serialisers that emit a format-sized byte slice.
func (r *Reader) Hash() plumbing.Hash {
	if r.multi == nil {
		var h plumbing.Hash
		h.ResetBySize(r.objectFormat.Size())
		return h
	}
	return r.hasher.Sum()
}

// Close releases any resources consumed by the Reader. Calling Close does not
// close the wrapped io.Reader originally passed to NewReader.
func (r *Reader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true

	defer sync.PutBufioReader(r.src)
	defer sync.PutZlibReader(r.zlib)
	return r.zlib.Close()
}
