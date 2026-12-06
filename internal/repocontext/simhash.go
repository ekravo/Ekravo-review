package repocontext

import (
	"hash/fnv"
)

// SimHash produces a 64-bit locality-sensitive hash. Similar function bodies
// land within a small Hamming distance, which is enough to surface an existing
// implementation without an embedding service.
func SimHash(text string) uint64 {
	return simHashBytes([]byte(text))
}

// simHashBytes is SimHash over raw source. It hashes the token bytes in place
// so indexing a repository does not copy every symbol body into a string.
func simHashBytes(src []byte) uint64 {
	var v [64]int
	h := fnv.New64a()
	var tok []byte

	add := func() {
		if len(tok) == 0 {
			return
		}
		h.Reset()
		_, _ = h.Write(tok)
		sum := h.Sum64()
		for i := 0; i < 64; i++ {
			if sum&(1<<uint(i)) != 0 {
				v[i]++
			} else {
				v[i]--
			}
		}
		tok = tok[:0]
	}

	for i := 0; i < len(src); i++ {
		c := src[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			tok = append(tok, c)
			continue
		}
		add()
	}
	add()

	var out uint64
	for i := 0; i < 64; i++ {
		if v[i] > 0 {
			out |= 1 << uint(i)
		}
	}
	return out
}

// Hamming returns the number of differing bits.
func Hamming(a, b uint64) int {
	x := a ^ b
	n := 0
	for x != 0 {
		x &= x - 1
		n++
	}
	return n
}
