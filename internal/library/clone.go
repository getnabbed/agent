package library

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// A clone under a new name (clonefile on macOS) is the one copy this
// package cannot create and hold open in a single step. The system call
// makes the file by name and returns no descriptor, so the file has to be
// opened by that name afterwards. In a folder that someone else can write
// to, the name can be given to another file in between: a hard link to a
// file of this user's, say, which would then get the library's mode and be
// renamed into the library for all to read. Nothing the opened file shows
// proves it is the clone; a file of the same size, owner and link count
// looks the same.
//
// So the clone is never made in the library. It is made beside the
// download, and only if that folder is this user's alone, checked on the
// open folder: owned by this user and writable by nobody else. No one else
// can then name, rename or remove anything in it, wherever its path leads
// later, because everything is done through the open folder. The finished
// clone is renamed straight from there to its name in the library, which
// is one atomic step. The checks of cloneFacts on the opened file remain
// as a second line.
//
// A clone shares a file system with its download, not with the library, so
// one is made only when the library is on that file system too; a clone
// that could not be renamed into place would be no use. Should the rename
// fail all the same, the clone is removed and the file is copied the
// ordinary way (see copyIntoBy).
//
// Using the download's folder asks for no new trust. Whoever can change
// that folder can already swap the download itself, which is opened, and
// in a move given its mode, by path. That also covers what the mode bits
// do not show, such as an access control list.
//
// Where the folder is not this user's alone, or the platform cannot tell,
// there is no clone: the copy is created exclusively in the library, as
// every other copy is.
//
// A run that dies between the clone and the rename leaves the clone beside
// the download, under a partial copy's name. The next import of that
// download removes it before it does anything else there, whether or not
// it can clone this time.

// errNotTheClone means the file found at a clone's name cannot be shown to
// be the clone.
var errNotTheClone = errors.New("not the clone")

// cloneBeside makes a clone of the download in, whose path is src, beside
// it, and opens the clone for writing. The clone is to be renamed into the
// folder to. It returns nil where no clone can be made safely, usefully or
// at all; nothing is left behind then, by this run or an earlier one.
func cloneBeside(in *os.File, src string, to *folder) *partial {
	if hooks.cloneNew == nil {
		return nil
	}

	root, err := os.OpenRoot(filepath.Dir(src))
	if err != nil {
		return nil
	}

	beside := &folder{root: root}
	base := filepath.Base(src)

	// Clones an earlier run left here, as after a crash. This comes before
	// the questions below: what was true of the folder then need not be now.
	beside.removePartials(base)

	part := beside.cloneOf(in, base, to)
	if part == nil {
		beside.close()
	}

	return part
}

// cloneOf makes a clone of in, a file called base, in d and opens it for
// writing. It returns nil unless d is this user's alone, the clone could be
// renamed into the folder to, and what it opened is the clone.
func (d *folder) cloneOf(in *os.File, base string, to *folder) *partial {
	if !d.alone() {
		return nil
	}

	// The clone will be on the download's file system.
	if fi, err := in.Stat(); err != nil || !onDeviceOf(fi, to) {
		return nil
	}

	tmp := partialName(base)
	if err := hooks.cloneNew(in, d, tmp); err != nil {
		return nil
	}

	out, err := d.openClone(tmp, in)
	if err != nil {
		_ = d.root.Remove(tmp)

		return nil
	}

	touch(out)

	return &partial{f: out, dir: d, name: tmp}
}

// onlyOwnerWrites reports whether a folder with this mode and owner is one
// in which only the user me can create, rename or remove names.
func onlyOwnerWrites(mode fs.FileMode, owner, me int) bool {
	return mode.IsDir() && owner == me && mode.Perm()&0o022 == 0
}

// openClone opens the clone just made at name in d. It fails unless what
// it opened passes the checks of cloneFacts. Nothing that is not a regular
// file is opened, so a pipe there cannot stall the import.
func (d *folder) openClone(name string, in *os.File) (*os.File, error) {
	before, err := d.root.Lstat(name)
	if err != nil {
		return nil, err
	}

	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", errNotTheClone, name)
	}

	out, err := d.root.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}

	facts, err := d.cloneFacts(out, name, before, in)
	if err == nil {
		err = facts.check()
	}

	if err != nil {
		_ = out.Close()

		return nil, err
	}

	return out, nil
}

// cloneFacts is what the file opened at a clone's name shows of itself.
type cloneFacts struct {
	// regular is set if it is a regular file.
	regular bool
	// named is set if the name held it before it was opened and holds it
	// still, itself and not a link to it.
	named bool
	// source is set if it is the download.
	source bool
	// owner is the user it belongs to, and me the user of this process.
	owner, me int
	// links is how many names it has.
	links uint64
	// size is its size, and want the download's.
	size, want int64
}

// cloneFacts gathers the facts of out, opened at name in d, where before
// is what the name held before the open and in is the download.
func (d *folder) cloneFacts(out *os.File, name string, before fs.FileInfo, in *os.File) (cloneFacts, error) {
	opened, err := out.Stat()
	if err != nil {
		return cloneFacts{}, err
	}

	after, err := d.root.Lstat(name)
	if err != nil {
		return cloneFacts{}, err
	}

	download, err := in.Stat()
	if err != nil {
		return cloneFacts{}, err
	}

	// The later count: a second name may have appeared since the open.
	owner, links, ok := ownerAndLinks(after)
	if !ok {
		return cloneFacts{}, fmt.Errorf("%w: no owner or link count for %s", errNotTheClone, name)
	}

	return cloneFacts{
		regular: opened.Mode().IsRegular() && after.Mode().IsRegular(),
		named:   os.SameFile(opened, before) && os.SameFile(opened, after),
		source:  os.SameFile(opened, download),
		owner:   owner,
		me:      os.Geteuid(),
		links:   links,
		size:    opened.Size(),
		want:    download.Size(),
	}, nil
}

// check fails unless the facts fit a clone this process just made: a
// regular file of its own under that one name, as large as the download
// and not the download. A link, a directory, a hard link to another file
// and a file of another size all fail. A file of this user's with one name
// and the right size passes, clone or not; that is why the folder must be
// this user's alone.
func (c cloneFacts) check() error {
	switch {
	case !c.regular:
		return fmt.Errorf("%w: not a regular file", errNotTheClone)
	case !c.named:
		return fmt.Errorf("%w: the name holds another file", errNotTheClone)
	case c.source:
		return fmt.Errorf("%w: it is the download itself", errNotTheClone)
	case c.owner != c.me:
		return fmt.Errorf("%w: it belongs to user %d", errNotTheClone, c.owner)
	case c.links != 1:
		return fmt.Errorf("%w: it has %d names", errNotTheClone, c.links)
	case c.size != c.want:
		return fmt.Errorf("%w: it holds %d bytes, the download %d", errNotTheClone, c.size, c.want)
	}

	return nil
}
