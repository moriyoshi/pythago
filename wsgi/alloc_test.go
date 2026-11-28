package wsgi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// discardWriter is an http.ResponseWriter that keeps nothing but the status and the
// body's length, so that what a request allocates is the server's (Header's map is
// cleared and reused).
type discardWriter struct {
	h      http.Header
	status int
	n      int
}

func (w *discardWriter) Header() http.Header         { return w.h }
func (w *discardWriter) WriteHeader(status int)      { w.status = status }
func (w *discardWriter) Write(b []byte) (int, error) { w.n += len(b); return len(b), nil }
func (w *discardWriter) Flush()                      {}

// requestAllocs are the Go allocations of one request of a testapp route (ServeHTTP to
// the response, the application's Python aside), as measured on 2026-11-28 (3.13,
// testing.AllocsPerRun; the counts follow from Go code that 3.14t runs the same way).
// Every request has 3:
//   - 1 array of the response's header values (start);
//   - the boxing of the handle for serve's call (a handle is a scope ID: IDs below 256
//     box for free, which the warm-up gets past);
//   - 1 string copy of the packed headers, which the header values share.
//
// Before 2026-11-26, /hello made 13 in steady state (12 when the test ran first: its low
// scope IDs): also serve's int result (py.own's Object and cleanup, 3, and Int64's
// escaping overflow, 1), the sync.Map entry and a second boxing of the handle, the boxing
// of the empty request body, a value slice per header and write's err, moved to the heap
// by the detached write's closure. /list?n=4 made 25 (held []segment grew 1-2-4 and the
// written array was made again after each request), /stream?n=2 18 (a closure and its
// err per detached write). Until 2026-11-28 every request also boxed the packed environ
// (now lent through request memory, packedEnviron), py's setValue boxed it a second time
// when it passed 256 bytes, and each detached write cost py.Release's escaping slot.
var requestAllocs = []struct {
	path  string
	body  int // response bytes
	max   float64
	notes string
}{
	{"/hello", 13, 3, "the 3 above"},
	// The query string makes the environ longer than py's inline 256 bytes, which py
	// converts on its own, without another allocation. One held reference (py.own, 3)
	// and the Content-Length string (1). The held segments come from the request's
	// memory, and the written array is reused.
	{"/list?n=4", 4 << 16, 7, "3, Content-Length, one held reference"},
	// The detached writes allocate nothing: py.Release's slot is a pooled cell, and the
	// write itself is bound once per request memory.
	{"/stream?n=2", 2 << 16, 3, "the 3 above; 2 detached writes"},
}

// TestRequestAllocs pins the Go allocations of one request.
func TestRequestAllocs(t *testing.T) {
	for _, c := range requestAllocs {
		t.Run(c.path, func(t *testing.T) {
			r, _ := http.NewRequest("GET", "http://127.0.0.1:8000"+c.path, nil)
			r.RemoteAddr = "127.0.0.1:40000"
			r.Header.Set("User-Agent", "alloc-test")
			r.Header.Set("Accept", "*/*")
			r.Host = "127.0.0.1:8000"
			r.Body = http.NoBody
			w := &discardWriter{h: http.Header{}}
			serve := func() {
				clear(w.h)
				w.status, w.n = 0, 0
				srv.ServeHTTP(w, r)
				if w.status != 200 || w.n != c.body {
					t.Fatalf("status %d, %d body bytes; want 200 and %d", w.status, w.n, c.body)
				}
			}
			for range 300 { // warm: the pool, the lanes, and scope IDs past 255
				serve()
			}
			got := testing.AllocsPerRun(2000, serve)
			t.Logf("allocations per request: %v (%s)", got, c.notes)
			if got > c.max {
				t.Errorf("a request of %s allocates %v times, want at most %v (%s; go test -run 'TestRequestAllocs' -memprofile m -memprofilerate 1 shows where)", c.path, got, c.max, c.notes)
			}
		})
	}
}

// TestHeaderValuesShared: start puts every header value in one array, with each name's
// slice capped at its value. A repeated name (in any case) gets its values in order, and
// an append by the handler's caller copies instead of overwriting the next name's value
// (here, the Content-Length start adds).
func TestHeaderValuesShared(t *testing.T) {
	r, _ := http.NewRequest("GET", "http://127.0.0.1:8000/dup", nil)
	r.RemoteAddr = "127.0.0.1:40000"
	r.Body = http.NoBody
	w := &discardWriter{h: http.Header{}}
	srv.ServeHTTP(w, r)
	h := w.Header()
	h["X-B"] = append(h["X-B"], "2")
	if w.status != 200 || w.n != 5 || !slices.Equal(h["Set-Cookie"], []string{"a=1", "b=2"}) ||
		!slices.Equal(h["X-B"], []string{"1", "2"}) || !slices.Equal(h["Content-Length"], []string{"5"}) {
		t.Errorf("status %d, %d body bytes, headers %v; want 200, 5, Set-Cookie [a=1 b=2], X-B [1 2] and Content-Length [5]", w.status, w.n, h)
	}
}

// TestEnvironLent: the packed environ, lent to serve's call from the request's memory
// (packedEnviron), reaches the application intact on both sides of py's inline 256
// bytes, request after request on the same memory, a long environ followed by a short
// one (the short one must not see the long one's tail).
func TestEnvironLent(t *testing.T) {
	for i, n := range []int{0, 8 << 10, 1, 200, 64 << 10, 3, 300, 0} {
		long := strings.Repeat(string(rune('a'+i)), n)
		r, _ := http.NewRequest("GET", "http://127.0.0.1:8000/env", nil)
		r.RemoteAddr = "127.0.0.1:40000"
		r.Host = "127.0.0.1:8000"
		r.Body = http.NoBody
		if n > 0 {
			r.Header.Set("X-Long", long)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("X-Long of %d bytes: status %d: %s", n, w.Code, w.Body)
		}
		var env map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("X-Long of %d bytes: %v: %s", n, err, w.Body)
		}
		got, ok := env["HTTP_X_LONG"]
		switch {
		case n == 0 && ok:
			t.Errorf("no X-Long sent, but HTTP_X_LONG = %.40q", got)
		case n > 0 && got != long:
			s, _ := got.(string)
			t.Errorf("X-Long of %d bytes came back as %d bytes: %.40q", n, len(s), got)
		}
		if env["PATH_INFO"] != "/env" || env["HTTP_HOST"] != "127.0.0.1:8000" || env["REQUEST_METHOD"] != "GET" {
			t.Errorf("X-Long of %d bytes: PATH_INFO %v, HTTP_HOST %v, REQUEST_METHOD %v", n, env["PATH_INFO"], env["HTTP_HOST"], env["REQUEST_METHOD"])
		}
	}
}
