// Package rardecode reads RAR archives. It is a copy of
// github.com/nwaples/rardecode/v2 at v2.4.6 (BSD 2-clause, see LICENSE)
// with faster decoding of compressed files, and with faults put right in
// its handling of filters, in its file system and in its readers. Its
// exported names are upstream's. An archive upstream reads gives the same
// bytes here, with the one exception below. The archives upstream refuses
// that are read here are listed below, and so are the one kind of file
// name that is returned differently and what the file system and the
// readers do that upstream's do not.
//
// The differences from upstream in how packed data is decoded, which
// change the speed and nothing else:
//
//   - Decoders read packed data through a buffer of their own (input, in
//     fast_input.go) and not a byte at a time through the readers under
//     them. bit_reader.go, decode20.go and decode29.go changed to use it.
//   - huffmanDecoder keeps a second quick table, quick, that packs each
//     entry of quicksym and quicklen into one word (huffman.go).
//   - The RAR 5 and RAR 3 LZ decoders (decode50.go, decode29_lz.go) first
//     run a loop over whole symbols (fillFast, in fast_decode50.go and
//     fast_decode29.go) that takes bits from a 64-bit buffer, looks codes
//     up in the packed table, and copies matches in words (fast_copy.go).
//     The loop only handles symbols that lie wholly inside the buffered
//     input, the current block and the window. Every other symbol, and
//     everything that is not a literal or a match, is decoded by
//     upstream's code, unchanged.
//
// The differences in what is read. Each is an archive that rar writes
// and unrar reads, and that upstream fails on:
//
//   - A filter queued while the window is filled for the rest of the
//     block of the filter before it, a block that lies across the end of
//     the window. Upstream fails with ErrInvalidFilter or, more rarely,
//     a wrong checksum. Solid archives of files that rar filters (x86
//     code, tables, sound, pictures) larger than the dictionary do this
//     (decodeReader.queueFilter, bufBytes).
//   - A filter queued for a block that starts a window or more past the
//     data not yet read out. Upstream runs it a window early and the
//     checksum fails. Archives by rar 3.00 to 4.11 do this, solid or
//     not, where filtered data follows a window of data without filters
//     (decodeReader.queueFilter).
//   - More than 8192 filters in one window. Upstream fills the window
//     before it runs any filter and fails with ErrTooManyFilters. A RAR
//     5 file of data that changes kind every few KiB, 40 MiB of it and
//     a dictionary as large, does this. The RAR 5 decoder now stops
//     filling when 4096 wait, and the reader runs them
//     (decodeReader.filtersWaiting).
//
// And one archive that upstream reads and this package refuses, as
// unrar does: a RAR 5 file with a BLAKE2sp hash (rar -htb) whose bytes
// do not have that hash. Such a file has no CRC32, and upstream passes
// over the hash, so it checks nothing; here ErrBadFileChecksum is
// returned at the end of the file (parseFileHashRecord, blake2sp.go).
//
// Names differ from upstream's in one case: a name that rar on Unix
// could not convert to Unicode, because it ran without a UTF-8 locale,
// is stored with its bytes as private use characters. Upstream returns
// it so, and in a RAR 4 header without its last character; here the
// bytes are put back when they are UTF-8, as unrar does (names.go).
//
// The differences in the file system OpenFS returns and in the files it
// opens (fs.go, reader.go), where upstream does not keep to what io/fs
// and io ask:
//
//   - ReadLink of a directory the archive has no entry for, as the root
//     always is and the parent of a file archived without its directory,
//     returns a *fs.PathError of fs.ErrInvalid, as it does for a file
//     that is not a link. Upstream panics.
//   - A Read into a slice of no length returns 0 and nil. On a stored
//     file upstream never returns from one, from Reader.Read as from a
//     file of the file system (packedFileReader.Read).
//   - Seek moves the count of bytes read along with the packed data.
//     A file of the file system has Seek when it is stored, not
//     encrypted, and has no checksum left to check: with SkipCheck, or
//     once it has been read to its end. Upstream leaves the count where
//     it was, so a seek from the current place lands elsewhere, and a
//     read after a seek ends short of the end of the file or fails with
//     ErrShortFile (limitedReadSeeker.Seek).
//   - ReadDir(n) of an open directory returns at most n entries when
//     n > 0 and io.EOF once none are left, and the entries not yet
//     returned when n <= 0. Upstream returns every entry whatever n is,
//     the same ones again when n <= 0, and never io.EOF, so reading a
//     directory until io.EOF does not end (dirFile.ReadDir).
//
// Files named fast_*.go, blake2sp.go, names.go, fs_test.go and this file
// are new; the rest is upstream's with the changes above. Four package
// variables let the tests compare with the upstream module on the same
// input: fastDecode turns the new loops off, upstreamFilterPositions
// places filters as upstream does, faults included, upstreamSkipsHash
// passes over the BLAKE2sp hash, and upstreamNames leaves names as stored.
package rardecode
