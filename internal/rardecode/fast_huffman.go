package rardecode

// search decodes the symbol at the top of v, the next maxCodeLength bits
// of input, when the quick table has no entry for them: the search
// readSym makes for a code longer than quickbits. It returns the symbol
// and the length of its code, and false where readSym fails.
func (h *huffmanDecoder) search(v uint16) (sym, bits uint, ok bool) {
	b := h.min
	for ; b < maxCodeLength; b++ {
		if v < h.limit[b] {
			break
		}
	}

	if b == 0 {
		return 0, 0, false
	}

	dist := v - h.limit[b-1]
	dist >>= maxCodeLength - b

	pos := int(h.pos[b]) + int(dist)
	if pos >= len(h.symbol) {
		return 0, 0, false
	}

	return uint(h.symbol[pos]), uint(b), true
}
