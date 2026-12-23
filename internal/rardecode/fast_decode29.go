package rardecode

import "encoding/binary"

// fastMatch29 is the longest match a RAR 3 symbol can stand for: the
// longest length code, its extra bits, and the two bytes long offsets add.
const fastMatch29 = 224 + 3 + 31 + 2

// fillFast decodes symbols into the window like fill, for as long as
// nothing special can happen within one symbol; see decoder50.fillFast.
// A RAR 3 block has no length, so only the input buffer and the window
// bound the loop. It stops in front of an end of block, a filter, a code
// the tables do not hold and a match the generic copy must make, with
// nothing of that symbol taken.
func (d *lz29Decoder) fillFast(dr *decodeReader) {
	br := d.br

	in := br.in
	if in == nil {
		return
	}

	if in.n-in.i < fastRefill {
		in.more()
	}

	buf := in.buf[:in.n]
	pos0 := in.i
	limit := len(buf) - fastInput

	if pos0 > limit {
		return
	}

	// The loop indexes the quick tables with constant shifts.
	if d.mainDecoder.quickbits != maxQuickBits || d.offsetDecoder.quickbits != smallQuickBits ||
		d.lowOffsetDecoder.quickbits != smallQuickBits || d.lengthDecoder.quickbits != smallQuickBits {
		return
	}

	win := dr.win
	size := len(win)
	w := dr.w
	wlimit := size - fastMatch29 - fastSlack

	nbits := uint(br.n)

	var bb uint64
	if nbits > 0 {
		bb = uint64(br.v) << (64 - nbits)
	}

	pos := pos0
	hist := d.offset
	last := d.length
	low, lowRepeats := d.lowOffset, d.lowOffsetRepeats
	moved := false

	mainQ := &d.mainDecoder.quick
	offQ := &d.offsetDecoder.quick
	lowQ := &d.lowOffsetDecoder.quick
	lenQ := &d.lengthDecoder.quick

symbols:
	for pos <= limit && w <= wlimit {
		bb |= binary.BigEndian.Uint64(buf[pos:]) >> (nbits & 63)
		pos += int((63 - nbits) >> 3)
		nbits |= 56

		e := uint(mainQ[bb>>(64-maxQuickBits)])

		// Literals with a quick code, as many as the bits in hand hold.
		for e-1 < 256<<4-1 {
			win[w] = byte(e >> 4)
			w++
			bb <<= e & 15
			nbits -= e & 15

			if nbits < maxQuickBits {
				moved = true
				continue symbols
			}

			e = uint(mainQ[bb>>(64-maxQuickBits)])
		}

		// Anything else may need as many bits as a refill gives.
		if nbits < 56 {
			moved = true
			continue
		}

		// Where this symbol starts, to return to if it is not for this loop.
		bb0, nbits0, pos1 := bb, nbits, pos

		var sym uint

		if e != 0 {
			sym = e >> 4
			bb <<= e & 15
			nbits -= e & 15
		} else {
			s, n, ok := d.mainDecoder.search(uint16(bb >> 49))
			if !ok {
				bb, nbits, pos = bb0, nbits0, pos1
				break
			}

			sym = s
			bb <<= n
			nbits -= n
		}

		if sym < 256 {
			win[w] = byte(sym)
			w++
			moved = true

			continue
		}

		var length, offset int

		newLow, newRepeats := low, lowRepeats

		switch {
		case sym >= 271:
			i := sym - 271
			length = lengthBase[i] + 3

			if n := uint(lengthExtraBits[i]); n > 0 {
				length += int(bb >> ((64 - n) & 63))
				bb <<= n
				nbits -= n
			}

			var slot uint

			if e := uint(offQ[bb>>(64-smallQuickBits)]); e != 0 {
				slot = e >> 4
				bb <<= e & 15
				nbits -= e & 15
			} else {
				s, n, ok := d.offsetDecoder.search(uint16(bb >> 49))
				if !ok {
					bb, nbits, pos = bb0, nbits0, pos1
					break symbols
				}

				slot = s
				bb <<= n
				nbits -= n
			}

			bb |= binary.BigEndian.Uint64(buf[pos:]) >> (nbits & 63)
			pos += int((63 - nbits) >> 3)
			nbits |= 56

			offset = offsetBase[slot] + 1

			switch n := uint(offsetExtraBits[slot]); {
			case n >= 4:
				if n > 4 {
					n -= 4
					offset += int(bb>>((64-n)&63)) << 4
					bb <<= n
					nbits -= n
				}

				if newRepeats > 0 {
					newRepeats--
					offset += newLow

					break
				}

				var s uint

				if e := uint(lowQ[bb>>(64-smallQuickBits)]); e != 0 {
					s = e >> 4
					bb <<= e & 15
					nbits -= e & 15
				} else {
					var (
						n  uint
						ok bool
					)

					s, n, ok = d.lowOffsetDecoder.search(uint16(bb >> 49))
					if !ok {
						bb, nbits, pos = bb0, nbits0, pos1
						break symbols
					}

					bb <<= n
					nbits -= n
				}

				if s == 16 {
					newRepeats = 15
					offset += newLow
				} else {
					offset += int(s)
					newLow = int(s)
				}
			case n > 0:
				offset += int(bb >> ((64 - n) & 63))
				bb <<= n
				nbits -= n
			}

			if offset >= 0x2000 {
				length++

				if offset >= 0x40000 {
					length++
				}
			}
		case sym >= 263:
			i := sym - 263
			n := uint(shortOffsetExtraBits[i])
			offset = shortOffsetBase[i] + 1 + int(bb>>((64-n)&63))
			bb <<= n
			nbits -= n
			length = 2
		case sym >= 259:
			var s uint

			if e := uint(lenQ[bb>>(64-smallQuickBits)]); e != 0 {
				s = e >> 4
				bb <<= e & 15
				nbits -= e & 15
			} else {
				var (
					n  uint
					ok bool
				)

				s, n, ok = d.lengthDecoder.search(uint16(bb >> 49))
				if !ok {
					bb, nbits, pos = bb0, nbits0, pos1
					break symbols
				}

				bb <<= n
				nbits -= n
			}

			length = lengthBase[s] + 2

			if n := uint(lengthExtraBits[s]); n > 0 {
				length += int(bb >> ((64 - n) & 63))
				bb <<= n
				nbits -= n
			}

			offset = hist[sym-259]
		case sym == 258:
			length, offset = last, hist[0]
		default:
			// The end of the block, or a filter.
			bb, nbits, pos = bb0, nbits0, pos1
			break symbols
		}

		// The match must lie in the window as it is, whole: the generic
		// copy handles the others.
		src := w - offset
		if src < 0 {
			src += size
		}

		if offset <= 0 || src < 0 || src+length > size || length > fastMatch29 {
			bb, nbits, pos = bb0, nbits0, pos1
			break
		}

		switch {
		case sym >= 263:
			hist[3], hist[2], hist[1], hist[0] = hist[2], hist[1], hist[0], offset
		case sym >= 259:
			copy(hist[1:sym-259+1], hist[:sym-259])
			hist[0] = offset
		}

		last = length
		low, lowRepeats = newLow, newRepeats
		moved = true

		if w-src >= 8 {
			// The common case, here to spare the call: whole words, then
			// the rest merged into the word that is there.
			n := length
			for ; n >= 8; n -= 8 {
				binary.LittleEndian.PutUint64(win[w:], binary.LittleEndian.Uint64(win[src:]))
				w += 8
				src += 8
			}

			if n > 0 {
				m := uint64(1)<<(uint(n)*8) - 1
				binary.LittleEndian.PutUint64(win[w:],
					binary.LittleEndian.Uint64(win[src:])&m|binary.LittleEndian.Uint64(win[w:])&^m)
				w += n
			}

			continue
		}

		copyMatch(win, w, src, length)
		w += length
	}

	if !moved {
		return
	}

	// Whole bytes left in the bit buffer go back to the input, as far as
	// this run took them from it.
	back := min(int(nbits>>3), pos-pos0)
	pos -= back
	nbits -= uint(back) << 3

	br.v = 0
	if nbits > 0 {
		br.v = int(bb >> (64 - nbits))
	}

	br.n = uint8(nbits)
	in.i = pos

	d.offset = hist
	d.length = last
	d.lowOffset, d.lowOffsetRepeats = low, lowRepeats
	dr.w = w
}
