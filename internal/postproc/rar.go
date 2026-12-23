package postproc

import (
	"errors"
	"io"

	upstream "github.com/nwaples/rardecode/v2"

	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/rardecode"
)

// rarReadBuffer is how much of a volume is read at a time by the in-tree
// decoder. A stored file is written out in pieces of this size, and a
// compressed one is fed to its decoder from it.
const rarReadBuffer = 256 << 10

// rarItem is the next entry of a RAR archive, whichever decoder reads it.
type rarItem struct {
	name                 string
	encrypted, link, dir bool
	regular              bool
}

// rarReader reads a RAR archive entry by entry: next moves to an entry and
// Read then yields its content.
type rarReader interface {
	io.ReadCloser
	next() (rarItem, error)
}

// fastRAR is the in-tree decoder (internal/rardecode): the upstream one
// with its hot loops rewritten.
type fastRAR struct{ *rardecode.ReadCloser }

func (r fastRAR) next() (rarItem, error) {
	h, err := r.Next()
	if err != nil {
		return rarItem{}, err
	}

	return rarItem{
		name: h.Name, encrypted: h.Encrypted, link: h.LinkType != rardecode.LinkTypeNone,
		dir: h.IsDir, regular: h.Mode().IsRegular(),
	}, nil
}

// plainRAR is the upstream decoder, as released: what the agent extracted
// with before the in-tree one existed, and still does with the rar-fast
// fast path off.
type plainRAR struct{ *upstream.ReadCloser }

func (r plainRAR) next() (rarItem, error) {
	h, err := r.Next()
	if err != nil {
		return rarItem{}, err
	}

	return rarItem{
		name: h.Name, encrypted: h.Encrypted, link: h.LinkType != upstream.LinkTypeNone,
		dir: h.IsDir, regular: h.Mode().IsRegular(),
	}, nil
}

// openRAR opens the archive with the decoder x is set to use.
func (x *extractor) openRAR(name string, vols *rarVolumes) (rarReader, error) {
	if x.fastRAR {
		rc, err := rardecode.OpenReader(name,
			rardecode.FileSystem(vols),
			rardecode.MaxDictionarySize(maxDictBytes),
			rardecode.BufferSize(rarReadBuffer))
		if err != nil {
			return nil, err
		}

		return fastRAR{rc}, nil
	}

	rc, err := upstream.OpenReader(name,
		upstream.FileSystem(vols),
		upstream.MaxDictionarySize(maxDictBytes))
	if err != nil {
		return nil, err
	}

	return plainRAR{rc}, nil
}

// rar extracts a RAR archive, single or multi-volume, and returns the
// volumes it read. Volumes are opened through the work directory's root,
// and a .partN.rar set's volumes are found by number (see rarVolumes).
func (x *extractor) rar(name string) ([]string, error) {
	vols, err := newRARVolumes(x.fsys, x.files, name)
	if err != nil {
		return nil, err
	}

	rc, err := x.openRAR(name, vols)
	if err != nil {
		return nil, rarError(err)
	}

	defer func() { _ = rc.Close() }()

	for {
		h, err := rc.next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, rarError(err)
		}

		if err := x.count(); err != nil {
			return nil, err
		}

		switch {
		case h.encrypted:
			return nil, errEncrypted
		case h.link:
			x.skip(h.name, "link")
		case h.dir:
			err = x.mkdir(h.name)
		case !h.regular:
			x.skip(h.name, "not a regular file")
		default:
			err = x.create(h.name, rc)
		}

		if err != nil {
			return nil, rarError(err)
		}
	}

	if x.fastRAR {
		x.paths.Used(fast.RARFast.String(), "")
	}

	// rc.Volumes() names what rardecode asked for, such as part10.rar,
	// not the files that answered.
	return vols.opened, nil
}

// rarError maps the errors of both decoders to the ones classify knows.
func rarError(err error) error {
	switch {
	case errors.Is(err, rardecode.ErrArchiveEncrypted),
		errors.Is(err, rardecode.ErrArchivedFileEncrypted),
		errors.Is(err, rardecode.ErrBadPassword),
		errors.Is(err, upstream.ErrArchiveEncrypted),
		errors.Is(err, upstream.ErrArchivedFileEncrypted),
		errors.Is(err, upstream.ErrBadPassword):
		return errEncrypted
	case errors.Is(err, rardecode.ErrMultiVolume), errors.Is(err, upstream.ErrMultiVolume):
		return errors.Join(err, errMissingVolume)
	}

	return err
}
