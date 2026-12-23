package rardecode

import "encoding/binary"

const (
	// fastMatch50 is the longest match a RAR 5 symbol can stand for: the
	// longest length slot plus the three bytes long offsets add.
	fastMatch50 = 0x1001 + 3
	// fastSlack is the room the fast loops keep in the window beyond the
	// longest match: the literals one fill of the bit buffer can hold, and
	// the word a match's last bytes are merged into.
	fastSlack = 72
	// fastBits50 is more than the bits one RAR 5 symbol can take: a main
	// code, 9 length bits, an offset code, 34 offset bits and a low
	// offset code.
	fastBits50 = 96
	// fastInput is how many bytes of input must be buffered ahead of a
	// symbol the fast loops start on: the symbol's bits and the eight
	// bytes each refill of the bit buffer loads.
	fastInput = 24
	// fastRefill is the amount of buffered input below which a fast loop
	// reads more before it starts.
	fastRefill = 4096
)

// fillFast decodes symbols into the window like fill, for as long as
// nothing special can happen within one symbol: the input buffer holds
// every bit the symbol can take, the block does not end within them, and
// the window has room for the longest match. Bits come from a 64-bit
// buffer filled eight bytes at a time, codes from the packed quick table,
// and matches are copied in words.
//
// Anything else is left to fill: the end of a block or of the input, the
// last bytes of the window, a filter, a code the tables do not hold, a
// match that reaches from before the start of the window or across its
// end. The loop stops in front of such a symbol with nothing of it taken,
// so fill decodes it exactly as it always did.
func (d *decoder50) fillFast(dr *decodeReader) {
	br := &d.br
	in := &br.in

	if in.n-in.i < fastRefill {
		in.more()
	}

	buf := in.buf[:in.n]
	pos0 := in.i
	limit := min(len(buf)-fastInput, pos0+(br.l-fastBits50)/8)

	if br.l < fastBits50 || pos0 > limit {
		return
	}

	win := dr.win
	size := len(win)
	w := dr.w
	wlimit := size - fastMatch50 - fastSlack

	nbits := uint(br.n)

	var bb uint64
	if nbits > 0 {
		bb = uint64(br.v) << (64 - nbits)
	}

	pos := pos0
	hist := d.offset
	last := d.length
	moved := false

	// The loop indexes the quick tables with constant shifts.
	if d.mainDecoder.quickbits != maxQuickBits || d.offsetDecoder.quickbits != smallQuickBits ||
		d.lowoffsetDecoder.quickbits != smallQuickBits || d.lengthDecoder.quickbits != smallQuickBits {
		return
	}

	mainQ := &d.mainDecoder.quick
	offQ := &d.offsetDecoder.quick
	lowQ := &d.lowoffsetDecoder.quick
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

		switch {
		case sym >= 262:
			slot := int(sym - 262)
			length = slot + 2

			if slot >= 8 {
				n := uint(slot/4 - 1)
				length = (4|(slot&3))<<n + 2

				if n > 0 {
					length += int(bb >> ((64 - n) & 63))
					bb <<= n
					nbits -= n
				}
			}

			var oslot int

			if e := uint(offQ[bb>>(64-smallQuickBits)]); e != 0 {
				oslot = int(e >> 4)
				bb <<= e & 15
				nbits -= e & 15
			} else {
				s, n, ok := d.offsetDecoder.search(uint16(bb >> 49))
				if !ok {
					bb, nbits, pos = bb0, nbits0, pos1
					break symbols
				}

				oslot = int(s)
				bb <<= n
				nbits -= n
			}

			bb |= binary.BigEndian.Uint64(buf[pos:]) >> (nbits & 63)
			pos += int((63 - nbits) >> 3)
			nbits |= 56

			offset = 1

			if oslot < 4 {
				offset += oslot
			} else {
				n := uint(oslot/2 - 1)
				offset += (2 | (oslot & 1)) << n

				if n >= 4 {
					n -= 4
					if n > 0 {
						offset += int(bb>>((64-n)&63)) << 4
						bb <<= n
						nbits -= n
					}

					if e := uint(lowQ[bb>>(64-smallQuickBits)]); e != 0 {
						offset += int(e >> 4)
						bb <<= e & 15
						nbits -= e & 15
					} else {
						s, n, ok := d.lowoffsetDecoder.search(uint16(bb >> 49))
						if !ok {
							bb, nbits, pos = bb0, nbits0, pos1
							break symbols
						}

						offset += int(s)
						bb <<= n
						nbits -= n
					}
				} else {
					offset += int(bb >> ((64 - n) & 63))
					bb <<= n
					nbits -= n
				}
			}

			if offset > 0x100 {
				length++

				if offset > 0x2000 {
					length++

					if offset > 0x40000 {
						length++
					}
				}
			}
		case sym >= 258:
			var slot int

			if e := uint(lenQ[bb>>(64-smallQuickBits)]); e != 0 {
				slot = int(e >> 4)
				bb <<= e & 15
				nbits -= e & 15
			} else {
				s, n, ok := d.lengthDecoder.search(uint16(bb >> 49))
				if !ok {
					bb, nbits, pos = bb0, nbits0, pos1
					break symbols
				}

				slot = int(s)
				bb <<= n
				nbits -= n
			}

			length = slot + 2

			if slot >= 8 {
				n := uint(slot/4 - 1)
				length = (4|(slot&3))<<n + 2

				if n > 0 {
					length += int(bb >> ((64 - n) & 63))
					bb <<= n
					nbits -= n
				}
			}

			offset = hist[sym-258]
		case sym == 257:
			length, offset = last, hist[0]
		default:
			// A filter.
			bb, nbits, pos = bb0, nbits0, pos1
			break symbols
		}

		// The match must lie in the window as it is, whole: the generic
		// copy handles the others.
		src := w - offset
		if src < 0 {
			src += size
		}

		if offset <= 0 || src < 0 || src+length > size || length > fastMatch50 {
			bb, nbits, pos = bb0, nbits0, pos1
			break
		}

		switch {
		case sym >= 262:
			hist[3], hist[2], hist[1], hist[0] = hist[2], hist[1], hist[0], offset
		case sym >= 258:
			copy(hist[1:sym-258+1], hist[:sym-258])
			hist[0] = offset
		}

		last = length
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
	br.l -= (pos - pos0) * 8
	in.i = pos

	d.offset = hist
	d.length = last
	dr.w = w
}
