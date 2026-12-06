package asgi_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/moriyoshi/pythago/asgi"
)

// With Options.LoopThread, respond and body wait for a network poll on the loop thread,
// at most once per pollEvery (here every call); inline requests never do.
func TestLoopThreadAwaitsPoll(t *testing.T) {
	defer asgi.SetPollEvery(0)()
	for _, loopThread := range []bool{false, true} {
		s, err := asgi.New("uploadecho:app", asgi.Options{Workers: 1, LoopThread: loopThread})
		if err != nil {
			t.Fatal(err)
		}
		var polls atomic.Int64
		asgi.OnPoll(s, func() { polls.Add(1) })
		const n = 20
		for range n {
			r := allocRequest()
			r.Method = "POST"
			r.URL, _ = url.Parse("http://127.0.0.1:8000/upload")
			r.ContentLength = 3
			r.Body = io.NopCloser(bytes.NewReader([]byte("abc")))
			w := &countWriter{h: http.Header{}}
			s.ServeHTTP(w, r)
			if w.status != 200 || string(w.body) != "3" {
				t.Fatalf("LoopThread %v: status %d, body %q", loopThread, w.status, w.body)
			}
		}
		s.Shutdown(context.Background())
		got := polls.Load()
		switch {
		case !loopThread && got != 0:
			t.Errorf("inline: %d waits for a network poll, want none", got)
		case loopThread && runtime.GOOS != "windows" && got < n:
			t.Errorf("LoopThread: %d waits for a network poll in %d responses, want one each", got, n)
		}
	}
}
