package asgi

// chunkRing is the memory a request's small response body chunks are copied into after
// its first one (bodyAction): chunks are taken from it in order and given back in the
// same order, as the response's goroutine writes them, so that a stream of small chunks
// (SSE events) allocates nothing once the ring is there. A chunk never given back (the
// response ended first) only keeps its room. Under request.mu.
//
// It starts at ringStart bytes, the first time a request copies a second small chunk. A
// take that does not fit replaces it with one twice as large, up to the most that can be
// queued (HighWater, and room for the chunks around it): the chunks still out keep the
// old one until they are written, and their gives, of an older generation, are ignored.
// A stream with one event in flight at a time keeps the smallest ring; one that queues up
// to HighWater grows to hold all it queues.
type chunkRing struct {
	buf        []byte
	head, tail int    // the next take's offset; the start of the oldest chunk taken
	n          int    // chunks taken from buf and not given back
	gen        uint32 // buf's generation, in a take's token
}

const (
	ringStart   = 4 << 10
	ringEndBits = 24 // a token is the chunk's end, and the ring's generation above
	ringMax     = 1<<ringEndBits - 1
)

// take returns room for n bytes (0 < n <= maxCopiedBody), and the token its give must
// pass (never 0), or ok false. limit bounds the ring's size.
func (r *chunkRing) take(n, limit int) (b []byte, token uint32, ok bool) {
	limit = min(limit, ringMax)
	if r.n == 0 {
		r.head, r.tail = 0, 0
	}
	off, fits := r.fit(n)
	if !fits {
		size := ringStart
		if r.buf != nil {
			size = min(2*len(r.buf), limit)
		}
		if size <= len(r.buf) || size < n {
			return nil, 0, false
		}
		r.buf, r.head, r.tail, r.n = make([]byte, size), 0, 0, 0
		r.gen++
		off = 0
	}
	r.head = off + n
	r.n++
	return r.buf[off:r.head:r.head], r.gen<<ringEndBits | uint32(r.head), true
}

// fit is where n bytes fit, if they do. Taken chunks are [tail, head), or, once a take
// wrapped (head < tail), [tail, the end of the last one before the wrap) and [0, head);
// the inequalities keep head off tail while chunks are out.
func (r *chunkRing) fit(n int) (int, bool) {
	switch {
	case r.buf == nil:
		return 0, false
	case r.head >= r.tail && len(r.buf)-r.head >= n:
		return r.head, true
	case r.head >= r.tail && r.tail > n:
		return 0, true // wrap
	case r.head < r.tail && r.tail-r.head > n:
		return r.head, true
	}
	return 0, false
}

// give gives back the oldest chunk taken (token, from take), unless it is from an older
// ring.
func (r *chunkRing) give(token uint32) {
	if token>>ringEndBits != r.gen&(1<<(32-ringEndBits)-1) {
		return
	}
	r.tail = int(token & ringMax)
	r.n--
}
