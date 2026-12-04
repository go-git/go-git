package packfile

import (
	billy "github.com/go-git/go-billy/v6"

	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
)

// PackfileOption configures a Packfile.
type PackfileOption func(*Packfile) //nolint:revive // stutters but is a well-established name

// WithCache sets the cache to be used throughout Packfile operations.
// Use this to share existing caches with the Packfile. If not used, a
// new cache instance will be created.
func WithCache(cache cache.Object) PackfileOption {
	return func(p *Packfile) {
		p.cache = cache
	}
}

// WithIdx sets the idxfile for the packfile.
func WithIdx(idx idxfile.Index) PackfileOption {
	return func(p *Packfile) {
		p.Index = idx
	}
}

// WithFs sets the filesystem to be used.
func WithFs(fs billy.Filesystem) PackfileOption {
	return func(p *Packfile) {
		p.fs = fs
	}
}

// WithObjectIDSize sets the size of the object IDs inside the packfile.
// Valid options are hash.SHA1Size and hash.SHA256Size.
//
// When no object ID size is set, hash.SHA1Size will be used.
func WithObjectIDSize(sz int) PackfileOption {
	return func(p *Packfile) {
		p.objectIDSize = sz
	}
}

// WithLookupFromIndex makes lookups cheaper by reading only the header of a
// non-delta object. Without it, a lookup inflates the object and hashes it, so
// that a damaged object is reported by Get, GetByOffset, GetByType and GetAll.
//
// With it, the lookup trusts the index and does not check the content:
//
//   - the Hash of a non-delta object is the one the index holds for it, and a
//     damaged zlib stream, or an object shorter than it declares, is reported
//     when the object is read, not by the lookup. Iterating with GetByType or
//     GetAll continues past such an object.
//   - an [FSObject] hashes its content as it is read and, when the reader
//     reaches EOF, returns an error wrapping [ErrMalformedPackfile] if the hash
//     differs from the Hash the lookup returned.
//   - an object is added to the cache only after its content has been checked
//     against its ID, so a cache that other readers share is never populated
//     from the index alone. The base of a delta is looked up without this
//     option, and so is checked.
//
// A Packfile that was not given [WithFs] returns objects with their content in
// memory. It checks them against the index in the lookup, which already reads
// the content.
func WithLookupFromIndex() PackfileOption {
	return func(p *Packfile) {
		p.lookupFromIndex = true
	}
}
