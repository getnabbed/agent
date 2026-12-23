// Package rardecode reads RAR archives. It is a copy of
// github.com/nwaples/rardecode/v2 at v2.4.6 (BSD 2-clause, see LICENSE)
// with faster decoding of compressed files. What it reads, what it
// returns and its exported names are upstream's, but for the faults in
// its file system and its readers listed below; an archive either
// decoder accepts gives the same bytes from both, and one upstream
// refuses is refused here.
//
// The differences from upstream in how packed data is decoded:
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
// Files named fast_*.go, fs_test.go and this file are new; the rest is
// upstream's with the changes above. The package variable fastDecode
// turns the new loops off, which the tests use to compare the two
// decoders on the same input, next to the upstream module itself.
package rardecode
