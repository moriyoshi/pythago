package asgi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/moriyoshi/pythago/asgi"
)

// scopeargs reports the scope and first http.request message of a request as serve_inline
// (inline) or the posted scope (LoopThread) built them: each value with its type, so that
// None, str, bytes, int and bool cannot stand in for each other.
const scopeargs = `
import hashlib, json

def t(v):
    if v is None:
        return None
    if isinstance(v, (bytes, bytearray)):
        return {"bytes": v.hex()}
    if isinstance(v, bool):
        return {"bool": v}
    if isinstance(v, int):
        return {"int": v}
    if isinstance(v, str):
        return {"str": v}
    if isinstance(v, (tuple, list)):
        return [t(x) for x in v]
    return {"other": type(v).__name__}

async def app(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            m = await receive()
            if m["type"] == "lifespan.startup":
                await send({"type": "lifespan.startup.complete"})
            else:
                await send({"type": "lifespan.shutdown.complete"})
                return
    m = await receive()
    first, first_more = m["body"], m["more_body"]
    rest = b""
    more = first_more
    while more:
        m = await receive()
        rest += m["body"]
        more = m["more_body"]
    out = {k: t(scope[k]) for k in ("method", "http_version", "scheme", "raw_path", "path",
                                     "query_string", "client", "server")}
    out["headers"] = [t(h) for h in sorted(scope["headers"])]  # packed in map order
    out["first"] = {"type": type(first).__name__, "len": len(first),
                    "sha256": hashlib.sha256(first).hexdigest()}
    out["first_more"] = t(first_more)
    out["body_sha256"] = hashlib.sha256(first + rest).hexdigest()
    out["trailers"] = "http.response.trailers" in scope.get("extensions", {})
    body = json.dumps(out, sort_keys=True).encode()
    await send({"type": "http.response.start", "status": 200, "headers": []})
    await send({"type": "http.response.body", "body": body})
`

// plainAddr is a server address that is not a *net.TCPAddr: the worker's address cache
// does not take it (serverAddr), so its host and port are passed as a str and an int.
type plainAddr string

func (a plainAddr) Network() string { return "tcp" }
func (a plainAddr) String() string  { return string(a) }

type scopeCase struct {
	name, method, target, remote string
	local                        net.Addr // nil: none
	header                       http.Header
	body                         []byte
}

func scopeCases() []scopeCase {
	big := bytes.Repeat([]byte("0123456789abcdef"), 1<<10) // 16 KiB: above BodyChunk
	small := []byte("small body\x00\xff")
	long := strings.Repeat("v", 600) // a header block above py's 256-byte inline copy
	tcp := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8000}
	return []scopeCase{
		{name: "get", method: "GET", target: "/hello", remote: "127.0.0.1:40000", local: tcp},
		{name: "get-cached", method: "GET", target: "/hello?a=1&b=%20", remote: "127.0.0.1:40001", local: tcp},
		{name: "custom-method", method: "PROPFIND", target: "/a%2Fb/%E3%81%82?q=%E3%81%82",
			remote: "", local: nil, header: http.Header{"Te": {"trailers"}}},
		{name: "uncached-server", method: "POST", target: "/up", remote: "[::1]:65535",
			local: plainAddr("10.1.2.3:8443"), body: small},
		{name: "chunked-first", method: "PUT", target: "/big", remote: "192.0.2.7:1",
			local: tcp, header: http.Header{"X-Long": {long}, "Te": {"trailers"}}, body: big},
		{name: "empty-body", method: "POST", target: "/", remote: "127.0.0.1:255", local: tcp, body: []byte{}},
	}
}

func serveScope(t *testing.T, s *asgi.Server, c scopeCase) map[string]any {
	t.Helper()
	r := httptest.NewRequest(c.method, "http://example.test"+c.target, bytes.NewReader(c.body))
	r.ContentLength = int64(len(c.body))
	if c.body == nil {
		r.Body = http.NoBody
	}
	r.RemoteAddr = c.remote
	for k, v := range c.header {
		r.Header[k] = v
	}
	if c.local != nil {
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, c.local))
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("%s: status %d: %s", c.name, w.Code, w.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("%s: %v: %s", c.name, err, w.Body)
	}
	return got
}

// TestScopeArgs checks the values serve_inline receives (appendInline's py.Arg batch)
// against what the request carries, each with its Python type, and against the posted
// scope of LoopThread, which converts a py.Tuple: the constant and the other methods, a
// query, no client and no server address, the cached and an uncached server address, a
// small and an empty body, a first chunk of a longer body (more_body), a header block
// above py's inline copy, and trailers offered. With PYTHAGO_TEST_FUSION=1 the bodies
// arrive in fused slots (py.Any of a *fusion.Bytes).
func TestScopeArgs(t *testing.T) {
	results := map[bool][]map[string]any{}
	for _, lt := range []bool{false, true} {
		s, err := asgi.New("scopeargs:app", asgi.Options{Workers: 1, LoopThread: lt, BodyChunk: 4 << 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range scopeCases() {
			got := serveScope(t, s, c)
			checkScope(t, lt, c, got)
			results[lt] = append(results[lt], got)
		}
		s.Shutdown(context.Background())
	}
	for i, c := range scopeCases() {
		if !reflect.DeepEqual(results[false][i], results[true][i]) {
			t.Errorf("%s: inline and LoopThread scopes differ:\ninline     %v\nLoopThread %v",
				c.name, results[false][i], results[true][i])
		}
	}
}

func checkScope(t *testing.T, lt bool, c scopeCase, got map[string]any) {
	t.Helper()
	u := httptest.NewRequest(c.method, "http://example.test"+c.target, nil).URL
	str := func(s string) any { return map[string]any{"str": s} }
	byt := func(s string) any { return map[string]any{"bytes": hex.EncodeToString([]byte(s))} }
	num := func(n float64) any { return map[string]any{"int": n} }
	addr := func(h string, p float64) any { return []any{str(h), num(p)} }
	want := map[string]any{
		"method": str(c.method), "http_version": str("1.1"), "scheme": str("http"),
		"raw_path": byt(u.EscapedPath()), "path": str(u.Path), "query_string": byt(u.RawQuery),
		"client": nil, "server": nil,
	}
	if h, p, err := net.SplitHostPort(c.remote); err == nil {
		want["client"] = addr(h, mustAtoi(t, p))
	}
	if c.local != nil {
		h, p, _ := net.SplitHostPort(c.local.String())
		want["server"] = addr(h, mustAtoi(t, p))
	}
	for k, v := range want {
		if !reflect.DeepEqual(got[k], v) {
			t.Errorf("LoopThread=%v %s: %s = %v, want %v", lt, c.name, k, got[k], v)
		}
	}
	first := c.body
	if len(first) > 4<<10 {
		first = first[:4<<10]
	}
	sum := sha256.Sum256(first)
	wantFirst := map[string]any{"type": "bytes", "len": float64(len(first)), "sha256": hex.EncodeToString(sum[:])}
	if !reflect.DeepEqual(got["first"], wantFirst) {
		t.Errorf("LoopThread=%v %s: first body chunk %v, want %v", lt, c.name, got["first"], wantFirst)
	}
	if want := map[string]any{"bool": len(c.body) > 4<<10}; !reflect.DeepEqual(got["first_more"], want) {
		t.Errorf("LoopThread=%v %s: more_body %v, want %v", lt, c.name, got["first_more"], want)
	}
	all := sha256.Sum256(c.body)
	if got["body_sha256"] != hex.EncodeToString(all[:]) {
		t.Errorf("LoopThread=%v %s: body differs", lt, c.name)
	}
	if want := c.header.Get("Te") == "trailers"; got["trailers"] != want {
		t.Errorf("LoopThread=%v %s: trailers offered %v, want %v", lt, c.name, got["trailers"], want)
	}
	if long := c.header.Get("X-Long"); long != "" {
		found := false
		for _, h := range got["headers"].([]any) {
			if reflect.DeepEqual(h, []any{byt("x-long"), byt(long)}) {
				found = true
			}
		}
		if !found {
			t.Errorf("LoopThread=%v %s: no x-long header of %d bytes in %v", lt, c.name, len(long), got["headers"])
		}
	}
}

func mustAtoi(t *testing.T, s string) float64 {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return float64(n)
}
