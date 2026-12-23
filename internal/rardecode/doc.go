// Package rardecode reads RAR archives. It is a copy of
// github.com/nwaples/rardecode/v2 at v2.4.6 (BSD 2-clause, see LICENSE)
// with faster decoding of compressed files and with faults in its
// handling of filters put right. Its exported names are upstream's. An
// archive upstream reads gives the same bytes here, and the archives
// upstream refuses that are read here are listed below.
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
//
// Files named fast_*.go and this file are new; the rest is upstream's
// with the changes above. Two package variables let the tests compare
// with the upstream module on the same input: fastDecode turns the new
// loops off, and upstreamFilterPositions places filters as upstream
// does, faults included.
package rardecode
