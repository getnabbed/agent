package usenet

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

// FuzzArticle compares every kernel with the reference on arbitrary
// streams. The seed corpus is a set of generated articles.
func FuzzArticle(f *testing.F) {
	for i := range 40 {
		f.Add(genArticle(rand.New(rand.NewPCG(99, uint64(i)))), uint64(i))
	}

	f.Add(wireArticle("f.bin", 300, 1, bytes.Repeat([]byte("yEnc "), 60), 1, 1, 128), uint64(0))
	f.Add([]byte("=ybegin size=3 name=a\r\n..=y\r\n=yend size=3\r\n.\r\n"), uint64(1))

	f.Fuzz(func(t *testing.T, stream []byte, seed uint64) {
		if len(stream) > 1<<16 {
			return
		}

		checkStream(t, rand.New(rand.NewPCG(seed, 1)), stream)
	})
}

// FuzzKernel checks the kernel contract on arbitrary data lines.
func FuzzKernel(f *testing.F) {
	for i := range 40 {
		rng := rand.New(rand.NewPCG(98, uint64(i)))
		f.Add(genSoup(rng, nil, 20+rng.IntN(300), []int{0, 2, 10, 40}[i%4]), uint16(i))
	}

	f.Fuzz(func(t *testing.T, src []byte, at uint16) {
		if len(src) < 2 {
			return
		}

		pos := 2 + int(at)%(len(src)-1)

		for _, k := range kernels {
			checkKernel(t, k, src, pos)
		}
	})
}

// FuzzHeaderValue compares the map-free header lookup with headerKV.
func FuzzHeaderValue(f *testing.F) {
	f.Add("part=1 total=9 line=128 size=500 name=a file.bin")
	f.Add(" size=5 part=1 pcrc32=DEADBEEF crc32=0")
	f.Add("NAME=x name= y  SIZE=1 s\u0130ze=2")

	f.Fuzz(func(t *testing.T, s string) {
		kv := headerKV(s)

		for _, key := range []string{"name", "size", "begin", "end", "pcrc32", "crc32"} {
			want, wantOK := kv[key]
			got, ok := headerValue([]byte(s), key)

			if ok != wantOK || string(got) != want {
				t.Fatalf("headerValue(%q, %q) = %q, %v; headerKV gives %q, %v", s, key, got, ok, want, wantOK)
			}
		}
	})
}
