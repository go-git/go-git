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

	id           plumbing.Hash
	m            sync.Mutex
	objectIDSize int

	// lookupFromIndex makes lookups read only an object's header. See
	// [WithLookupFromIndex].
	lookupFromIndex bool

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

// Get retrieves the encoded object in the packfile with the given hash. A
// damaged object is reported here, unless the Packfile was created with
// [WithLookupFromIndex]: then the Hash of a non-delta object is the one the
// index holds for it, and the content is checked against it when it is read.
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

	return p.get(h, p.lookupFromIndex)
}

// GetByOffset retrieves the encoded object from the packfile at the given
// offset. It reports a damaged object, or takes the Hash from the index and
// leaves the check to the read, as [Packfile.Get] does.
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

	return p.getByOffset(offset, p.lookupFromIndex)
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
// packfile with the given offset.
func (p *Packfile) GetSizeByOffset(offset int64) (size int64, err error) {
	if p.closed.Load() {
		return 0, fs.ErrClosed
	}
	if err := p.init(); err != nil {
		return 0, err
	}

	d, err := p.GetByOffset(offset)
	if err != nil {
		return 0, err
	}

	return d.Size(), nil
}

// GetAll returns an iterator with all encoded objects in the packfile.
// The iterator returned is not thread-safe, it should be used in the same
// thread as the Packfile instance.
//
// The iterator stops with an error at a damaged object, unless the Packfile
// was created with [WithLookupFromIndex]: then it returns every object, with
// the Hash the index holds for it, and a damaged one fails when it is read.
func (p *Packfile) GetAll() (storer.EncodedObjectIter, error) {
	return p.GetByType(plumbing.AnyObject)
}

// GetByType returns all the objects of the given type. The iterator it returns
// treats a damaged object as [Packfile.GetAll] does.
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

// get is not threat-safe, and should only be called within packfile.go.
func (p *Packfile) get(h plumbing.Hash, indexed bool) (plumbing.EncodedObject, error) {
	if obj, ok := p.cache.Get(h); ok {
		return obj, nil
	}

	offset, err := p.FindOffset(h)
	if err != nil {
		return nil, err
	}

	oh, err := p.headerFromOffset(offset, h, indexed)
	if err != nil {
		return nil, err
	}

	return p.objectFromHeader(oh, indexed)
}

// getByOffset is not threat-safe, and should only be called within packfile.go.
func (p *Packfile) getByOffset(offset int64, indexed bool) (plumbing.EncodedObject, error) {
	h, err := p.FindHash(offset)
	if err != nil {
		return nil, err
	}

	if obj, ok := p.cache.Get(h); ok {
		return obj, nil
	}

	oh, err := p.headerFromOffset(offset, h, indexed)
	if err != nil {
		return nil, err
	}

	return p.objectFromHeader(oh, indexed)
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

		opts := []ScannerOption{WithBufioReader(p.rbuf)}

		if p.objectIDSize == format.SHA256Size {
			opts = append(opts, WithSHA256())
		}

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

		p.scanner = NewScanner(scanSrc, opts...)
		// Validate packfile signature.
		if !p.scanner.Scan() {
			p.onceErr = p.scanner.Error()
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

// headerFromOffset reads the object at offset. When indexed is false the
// object is read in full, which sets the hash of a non-delta object from its
// content. When indexed is true only its header is read, and id, the object's
// hash from the index, names a non-delta object.
func (p *Packfile) headerFromOffset(offset int64, id plumbing.Hash, indexed bool) (*ObjectHeader, error) {
	if !indexed {
		err := p.scanner.SeekFromStart(offset)
		if err != nil {
			return nil, err
		}

		if !p.scanner.Scan() {
			if err := p.scanner.Error(); err != nil {
				return nil, err
			}
			return nil, plumbing.ErrObjectNotFound
		}

		oh := p.scanner.Data().Value().(ObjectHeader)
		return &oh, nil
	}

	oh, err := p.scanner.objectHeaderAt(offset)
	if err != nil {
		return nil, err
	}
	if !oh.Type.IsDelta() {
		oh.Hash = id
	}
	return &oh, nil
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

func (p *Packfile) objectFromHeader(oh *ObjectHeader, indexed bool) (plumbing.EncodedObject, error) {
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
			fsObj.verify = indexed
		}

		// An object named only by the index is cached once its content has
		// been checked, by [FSObject.Reader].
		if !indexed {
			p.cache.Put(fsObj)
		}
		return fsObj, nil
	}

	return p.getMemoryObject(oh, indexed)
}

func (p *Packfile) getMemoryObject(oh *ObjectHeader, indexed bool) (plumbing.EncodedObject, error) {
	of := format.SHA1
	if p.objectIDSize == format.SHA256.Size() {
		of = format.SHA256
	}
	h := plumbing.FromObjectFormat(of)
	obj := plumbing.NewMemoryObject(h)

	obj.SetSize(oh.Size)
	obj.SetType(oh.Type)

	w, err := obj.Writer()
	if err != nil {
		return nil, err
	}
	defer ioutil.CheckClose(w, &err)

	switch oh.Type {
	case plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject:
		err = p.scanner.inflateContent(oh.ContentOffset, w, oh.Size)
		if err == nil && indexed && !obj.Hash().Equal(oh.Hash) {
			err = fmt.Errorf("%w: object %s has content that hashes to %s",
				ErrMalformedPackfile, oh.Hash, obj.Hash())
		}

	case plumbing.REFDeltaObject, plumbing.OFSDeltaObject:
		var parent plumbing.EncodedObject

		switch oh.Type {
		case plumbing.REFDeltaObject:
			var ok bool
			parent, ok = p.cache.Get(oh.Reference)
			if !ok {
				parent, err = p.get(oh.Reference, false)
			}
		case plumbing.OFSDeltaObject:
			parent, err = p.getByOffset(oh.OffsetReference, false)
		}

		if err != nil {
			return nil, fmt.Errorf("cannot find base object: %w", err)
		}

		// The scanner pre-populates oh.content for delta objects when
		// running outside low-memory mode; only inflate when we don't
		// already hold the bytes, otherwise this would append a
		// duplicate copy of the delta payload.
		if oh.content == nil {
			oh.content = gogitsync.GetBytesBuffer()
			err = p.scanner.inflateContent(oh.ContentOffset, oh.content, oh.Size)
			if err != nil {
				return nil, fmt.Errorf("cannot inflate content: %w", err)
			}
		}

		obj.SetType(parent.Type())
		err = ApplyDelta(obj, parent, oh.content)

	default:
		err = ErrInvalidObject.AddDetails("type %q", oh.Type)
	}

	if err != nil {
		return nil, err
	}

	p.cache.Put(obj)

	return obj, nil
}
