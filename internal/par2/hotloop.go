package par2

import (
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.

	"github.com/getnabbed/agent/internal/hotloop"
)

// Probes returns the implementations of this package's hot loops that the
// processor can run, for bench/armcheck to time: the multiply-and-add of
// repair, one buffer at a time and as repair does it, and MD5 on one
// stream and on several side by side. The ones marked selected are those
// Configure last chose.
func Probes() []hotloop.Probe {
	var ps []hotloop.Probe

	seed := uint32(1)
	random := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			seed = seed*1664525 + 1013904223
			b[i] = byte(seed >> 24)
		}

		return b
	}

	// One buffer times a constant into another, both in the first-level
	// cache.
	const region = 8 << 10

	src, dst := random(region), random(region)

	for _, k := range kernels {
		var t tables

		ps = append(ps, hotloop.Probe{
			Loop: "gf16 multiply-add, one 8 KiB buffer", Kernel: k.name, Selected: k == active, Bytes: 16 * region,
			Run: func() {
				for c := range 16 {
					mulAddRegion(k, dst, src, uint16(0x1234+257*c), &t)
				}
			},
		})
	}

	// Sixteen slices into 28 accumulators, as a set that lost 2% of its
	// slices is repaired, on one goroutine. The bytes are those multiplied.
	const (
		width   = 128 << 10
		inputs  = 16
		outputs = 28
	)

	ins := make([][]byte, inputs)
	for i := range ins {
		ins[i] = random(width)
	}

	coef := make([]uint16, inputs*outputs)
	for i := range coef {
		coef[i] = uint16(2 + 40503*i)
	}

	acc := make([]byte, outputs*width)

	for _, k := range kernels {
		c := &combiner{k: k, workers: 1, table: tableSize(k, inputs, outputs)}
		g := &grid{data: acc, rows: outputs, width: width, tile: tileSize(k, outputs)}

		ps = append(ps, hotloop.Probe{
			Loop: "gf16 repair, 16 slices into 28", Kernel: k.name, Selected: k == active, Bytes: width * inputs * outputs,
			Note: "bytes multiplied",
			Run:  func() { _ = c.combine(context.Background(), g, source{bufs: ins}, coef, false) },
		})
	}

	const stream = 256 << 10

	data := random(md5Lanes * stream)
	ms := make([]*md5Stream, md5Lanes)
	parts := make([][]byte, md5Lanes)

	for i := range ms {
		ms[i] = &md5Stream{}
		parts[i] = data[i*stream:][:stream]
	}

	reset := func(n int) {
		for _, m := range ms[:n] {
			m.reset()
		}
	}

	ps = append(ps,
		hotloop.Probe{
			Loop: "md5", Kernel: "crypto/md5, one stream", Selected: !md5Paired, Bytes: stream,
			Run: func() { md5.Sum(parts[0]) }, //nolint:gosec // see import
		},
		hotloop.Probe{
			Loop: "md5", Kernel: "one stream", Bytes: stream,
			Run: func() {
				reset(1)
				ms[0].write(parts[0])
			},
		})

	if hasMD5Block2 {
		ps = append(ps, hotloop.Probe{
			Loop: "md5", Kernel: "two streams side by side", Selected: md5Paired && !md5Wide, Bytes: 2 * stream, Note: "bytes of both streams",
			Run: func() {
				reset(2)
				md5Write2(ms[0], parts[0], ms[1], parts[1])
			},
		})
	}

	if hasMD5Block2 && md5WideCPU {
		ps = append(ps, hotloop.Probe{
			Loop: "md5", Kernel: "sixteen streams side by side", Selected: md5Wide, Bytes: md5Lanes * stream, Note: "bytes of all streams",
			Run: func() {
				reset(md5Lanes)
				md5WriteMany(ms, parts)
			},
		})
	}

	return ps
}
