package objfile

import (
	"errors"
	"io"
	"strconv"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/utils/sync"
)

var (
	ErrClosed        = errors.New("objfile: already closed")
	ErrHeader        = errors.New("objfile: invalid header")
	ErrHeaderNotRead = errors.New("objfile: Header must be called before Read")
	ErrNegativeSize  = errors.New("objfile: negative object size")
)

// Reader reads and decodes compressed objfile data from a provided io.Reader.
// Reader implements io.ReadCloser. Close should be called when finished with
// the Reader. Close will not close the underlying io.Reader.
type Reader struct {
	multi   io.Reader
	zlib    io.Reader
	zlibref sync.ZLibReader
	hasher  plumbing.Hasher

	remaining int64
	end       error
	closed    bool

	// The result of the first Header call, returned by every later call.
	headerRead bool
	typ        plumbing.ObjectType
	size       int64
	headerErr  error
}

// NewReader returns a new Reader reading from r.
func NewReader(r io.Reader) (*Reader, error) {
	if r == nil {
		return nil, packfile.ErrZLib.AddDetails("source reader is nil")
	}

	zlib, err := sync.GetZlibReader(r)
	if err != nil {
		return nil, packfile.ErrZLib.AddDetails("%s", err.Error())
	}

	return &Reader{
		zlib:    zlib.Reader,
		zlibref: zlib,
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
	var raw []byte
	raw, err = r.readUntil(' ')
	if err != nil {
		return
	}

	t, err = plumbing.ParseObjectType(string(raw))
	if err != nil {
		return
	}

	raw, err = r.readUntil(0)
	if err != nil {
		return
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

// readSlice reads one byte at a time from r until it encounters delim or an
// error.
func (r *Reader) readUntil(delim byte) ([]byte, error) {
	var buf [1]byte
	value := make([]byte, 0, 16)
	for {
		if n, err := r.zlib.Read(buf[:]); err != nil && (err != io.EOF || n == 0) {
			if err == io.EOF {
				return nil, ErrHeader
			}
			return nil, err
		}

		if buf[0] == delim {
			return value, nil
		}

		value = append(value, buf[0])
	}
}

func (r *Reader) prepareForRead(t plumbing.ObjectType, size int64) {
	r.hasher = plumbing.NewHasher(t, size)
	r.multi = io.TeeReader(r.zlib, r.hasher)
	r.remaining = size
}

// Read reads len(p) bytes into p from the object data stream. It returns
// the number of bytes read (0 <= n <= len(p)) and any error encountered. Even
// if Read returns n < len(p), it may use all of p as scratch space during the
// call.
//
// If Read encounters the end of the data stream it will return err == io.EOF,
// either in the current call if n > 0 or in a subsequent call.
//
// Read returns ErrHeaderNotRead if Header has not been called successfully,
// and ErrClosed if the Reader has been closed.
// The data stream must hold exactly the number of bytes declared in the
// header: Read returns io.ErrUnexpectedEOF if it ends early and ErrOverflow
// if it continues past them.
func (r *Reader) Read(p []byte) (n int, err error) {
	if r.closed {
		return 0, ErrClosed
	}
	if r.multi == nil {
		return 0, ErrHeaderNotRead
	}
	if r.remaining == 0 {
		return 0, r.checkEnd()
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}

	n, err = r.multi.Read(p)
	r.remaining -= int64(n)
	if err == io.EOF {
		if r.remaining > 0 {
			return n, io.ErrUnexpectedEOF
		}
		r.end = io.EOF
	}
	return n, err
}

// checkEnd reports whether the data stream ends where the header says it
// does. Bytes beyond the declared size make the object malformed, so it
// reads one more byte to tell the end of the stream from trailing data.
func (r *Reader) checkEnd() error {
	if r.end != nil {
		return r.end
	}

	var b [1]byte
	n, err := io.ReadFull(r.zlib, b[:])
	switch {
	case n > 0:
		r.end = ErrOverflow
	case err == io.EOF:
		r.end = io.EOF
	default:
		return err
	}
	return r.end
}

// Hash returns the hash of the object data stream that has been read so far.
// It returns the zero plumbing.Hash if Header has not been called
// successfully — guarding against the nil hasher that prepareForRead has
// not yet allocated.
func (r *Reader) Hash() plumbing.Hash {
	if r.multi == nil {
		return plumbing.ZeroHash
	}
	return r.hasher.Sum()
}

// Close releases any resources consumed by the Reader. Calling Close does not
// close the wrapped io.Reader originally passed to NewReader. Calling Close
// more than once has no effect.
func (r *Reader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	sync.PutZlibReader(r.zlibref)
	return nil
}
