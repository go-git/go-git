package packfile

import (
	"bufio"
	"crypto"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"
	"sync/atomic"

	billy "github.com/go-git/go-billy/v6"

	gogitsync "github.com/go-git/go-git/v6/internal/sync"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	format "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

var (
	// ErrInvalidObject is returned by Decode when an invalid object is
	// found in the packfile.
	ErrInvalidObject = NewError("invalid git object")
	// ErrZLib is returned by Decode when there was an error unzipping
	// the packfile contents.
	ErrZLib = NewError("zlib reading error")
)

// Packfile allows retrieving information from inside a packfile.
type Packfile struct {
	idxfile.Index
	fs   billy.Filesystem
	file billy.File

	// handle is the resolved PackHandle once init has run; nil
	// in legacy mode. See NewPackfile for the modes.
	handle        PackHandle
	resolveHandle PackHandleResolver

	scanReader io.ReadSeekCloser
	scanner    *Scanner

	cache cache.Object
	rbuf  *bufio.Reader
	oh    *plumbing.ObjectHasher

	id           plumbing.Hash
	m            sync.Mutex
	objectIDSize int

	once    sync.Once
	onceErr error

	closed atomic.Bool
}

// NewPackfile returns a packfile representation for the given .pack
// file and idx. If [WithFs] is set the packfile returns [FSObject]s;
// otherwise it returns [plumbing.MemoryObject]s.
//
// When [WithPackHandle] is supplied, the resolver owns the pack
// file descriptor and the file argument is redundant; the
// constructor closes it and [Packfile.Close] does not close the
// resolver-owned handle. Otherwise the file argument is used as-is
// and is closed by [Packfile.Close].
func NewPackfile(
	file billy.File,
	opts ...PackfileOption,
) *Packfile {
	p := &Packfile{
		file:         file,
		objectIDSize: crypto.SHA1.Size(),
	}
	for _, opt := range opts {
		opt(p)
	}

	if p.resolveHandle != nil && file != nil {
		_ = file.Close()
		p.file = nil
	}

	return p
}

// Get retrieves the encoded object in the packfile with the given hash.
func (p *Packfile) Get(h plumbing.Hash) (plumbing.EncodedObject, error) {
	if p.closed.Load() {
		return nil, fs.ErrClosed
	}
	if err := p.init(); err != nil {
		return nil, err
	}
	p.m.Lock()
	defer p.m.Unlock()
	// Re-check after Lock: Close may have flipped closed and torn
	// down the scanner between the early Load and the Lock.
	if p.closed.Load() {
		return nil, fs.ErrClosed
	}

	return p.get(h, 0)
}

// GetByOffset retrieves the encoded object from the packfile at the given
// offset.
func (p *Packfile) GetByOffset(offset int64) (plumbing.EncodedObject, error) {
	if p.closed.Load() {
		return nil, fs.ErrClosed
	}
	if err := p.init(); err != nil {
		return nil, err
	}
	p.m.Lock()
	defer p.m.Unlock()
	// Re-check after Lock: Close may have flipped closed and torn
	// down the scanner between the early Load and the Lock.
	if p.closed.Load() {
		return nil, fs.ErrClosed
	}

	return p.getByOffset(offset, 0)
}

// ExternalBaseError is returned by [Packfile.GetTypeByOffset] when a delta
// chain ends at a REF_DELTA base that is not in the packfile, as in a thin
// pack. The object's type is that of Base, which the caller can look up
// elsewhere.
type ExternalBaseError struct {
	// Base is the hash of the base object.
	Base plumbing.Hash
}

func (e *ExternalBaseError) Error() string {
	return fmt.Sprintf("delta base %s is not in the packfile", e.Base)
}

// GetTypeByOffset returns the type of the object at offset. A delta's type
// is its base's, found by following the chain of bases through their headers
// alone, so no object is inflated. A REF_DELTA base that is not in this
// packfile returns an [*ExternalBaseError] naming it.
func (p *Packfile) GetTypeByOffset(offset int64) (plumbing.ObjectType, error) {
	if p.closed.Load() {
		return plumbing.InvalidObject, fs.ErrClosed
	}
	if err := p.init(); err != nil {
		return plumbing.InvalidObject, err
	}
	p.m.Lock()
	defer p.m.Unlock()
	// Re-check after Lock: Close may have flipped closed and torn
	// down the scanner between the early Load and the Lock.
	if p.closed.Load() {
		return plumbing.InvalidObject, fs.ErrClosed
	}

	for range maxDeltaChainDepth + 1 {
		oh, err := p.scanner.objectHeaderAt(offset)
		if err != nil {
			return plumbing.InvalidObject, err
		}
		switch oh.Type {
		case plumbing.OFSDeltaObject:
			offset = oh.OffsetReference
		case plumbing.REFDeltaObject:
			if obj, ok := p.cache.Get(oh.Reference); ok {
				return obj.Type(), nil
			}
			offset, err = p.FindOffset(oh.Reference)
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				return plumbing.InvalidObject, &ExternalBaseError{Base: oh.Reference}
			}
			if err != nil {
				return plumbing.InvalidObject, err
			}
		default:
			return oh.Type, nil
		}
	}
	return plumbing.InvalidObject, fmt.Errorf("%w: delta chain depth exceeds %d", ErrMalformedPackfile, maxDeltaChainDepth)
}

// GetSizeByOffset retrieves the size of the encoded object from the
// packfile with the given offset. For non-delta objects the size is
// read from the object header alone; for delta objects only the leading
// target-size header of the delta stream is inflated, without resolving
// any base objects.
func (p *Packfile) GetSizeByOffset(offset int64) (size int64, err error) {
	if p.closed.Load() {
		return 0, fs.ErrClosed
	}
	if err := p.init(); err != nil {
		return 0, err
	}
	p.m.Lock()
	defer p.m.Unlock()
	// Re-check after Lock: Close may have flipped closed and torn
	// down the scanner between the early Load and the Lock.
	if p.closed.Load() {
		return 0, fs.ErrClosed
	}

	oh, err := p.scanner.objectHeaderAt(offset)
	if err != nil {
		return 0, err
	}

	if !oh.Type.IsDelta() {
		return oh.Size, nil
	}

	return p.scanner.readDeltaTargetSize(oh.Size)
}

// GetAll returns an iterator with all encoded objects in the packfile.
// The iterator returned is not thread-safe, it should be used in the same
// thread as the Packfile instance.
func (p *Packfile) GetAll() (storer.EncodedObjectIter, error) {
	return p.GetByType(plumbing.AnyObject)
}

// GetByType returns all the objects of the given type.
func (p *Packfile) GetByType(typ plumbing.ObjectType) (storer.EncodedObjectIter, error) {
	if p.closed.Load() {
		return nil, fs.ErrClosed
	}
	if err := p.init(); err != nil {
		return nil, err
	}

	switch typ {
	case plumbing.AnyObject,
		plumbing.BlobObject,
		plumbing.TreeObject,
		plumbing.CommitObject,
		plumbing.TagObject:
		entries, err := p.EntriesByOffset()
		if err != nil {
			return nil, err
		}

		return &objectIter{
			p:    p,
			iter: entries,
			typ:  typ,
		}, nil
	default:
		return nil, plumbing.ErrInvalidType
	}
}

// Scanner returns the Packfile's inner scanner.
//
// The returned Scanner does not compute CRC-32s: its ObjectHeader.Crc32 values
// are zero, and the pack checksum is not verified when the footer is scanned.
//
// Deprecated: this will be removed in future versions of the packfile package
// to avoid exposing the package internals and to improve its thread-safety.
// TODO: Remove Scanner method
func (p *Packfile) Scanner() (*Scanner, error) {
	if p.closed.Load() {
		return nil, fs.ErrClosed
	}
	if err := p.init(); err != nil {
		return nil, err
	}

	return p.scanner, nil
}

// ID returns the ID of the packfile, which is the checksum at the end of it.
func (p *Packfile) ID() (plumbing.Hash, error) {
	if err := p.init(); err != nil {
		return plumbing.ZeroHash, err
	}

	return p.id, nil
}

// get is not thread-safe, and should only be called within packfile.go.
func (p *Packfile) get(h plumbing.Hash, depth int) (plumbing.EncodedObject, error) {
	if obj, ok := p.cache.Get(h); ok {
		return obj, nil
	}

	offset, err := p.FindOffset(h)
	if err != nil {
		return nil, err
	}

	return p.getAt(h, offset, depth)
}

// getByOffset is not thread-safe, and should only be called within packfile.go.
func (p *Packfile) getByOffset(offset int64, depth int) (plumbing.EncodedObject, error) {
	h, err := p.FindHash(offset)
	if err != nil {
		return nil, err
	}

	return p.getAt(h, offset, depth)
}

// getAt retrieves the object at offset whose hash is already known to be h.
// It reads only the object header, leaving non-delta FSObjects uninflated
// until their Reader is called and positioning the scanner at ContentOffset
// so in-memory and delta reads inflate directly without a second seek.
func (p *Packfile) getAt(h plumbing.Hash, offset int64, depth int) (plumbing.EncodedObject, error) {
	if depth > maxDeltaChainDepth {
		return nil, fmt.Errorf("%w: delta chain depth exceeds %d", ErrMalformedPackfile, maxDeltaChainDepth)
	}

	if obj, ok := p.cache.Get(h); ok {
		return obj, nil
	}

	oh, err := p.scanner.objectHeaderAt(offset)
	if err != nil {
		return nil, err
	}
	if !oh.Type.IsDelta() {
		oh.Hash = h
	}

	return p.objectFromHeader(&oh, depth)
}

func (p *Packfile) init() error {
	p.once.Do(func() {
		if p.handle == nil && p.resolveHandle != nil {
			h, err := p.resolveHandle()
			if err != nil {
				p.onceErr = fmt.Errorf("packfile: resolve pack handle: %w", err)
				return
			}
			p.handle = h
		}

		if p.handle == nil && p.file == nil {
			p.onceErr = fmt.Errorf("file is not set")
			return
		}

		if p.Index == nil {
			p.onceErr = fmt.Errorf("index is not set")
			return
		}

		p.rbuf = gogitsync.GetBufioReader(nil)

		var scanSrc io.Reader
		if p.handle != nil {
			r, err := p.handle.OpenPackReader()
			if err != nil {
				p.onceErr = fmt.Errorf("packfile: open pack reader: %w", err)
				return
			}
			p.scanReader = r
			scanSrc = r
		} else {
			scanSrc = p.file
		}

		p.scanner = newPackfileScanner(scanSrc, p.rbuf, p.objectIDSize)
		// Validate packfile signature.
		if !p.scanner.Scan() {
			p.onceErr = p.scanner.Error()
			return
		}

		if err := p.checkObjectCount(); err != nil {
			p.onceErr = err
			return
		}

		if p.handle != nil {
			id, err := p.handle.PackHash()
			if err != nil {
				p.onceErr = fmt.Errorf("packfile: read pack hash: %w", err)
				return
			}
			p.id = id
		} else {
			_, err := p.scanner.Seek(-int64(p.objectIDSize), io.SeekEnd)
			if err != nil {
				p.onceErr = err
				return
			}
			p.id.ResetBySize(p.objectIDSize)
			_, err = p.id.ReadFrom(p.scanner)
			if err != nil {
				p.onceErr = err
			}
		}

		if p.cache == nil {
			p.cache = cache.NewObjectLRUDefault()
		}
	})

	return p.onceErr
}

// checkObjectCount rejects a pack that declares fewer objects than its index
// lists. The scanner does not verify the pack checksum here, so this is what
// catches a pack that does not belong to its index, such as one that declares
// no objects. A pack may declare more objects than the index lists: the
// index written by [idxfile.Writer] holds one entry per distinct object ID,
// and a pack can store the same object twice.
func (p *Packfile) checkObjectCount() error {
	data := p.scanner.Data()
	var declared uint32
	switch data.Section {
	case HeaderSection:
		declared = data.Value().(Header).ObjectsQty
	case FooterSection:
		// A pack that declares no objects goes straight to its footer.
	default:
		return fmt.Errorf("%w: missing pack header", ErrMalformedPackfile)
	}

	count, err := p.Count()
	if err != nil {
		return err
	}

	if int64(declared) < count {
		return fmt.Errorf("%w: pack declares %d objects, index lists %d",
			ErrMalformedPackfile, declared, count)
	}

	return nil
}

// Close the packfile and its resources. Subsequent calls to [Packfile.Get],
// [Packfile.GetByOffset], and the other entry points return [fs.ErrClosed].
// Close is idempotent.
func (p *Packfile) Close() error {
	if !p.closed.CompareAndSwap(false, true) {
		return nil
	}
	p.m.Lock()
	defer p.m.Unlock()

	gogitsync.PutBufioReader(p.rbuf)

	if p.handle != nil {
		// The resolver owns the handle; close only the scanner cursor.
		if p.scanReader != nil {
			err := p.scanReader.Close()
			p.scanReader = nil
			return err
		}
		return nil
	}

	closer, ok := p.file.(io.Closer)
	if !ok {
		return nil
	}

	return closer.Close()
}

func (p *Packfile) objectFromHeader(oh *ObjectHeader, depth int) (plumbing.EncodedObject, error) {
	if oh == nil {
		return nil, plumbing.ErrObjectNotFound
	}

	// If we have filesystem, and the object is not a delta type, return a FSObject.
	// This avoids having to inflate the object more than once.
	if !oh.Type.IsDelta() && p.fs != nil {
		var fsObj *FSObject
		if p.handle != nil {
			fsObj = &FSObject{
				hash:    oh.ID(),
				offset:  oh.ContentOffset,
				size:    oh.Size,
				typ:     oh.Type,
				index:   p.Index,
				fs:      p.fs,
				cache:   p.cache,
				resolve: p.resolveHandle,
			}
		} else {
			fsObj = NewFSObject(
				oh.ID(),
				oh.Type,
				oh.ContentOffset,
				oh.Size,
				p.Index,
				p.fs,
				p.file,
				p.file.Name(),
				p.cache,
			)
		}

		p.cache.Put(fsObj)
		return fsObj, nil
	}

	return p.getMemoryObject(oh, depth)
}

func (p *Packfile) getMemoryObject(oh *ObjectHeader, depth int) (plumbing.EncodedObject, error) {
	if p.oh == nil {
		of := format.SHA1
		if p.objectIDSize == format.SHA256.Size() {
			of = format.SHA256
		}
		p.oh = plumbing.FromObjectFormat(of)
	}
	obj := plumbing.NewMemoryObject(p.oh)

	obj.SetSize(oh.Size)
	obj.SetType(oh.Type)

	w, err := obj.Writer()
	if err != nil {
		return nil, err
	}
	defer ioutil.CheckClose(w, &err)

	switch oh.Type {
	case plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject:
		err = p.scanner.inflateCurrent(w, oh.Size)

	case plumbing.REFDeltaObject, plumbing.OFSDeltaObject:
		// Inflate the delta payload before resolving the parent, while
		// p.scanner is still positioned at oh.ContentOffset, so we avoid
		// seeking back and re-reading after parent resolution moves it.
		deltaBuf := oh.content
		if deltaBuf == nil {
			deltaBuf = gogitsync.GetBytesBuffer()
			defer gogitsync.PutBytesBuffer(deltaBuf)
			if err = p.scanner.inflateCurrent(deltaBuf, oh.Size); err != nil {
				return nil, fmt.Errorf("cannot inflate content: %w", err)
			}
		}

		var parent plumbing.EncodedObject

		switch oh.Type {
		case plumbing.REFDeltaObject:
			var ok bool
			parent, ok = p.cache.Get(oh.Reference)
			if !ok {
				parent, err = p.get(oh.Reference, depth+1)
			}
		case plumbing.OFSDeltaObject:
			parent, err = p.getByOffset(oh.OffsetReference, depth+1)
		}

		if err != nil {
			return nil, fmt.Errorf("cannot find base object: %w", err)
		}

		obj.SetType(parent.Type())
		err = ApplyDelta(obj, parent, deltaBuf)

	default:
		err = ErrInvalidObject.AddDetails("type %q", oh.Type)
	}

	if err != nil {
		return nil, err
	}

	p.cache.Put(obj)

	return obj, nil
}
