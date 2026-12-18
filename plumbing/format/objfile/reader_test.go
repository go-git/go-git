package objfile

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"fmt"
	"io"
	"testing/iotest"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/utils/sync"

	. "gopkg.in/check.v1"
)

type SuiteReader struct{}

var _ = Suite(&SuiteReader{})

func (s *SuiteReader) TestReadObjfile(c *C) {
	for k, fixture := range objfileFixtures {
		com := fmt.Sprintf("test %d: ", k)
		hash := plumbing.NewHash(fixture.hash)
		content, _ := base64.StdEncoding.DecodeString(fixture.content)
		data, _ := base64.StdEncoding.DecodeString(fixture.data)

		testReader(c, bytes.NewReader(data), hash, fixture.t, content, com)
	}
}

func testReader(c *C, source io.Reader, hash plumbing.Hash, t plumbing.ObjectType, content []byte, com string) {
	r, err := NewReader(source)
	c.Assert(err, IsNil)

	typ, size, err := r.Header()
	c.Assert(err, IsNil)
	c.Assert(typ, Equals, t)
	c.Assert(content, HasLen, int(size))

	rc, err := io.ReadAll(r)
	c.Assert(err, IsNil)
	c.Assert(rc, DeepEquals, content, Commentf("%scontent=%s, expected=%s", base64.StdEncoding.EncodeToString(rc), base64.StdEncoding.EncodeToString(content)))

	c.Assert(r.Hash(), Equals, hash) // Test Hash() before close
	c.Assert(r.Close(), IsNil)

}

func (s *SuiteReader) TestReadEmptyObjfile(c *C) {
	source := bytes.NewReader([]byte{})
	_, err := NewReader(source)
	c.Assert(err, NotNil)
}

func (s *SuiteReader) TestReadGarbage(c *C) {
	source := bytes.NewReader([]byte("!@#$RO!@NROSADfinq@o#irn@oirfn"))
	_, err := NewReader(source)
	c.Assert(err, NotNil)
}

func (s *SuiteReader) TestReadCorruptZLib(c *C) {
	data, _ := base64.StdEncoding.DecodeString("eAFLysaalPUjBgAAAJsAHw")
	source := bytes.NewReader(data)
	r, err := NewReader(source)
	c.Assert(err, IsNil)

	_, _, err = r.Header()
	c.Assert(err, NotNil)
}

func (s *SuiteReader) TestReaderReadBeforeHeader(c *C) {
	data, _ := base64.StdEncoding.DecodeString(objfileFixtures[0].data)
	source := bytes.NewReader(data)

	r, err := NewReader(source)
	c.Assert(err, IsNil)
	defer r.Close()

	var buf [16]byte
	n, err := r.Read(buf[:])
	c.Assert(err, Equals, ErrHeaderNotRead)
	c.Assert(n, Equals, 0)

	c.Assert(r.Hash(), Equals, plumbing.ZeroHash)
}

func (s *SuiteReader) TestReaderReadAfterHeaderError(c *C) {
	// This zlib stream decompresses to bytes that do not form a valid
	// loose-object header, so Header() returns an error.
	data, _ := base64.StdEncoding.DecodeString("eAFLysaalPUjBgAAAJsAHw")
	source := bytes.NewReader(data)

	r, err := NewReader(source)
	c.Assert(err, IsNil)
	defer r.Close()

	_, _, err = r.Header()
	c.Assert(err, NotNil)

	// Read must return an error rather than accessing uninitialised state.
	var buf [16]byte
	n, readErr := r.Read(buf[:])
	c.Assert(readErr, NotNil)
	c.Assert(n, Equals, 0)
}

func deflateObject(c *C, raw string) *bytes.Buffer {
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	_, err := w.Write([]byte(raw))
	c.Assert(err, IsNil)
	c.Assert(w.Close(), IsNil)
	return &buf
}

func (s *SuiteReader) TestReadEnforcesDeclaredSize(c *C) {
	tests := []struct {
		name     string
		raw      string
		trailing string
		content  string
		err      error
	}{
		{name: "exact", raw: "blob 2\x00AB", content: "AB"},
		{name: "empty", raw: "blob 0\x00", content: ""},
		{name: "longer than declared", raw: "blob 1\x00AB", content: "A", err: ErrOverflow},
		{name: "shorter than declared", raw: "blob 2\x00A", content: "A", err: io.ErrUnexpectedEOF},
		{name: "empty but declared", raw: "blob 1\x00", err: io.ErrUnexpectedEOF},
		{name: "data after empty object", raw: "blob 0\x00A", err: ErrOverflow},
		{name: "trailing data after zlib stream", raw: "blob 2\x00AB", trailing: "x", content: "AB", err: ErrTrailingData},
		{name: "trailing data after empty object", raw: "blob 0\x00", trailing: "x", err: ErrTrailingData},
		{name: "longer than declared with trailing data", raw: "blob 1\x00AB", trailing: "x", content: "A", err: ErrOverflow},
	}

	wrappers := []struct {
		name string
		wrap func(io.Reader) io.Reader
	}{
		{name: "whole reads", wrap: func(r io.Reader) io.Reader { return r }},
		{name: "one byte reads", wrap: iotest.OneByteReader},
	}

	for _, w := range wrappers {
		for _, tt := range tests {
			comment := Commentf("%s/%s", w.name, tt.name)
			data := deflateObject(c, tt.raw)
			data.WriteString(tt.trailing)

			r, err := NewReader(w.wrap(data))
			c.Assert(err, IsNil, comment)

			_, _, err = r.Header()
			c.Assert(err, IsNil, comment)

			content, err := io.ReadAll(w.wrap(r))
			if tt.err != nil {
				c.Assert(err, Equals, tt.err, comment)
			} else {
				c.Assert(err, IsNil, comment)
			}
			c.Assert(string(content), Equals, tt.content, comment)

			wantErr := tt.err
			if wantErr == nil {
				wantErr = io.EOF
			}
			n, err := r.Read(make([]byte, 16))
			c.Assert(n, Equals, 0, comment)
			c.Assert(err, Equals, wantErr, comment)
			c.Assert(r.Close(), IsNil, comment)
		}
	}
}

// endReader records whether anything read from it, so a test can tell when
// Reader went past the end of the object it was given.
type endReader struct {
	read bool
}

func (e *endReader) Read([]byte) (int, error) {
	e.read = true
	return 0, io.EOF
}

func (s *SuiteReader) TestReadFullSkipsEndChecks(c *C) {
	end := &endReader{}
	r, err := NewReader(io.MultiReader(deflateObject(c, "blob 5\x00hello"), end))
	c.Assert(err, IsNil)
	defer r.Close()

	_, _, err = r.Header()
	c.Assert(err, IsNil)

	got := make([]byte, 5)
	_, err = io.ReadFull(r, got)
	c.Assert(err, IsNil)
	c.Assert(string(got), Equals, "hello")
	c.Assert(end.read, Equals, false, Commentf("io.ReadFull read past the end of the object"))

	_, err = r.Read(make([]byte, 1))
	c.Assert(err, Equals, io.EOF)
	c.Assert(end.read, Equals, true)
}

func (s *SuiteReader) TestReadChecksEndOnNextRead(c *C) {
	data := deflateObject(c, "blob 5\x00hello")
	data.WriteByte('x')
	r, err := NewReader(data)
	c.Assert(err, IsNil)
	defer r.Close()

	_, _, err = r.Header()
	c.Assert(err, IsNil)

	n, err := r.Read(make([]byte, 5))
	c.Assert(n, Equals, 5)
	c.Assert(err, IsNil)

	_, err = r.Read(make([]byte, 1))
	c.Assert(err, Equals, ErrTrailingData)
}

func (s *SuiteReader) TestReadZeroLengthReadsNothing(c *C) {
	data := deflateObject(c, "tree 0\x00")
	data.WriteByte('x')
	r, err := NewReader(data)
	c.Assert(err, IsNil)
	defer r.Close()

	_, _, err = r.Header()
	c.Assert(err, IsNil)

	n, err := r.Read(nil)
	c.Assert(n, Equals, 0)
	c.Assert(err, IsNil)

	got, err := io.ReadAll(r)
	c.Assert(err, Equals, ErrTrailingData)
	c.Assert(got, HasLen, 0)
}

func (s *SuiteReader) TestReadHashCoversDeclaredSizeOnly(c *C) {
	r, err := NewReader(deflateObject(c, "blob 1\x00AB"))
	c.Assert(err, IsNil)
	defer r.Close()

	_, _, err = r.Header()
	c.Assert(err, IsNil)

	p := make([]byte, 8)
	n, err := r.Read(p)
	c.Assert(err, IsNil)
	c.Assert(string(p[:n]), Equals, "A")
	c.Assert(r.Hash(), Equals, plumbing.NewHash("8c7e5a667f1b771847fe88c01c3de34413a1b220"))
}

func (s *SuiteReader) TestHeaderRejectsNonDecimalSize(c *C) {
	for _, size := range []string{"-1", "+1", "01", "00", " 1", "1 ", "0x1", ""} {
		r, err := NewReader(deflateObject(c, "blob "+size+"\x00A"))
		c.Assert(err, IsNil, Commentf("size %q", size))

		_, _, err = r.Header()
		c.Assert(err, Equals, ErrHeader, Commentf("size %q", size))
		c.Assert(r.Close(), IsNil)
	}
}

func (s *SuiteReader) TestHeaderReturnsFirstResult(c *C) {
	r, err := NewReader(deflateObject(c, "blob 0\x00blob 3\x00XYZ"))
	c.Assert(err, IsNil)
	defer r.Close()

	for i := 0; i < 2; i++ {
		typ, size, err := r.Header()
		c.Assert(err, IsNil)
		c.Assert(typ, Equals, plumbing.BlobObject)
		c.Assert(size, Equals, int64(0))
	}

	_, err = io.ReadAll(r)
	c.Assert(err, Equals, ErrOverflow)
}

func (s *SuiteReader) TestHeaderReturnsFirstError(c *C) {
	r, err := NewReader(deflateObject(c, "blob x\x00blob 3\x00XYZ"))
	c.Assert(err, IsNil)
	defer r.Close()

	for i := 0; i < 2; i++ {
		_, _, err := r.Header()
		c.Assert(err, Equals, ErrHeader)
	}

	_, err = r.Read(make([]byte, 3))
	c.Assert(err, Equals, ErrHeaderNotRead)
}

func (s *SuiteReader) TestNewReaderNilSource(c *C) {
	r, err := NewReader(nil)
	c.Assert(r, IsNil)
	c.Assert(err, ErrorMatches, packfile.ErrZLib.Error()+".*")
}

func (s *SuiteReader) TestUseAfterClose(c *C) {
	r, err := NewReader(deflateObject(c, "blob 5\x00hello"))
	c.Assert(err, IsNil)
	c.Assert(r.Close(), IsNil)

	_, _, err = r.Header()
	c.Assert(err, Equals, ErrClosed)

	r, err = NewReader(deflateObject(c, "blob 5\x00hello"))
	c.Assert(err, IsNil)
	_, _, err = r.Header()
	c.Assert(err, IsNil)
	c.Assert(r.Close(), IsNil)

	_, err = r.Read(make([]byte, 5))
	c.Assert(err, Equals, ErrClosed)
}

func (s *SuiteReader) TestCloseTwiceReturnsReaderToPoolOnce(c *C) {
	r, err := NewReader(deflateObject(c, "blob 5\x00hello"))
	c.Assert(err, IsNil)
	c.Assert(r.Close(), IsNil)
	c.Assert(r.Close(), IsNil)

	a, err := sync.GetZlibReader(deflateObject(c, "blob 1\x00A"))
	c.Assert(err, IsNil)
	defer sync.PutZlibReader(a)
	b, err := sync.GetZlibReader(deflateObject(c, "blob 1\x00B"))
	c.Assert(err, IsNil)
	defer sync.PutZlibReader(b)

	c.Assert(a.Reader, Not(Equals), b.Reader)
}
