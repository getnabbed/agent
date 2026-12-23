package main

import (
	"crypto/aes"
	"crypto/cipher"
	"hash/crc32"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/getnabbed/agent/internal/hotloop"
)

// own returns the loops armcheck times that are not the agent's own code
// but bound what it can do: the checksum of every article, plain copying
// in and out of the caches, and the two ciphers a news server may pick for
// TLS. The agent has no say in the cipher beyond what crypto/tls offers,
// and on a processor without AES instructions the two differ several
// times over.
func own() []hotloop.Probe {
	seed := uint32(3)
	random := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			seed = seed*1664525 + 1013904223
			b[i] = byte(seed >> 24)
		}

		return b
	}

	part := random(716800)

	// A copy of the table is not the table crc32 knows, so Update takes
	// its byte-at-a-time path: what a processor without CRC instructions
	// would be near to.
	bytewise := *crc32.IEEETable

	const (
		small = 16 << 10
		large = 32 << 20
	)

	a, b := random(small), make([]byte, small)
	c, d := random(large), make([]byte, large)

	ps := []hotloop.Probe{
		{Loop: "crc32 of a part", Kernel: "hash/crc32", Selected: true, Bytes: int64(len(part)), Run: func() { crc32.ChecksumIEEE(part) }},
		{Loop: "crc32 of a part", Kernel: "table, a byte at a time", Bytes: int64(len(part)), Run: func() { crc32.Update(0, &bytewise, part) }},
		{Loop: "copy", Kernel: "16 KiB, in the cache", Bytes: 64 * small, Run: func() {
			for range 64 {
				copy(b, a)
			}
		}},
		{Loop: "copy", Kernel: "32 MiB, through memory", Bytes: large, Run: func() { copy(d, c) }},
	}

	// One TLS record of 16 KiB, opened as crypto/tls opens it.
	key, nonce, record := random(32), random(12), random(16<<10)

	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}

	chacha, err := chacha20poly1305.New(key)
	if err != nil {
		panic(err)
	}

	for _, s := range []struct {
		name string
		aead cipher.AEAD
	}{{"AES-256-GCM", gcm}, {"ChaCha20-Poly1305", chacha}} {
		sealed := s.aead.Seal(nil, nonce, record, nil)
		plain := make([]byte, 0, len(record))

		ps = append(ps, hotloop.Probe{
			Loop: "tls record, decrypt", Kernel: s.name, Bytes: int64(len(record)), Note: "crypto/tls prefers ChaCha20 where AES has no instructions; the server decides",
			Run: func() {
				if _, err := s.aead.Open(plain, nonce, sealed, nil); err != nil {
					panic(err)
				}
			},
		})
	}

	return ps
}
