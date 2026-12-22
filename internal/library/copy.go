package library

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
)

// How a file's bytes get into a library when a rename or a hard link cannot
// do it: a ladder of copy methods, cheapest first. Each rung either
// finishes the file or leaves the next one to carry on from the byte it
// reached, so a method the kernel or the file system lacks costs one failed
// call. The last rung is a plain read and write loop that works anywhere,
// and it alone decides when the download's end has been reached.
//
//	clone            the file systems share the blocks; nothing is copied
//	                 (FICLONE on Linux, clonefile on macOS)
//	copy_file_range  the file system or the file server copies (Linux)
//	sendfile         the kernel copies between its own buffers (Linux)
//	read-write       this process copies through a pooled buffer
//
// Every rung checks for cancellation at least once per kernelChunk.

const (
	// copyBufSize is the read and write buffer. Sizes from 32 KiB to 4 MiB
	// measured alike; a megabyte keeps the system calls few and
	// cancellation prompt on the slowest disk.
	copyBufSize = 1 << 20
	// kernelChunk is how much one kernel copy call is asked to move. The
	// call cannot be interrupted, so the chunk bounds how long a cancelled
	// import keeps going: under a second at 10 MB/s.
	kernelChunk = 8 << 20
)

// Names of the rungs every platform has, as copyFile reports them.
const (
	rungClone     = "clone"
	rungReadWrite = "read-write"
)

// preallocMin is the smallest copy worth preparing the files for.
const preallocMin = 1 << 20

// copyBufs holds the read and write buffers. Tests swap it for a pool of
// another size.
var copyBufs = bufPool(copyBufSize)

// bufPool returns a pool of buffers of size bytes.
func bufPool(size int) *sync.Pool {
	return &sync.Pool{New: func() any {
		b := make([]byte, size)

		return &b
	}}
}

// copyState is one copy in progress.
type copyState struct {
	in, out *os.File
	// off is how many bytes have been copied. Both files continue there.
	off int64
	// size is the download's size when the copy began. Kernel rungs copy up
	// to it; the read and write loop then runs to the real end.
	size int64
	// prepared is set once the destination was readied for a copy that
	// writes every byte.
	prepared bool
}

// rung is one way of copying. It carries on from c.off and advances it by
// what it copied. A nil result means it reached c.size; any other, that the
// next rung should carry on.
type rung struct {
	name string
	run  func(ctx context.Context, c *copyState) error
}

// copyFile copies in, from its start to its end, into out, which must be
// new and empty. It returns the rungs that moved bytes, joined by "+". The
// copy is not synced.
func copyFile(ctx context.Context, out, in *os.File) (string, error) {
	c := &copyState{in: in, out: out}

	var used []string

	// Kernel copies are for regular files with something in them. A size of
	// zero may also be a file that does not know its size.
	if fi, err := in.Stat(); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
		c.size = fi.Size()

		for _, r := range kernelRungs {
			if err := ctx.Err(); err != nil {
				return strings.Join(used, "+"), err
			}

			before := c.off

			err := r.run(ctx, c)
			if c.off > before {
				used = append(used, r.name)
			}

			if err == nil {
				break
			}

			if err := ctx.Err(); err != nil {
				return strings.Join(used, "+"), err
			}

			// Anything else, unsupported or not, is left to the next rung:
			// it carries on from c.off, and the last rung reports whatever
			// is really wrong with either file.
		}
	}

	before := c.off

	err := readWrite(ctx, c)
	if c.off > before {
		used = append(used, rungReadWrite)
	}

	return strings.Join(used, "+"), err
}

// readWrite copies from c.off to the end of the download through a pooled
// buffer. It is the rung that works everywhere, and the one that finds the
// end of the file: after a kernel rung it reads once and copies nothing.
func readWrite(ctx context.Context, c *copyState) error {
	if c.off > 0 {
		// Only regular files get this far with bytes already copied.
		if _, err := c.in.Seek(c.off, io.SeekStart); err != nil {
			return err
		}

		if _, err := c.out.Seek(c.off, io.SeekStart); err != nil {
			return err
		}
	}

	if c.off >= c.size && c.size > 0 {
		// A kernel rung copied the whole size. Finding the end takes one
		// small read, not a megabyte from the pool.
		var probe [512]byte

		if done, err := c.step(probe[:]); done || err != nil {
			return err
		}
	}

	c.prepare()

	bp, _ := copyBufs.Get().(*[]byte)
	defer copyBufs.Put(bp)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		if done, err := c.step(*bp); done || err != nil {
			return err
		}
	}
}

// step reads once into buf and writes what it read. It reports whether the
// end of the download was reached.
func (c *copyState) step(buf []byte) (bool, error) {
	n, err := c.in.Read(buf)
	if n > 0 {
		if _, werr := c.out.Write(buf[:n]); werr != nil {
			return false, werr
		}

		c.off += int64(n)
	}

	if errors.Is(err, io.EOF) {
		return true, nil
	}

	return false, err
}

// prepare readies both files, once, for a copy that writes every remaining
// byte. Small copies are not worth it.
func (c *copyState) prepare() {
	if c.prepared || c.size-c.off < preallocMin {
		return
	}

	c.prepared = true

	prepareFiles(c)
}

// hooks are the steps of a copy that tests replace, to force a path or a
// failure or to look at the folder between two steps.
var hooks = struct {
	// cloneNew makes name in d a clone of in, sharing its blocks. The name
	// must not exist. It fails where the platform or the file system has no
	// such call.
	cloneNew func(in *os.File, d *folder, name string) error
	// syncFile flushes a finished copy to the disk.
	syncFile func(f *os.File) error
}{
	cloneNew: cloneNew,
	syncFile: func(f *os.File) error { return f.Sync() },
}
