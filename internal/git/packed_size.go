// SPDX-License-Identifier: Apache-2.0

package git

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"

	gogit "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/idxfile"
	packutil "github.com/go-git/go-git/v6/plumbing/format/packfile/util"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/filesystem/dotgit"
	"github.com/go-git/go-git/v6/utils/binary"
	gogitsync "github.com/go-git/go-git/v6/utils/sync"
)

// packedSizes answers how large an object is without holding its content, whatever its size.
//
// go-git has no such answer for an object a pack holds as a delta, which is how a clone holds every
// file that resembles another one: EncodedObjectSize applies the delta to its base to count the
// result, and DeltaObject loads the whole delta, which is as large as what changed. Yet the pack says
// the size in the first bytes of the object's entry, so this reads those and nothing more.
//
// It knows the packs there were at its first question. It is not for concurrent use.
type packedSizes struct {
	repo   *gogit.Repository
	dir    *dotgit.DotGit
	packs  []packIndex
	listed bool
}

// packIndex is one pack of the repository, and where in it each object is.
type packIndex struct {
	pack    plumbing.Hash
	offsets idxfile.Index
}

func newPackedSizes(repo *gogit.Repository) *packedSizes { return &packedSizes{repo: repo} }

// size is the size of the content of an object.
func (s *packedSizes) size(h plumbing.Hash) (int64, error) {
	if err := s.list(); err != nil {
		return 0, err
	}
	for _, p := range s.packs {
		offset, err := p.offsets.FindOffset(h)
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("find %s in pack %s: %w", h, p.pack, err)
		}
		size, err := s.sizeAt(p.pack, offset)
		if err != nil {
			return 0, fmt.Errorf("read the size of %s in pack %s: %w", h, p.pack, err)
		}
		return size, nil
	}
	return s.repo.Storer.EncodedObjectSize(h) // a loose object's header holds its size
}

// list opens the index of every pack, once.
func (s *packedSizes) list() error {
	storage, ok := s.repo.Storer.(*filesystem.Storage)
	if !ok || s.listed {
		return nil
	}
	s.dir = dotgit.New(storage.Filesystem())
	packs, err := s.dir.ObjectPacks()
	if err != nil {
		return fmt.Errorf("list the packs: %w", err)
	}
	for _, pack := range packs {
		offsets, err := idxfile.NewLazyIndex(
			func() (idxfile.ReadAtCloser, error) { return s.dir.ObjectPackIdx(pack) },
			func() (idxfile.ReadAtCloser, error) { return s.dir.OpenPackRev(pack) },
			pack)
		if err != nil {
			return errors.Join(fmt.Errorf("open the index of pack %s: %w", pack, err), s.close())
		}
		s.packs = append(s.packs, packIndex{pack: pack, offsets: offsets})
	}
	s.listed = true
	return nil
}

// sizeAt is the size of the object whose entry begins at offset of a pack.
func (s *packedSizes) sizeAt(pack plumbing.Hash, offset int64) (int64, error) {
	handle, err := s.dir.PackHandle(pack)
	if err != nil {
		return 0, err
	}
	r, err := handle.OpenRandomReader()
	if err != nil {
		return 0, err
	}
	defer func() { _ = r.Close() }()
	return entrySize(bufio.NewReader(io.NewSectionReader(r, offset, math.MaxInt64-offset)), pack.Size())
}

// entrySize reads the size of an object from the start of its pack entry (gitformat-pack). An entry
// begins with its type and size. A delta's size is that of the delta, and is followed by the base it
// applies to; the delta itself begins with the size of the base and the size of the result.
func entrySize(entry *bufio.Reader, hashSize int) (int64, error) {
	first, err := entry.ReadByte()
	if err != nil {
		return 0, err
	}
	size, err := packutil.VariableLengthSize(first, entry)
	if err != nil {
		return 0, err
	}
	switch typ := packutil.ObjectType(first); typ {
	case plumbing.CommitObject, plumbing.TreeObject, plumbing.BlobObject, plumbing.TagObject:
		return sizeWithin(size)
	case plumbing.OFSDeltaObject:
		_, err = binary.ReadVariableWidthInt(entry)
	case plumbing.REFDeltaObject:
		_, err = entry.Discard(hashSize)
	case plumbing.InvalidObject, plumbing.AnyObject:
		return 0, fmt.Errorf("the pack entry has the invalid type %d", typ)
	}
	if err != nil {
		return 0, fmt.Errorf("the base of the delta: %w", err)
	}
	inflated, err := gogitsync.GetZlibReader(entry)
	if err != nil {
		return 0, fmt.Errorf("the delta: %w", err)
	}
	defer gogitsync.PutZlibReader(inflated)
	delta := bufio.NewReader(inflated)
	if _, err := packutil.DecodeLEB128FromReader(delta); err != nil {
		return 0, fmt.Errorf("the size of the delta's base: %w", err)
	}
	result, err := packutil.DecodeLEB128FromReader(delta)
	if err != nil {
		return 0, fmt.Errorf("the size of the delta's result: %w", err)
	}
	return sizeWithin(uint64(result))
}

// sizeWithin is a size a pack declares, unless no file can have it.
func sizeWithin(size uint64) (int64, error) {
	if size > math.MaxInt64 {
		return 0, fmt.Errorf("the pack says the size is %d", size)
	}
	return int64(size), nil
}

// close lets go of the files it opened, not of the repository. A later question opens them again.
func (s *packedSizes) close() error {
	var errs []error
	for _, p := range s.packs {
		errs = append(errs, p.offsets.Close())
	}
	if s.dir != nil {
		errs = append(errs, s.dir.Close())
	}
	s.dir, s.packs, s.listed = nil, nil, false
	return errors.Join(errs...)
}
