package asgi

import (
	"math/rand/v2"
	"testing"
)

// TestChunkRing takes and gives back chunks in order, as a stream's sends and writes do,
// with a random number in flight: no two chunks out at once overlap, a chunk keeps what
// was copied into it until it is given back, and the ring grows, by replacement, to
// what is in flight, past which takes fail.
func TestChunkRing(t *testing.T) {
	const limit = 64 << 10
	var r chunkRing
	type out struct {
		b     []byte
		token uint32
		fill  byte
	}
	var fifo []out
	rng := rand.New(rand.NewPCG(1, 2))
	var failed, taken int
	for i := range 200000 {
		if len(fifo) > 0 && (rng.IntN(3) == 0 || len(fifo) > 2000) {
			c := fifo[0]
			fifo = fifo[1:]
			for _, x := range c.b {
				if x != c.fill {
					t.Fatalf("step %d: a chunk was overwritten while out", i)
				}
			}
			r.give(c.token)
			continue
		}
		n := 1 + rng.IntN(64)
		if rng.IntN(50) == 0 {
			n = 1 + rng.IntN(4096)
		}
		b, token, ok := r.take(n, limit)
		if !ok {
			failed++
			continue
		}
		taken++
		if len(b) != n || cap(b) != n || token == 0 {
			t.Fatalf("step %d: take(%d): len %d cap %d token %d", i, n, len(b), cap(b), token)
		}
		fill := byte(i)
		for j := range b {
			b[j] = fill
		}
		fifo = append(fifo, out{b, token, fill})
	}
	t.Logf("%d taken, %d failed; ring of %d bytes, generation %d", taken, failed, len(r.buf), r.gen)
	if len(r.buf) != limit {
		t.Errorf("the ring is %d bytes; want it grown to the limit, %d", len(r.buf), limit)
	}
}
