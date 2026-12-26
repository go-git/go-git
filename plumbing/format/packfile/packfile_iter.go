package packfile

import (
	"fmt"
	"io"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
)

type objectIter struct {
	p    *Packfile
	typ  plumbing.ObjectType
	iter idxfile.EntryIter
	// offsetTypes memoizes each visited entry's resolved type by packfile
	// offset. Because EntriesByOffset yields entries in ascending offset
	// order, every in-pack OFS_DELTA base has already been visited, so
	// filtering deltas by type resolves in O(1) without inflating or
	// seeking back.
	offsetTypes map[int64]plumbing.ObjectType
}

func (i *objectIter) Next() (plumbing.EncodedObject, error) {
	if err := i.p.init(); err != nil {
		return nil, err
	}

	i.p.m.Lock()
	defer i.p.m.Unlock()

	return i.next()
}

func (i *objectIter) next() (plumbing.EncodedObject, error) {
	for {
		e, err := i.iter.Next()
		if err != nil {
			return nil, err
		}

		offset := int64(e.Offset)

		if i.typ == plumbing.AnyObject {
			return i.p.getAt(e.Hash, offset, 0)
		}

		if i.offsetTypes == nil {
			i.offsetTypes = make(map[int64]plumbing.ObjectType)
		}

		if obj, ok := i.p.cache.Get(e.Hash); ok {
			i.offsetTypes[offset] = obj.Type()
			if obj.Type() == i.typ {
				return obj, nil
			}
			continue
		}

		oh, err := i.p.scanner.objectHeaderAt(offset)
		if err != nil {
			return nil, err
		}

		if !oh.Type.IsDelta() {
			i.offsetTypes[offset] = oh.Type
			if oh.Type != i.typ {
				continue
			}
			oh.Hash = e.Hash
			return i.p.objectFromHeader(&oh, 0)
		}

		resolvedType, moved, err := i.resolveDeltaType(&oh)
		if err != nil {
			return nil, err
		}
		i.offsetTypes[offset] = resolvedType
		if resolvedType != i.typ {
			continue
		}

		if !moved {
			return i.p.objectFromHeader(&oh, 0)
		}
		return i.p.getAt(e.Hash, offset, 0)
	}
}

func (i *objectIter) resolveDeltaType(oh *ObjectHeader) (typ plumbing.ObjectType, moved bool, err error) {
	cur := *oh
	for range maxDeltaChainDepth + 1 {
		var nextOffset int64
		switch cur.Type {
		case plumbing.OFSDeltaObject:
			nextOffset = cur.OffsetReference
			if t, ok := i.offsetTypes[nextOffset]; ok {
				return t, moved, nil
			}
			if _, err := i.p.FindHash(nextOffset); err != nil {
				return plumbing.InvalidObject, moved, err
			}
		case plumbing.REFDeltaObject:
			if obj, ok := i.p.cache.Get(cur.Reference); ok {
				return obj.Type(), moved, nil
			}
			nextOffset, err = i.p.FindOffset(cur.Reference)
			if err != nil {
				return plumbing.InvalidObject, moved, err
			}
			if t, ok := i.offsetTypes[nextOffset]; ok {
				return t, moved, nil
			}
		default:
			return cur.Type, moved, nil
		}
		cur, err = i.p.scanner.objectHeaderAt(nextOffset)
		moved = true
		if err != nil {
			return plumbing.InvalidObject, moved, err
		}
	}
	return plumbing.InvalidObject, moved, fmt.Errorf("%w: delta chain depth exceeds %d", ErrMalformedPackfile, maxDeltaChainDepth)
}

func (i *objectIter) ForEach(f func(plumbing.EncodedObject) error) error {
	if err := i.p.init(); err != nil {
		return err
	}

	i.p.m.Lock()
	defer i.p.m.Unlock()

	for {
		o, err := i.next()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}

		if err := f(o); err != nil {
			return err
		}
	}
}

func (i *objectIter) Close() {
	i.p.m.Lock()
	defer i.p.m.Unlock()

	_ = i.iter.Close()
}
