// Package rardecode reads RAR archives. It is a copy of
// github.com/nwaples/rardecode/v2 at v2.4.6 (BSD 2-clause, see LICENSE)
// with faster decoding of compressed files. What it reads, what it
// returns and its exported names are upstream's, but for the faults of
// its file system listed below; an archive either decoder accepts gives
// the same bytes from both, and one upstream refuses is refused here.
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
// The differences in the file system OpenFS returns (fs.go), where
// upstream does not keep to what io/fs asks:
//
//   - ReadLink of a directory the archive has no entry for, as the root
//     always is and the parent of a file archived without its directory,
//     returns a *fs.PathError of fs.ErrInvalid, as it does for a file
//     that is not a link. Upstream panics.
//
// Files named fast_*.go, fs_test.go and this file are new; the rest is
// upstream's with the changes above. The package variable fastDecode
// turns the new loops off, which the tests use to compare the two
// decoders on the same input, next to the upstream module itself.
package rardecode
