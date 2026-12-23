package rardecode

import (
	"strings"
	"unicode/utf8"
)

// rar on Unix converts a file's name to Unicode by the locale it runs
// in. A byte it cannot convert, which under the POSIX locale is every
// byte over 0x7f, it stores as the private use character U+E000 plus
// the byte, and it puts U+FFFE once in the name, before the first of
// them, to say that it did. So a name that is UTF-8 on disk, archived by
// a rar started without a UTF-8 locale (from cron, say), is stored as
// "a\ufffe\ue0c3\ue0a9.mkv" for "aé.mkv". unrar puts the bytes back
// when it extracts, and so does restoreName. rar 5.00 and later do this
// in both formats; rar 4 only for bytes that are not UTF-8.
//
// Found by archiving names with rar 4.00 to 7.00 under the POSIX locale
// and comparing what unrar lists (the stored name) with what it writes.
const (
	// nameMarker says that a name has bytes stored as characters.
	nameMarker = '\uFFFE'
	// nameByteBase is added to a byte to make its character.
	nameByteBase = 0xE000
)

// upstreamNames makes names come out as upstream v2.4.6 gives them:
// with the marker and the private use characters of a name rar could not
// convert, and with the end of such a name cut off in a RAR 4 header
// (decodeName). Only tests set it.
var upstreamNames = false

// restoreName returns the name with the bytes rar stored as characters
// put back, when the name has the marker and the result is UTF-8. A
// name whose bytes are in another encoding is left as stored: unrar
// would write those bytes for a name, and the caller wants UTF-8.
func restoreName(name string) string {
	if upstreamNames || !strings.ContainsRune(name, nameMarker) {
		return name
	}

	out := make([]byte, 0, len(name))

	for _, r := range name {
		switch {
		case r == nameMarker:
		case r >= nameByteBase+0x80 && r <= nameByteBase+0xff:
			out = append(out, byte(r-nameByteBase))
		default:
			out = utf8.AppendRune(out, r)
		}
	}

	if !utf8.Valid(out) {
		return name
	}

	return string(out)
}
