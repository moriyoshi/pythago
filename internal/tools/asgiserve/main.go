// Command asgiserve serves an ASGI application with package asgi behind net/http, like
// `uvicorn module:app`:
//
//	asgiserve [-addr 127.0.0.1:8000] [-app-dir dir] [-workers n] [-loop-thread] [-processes n] [-cert c -key k]
//	          [-timeout-graceful-shutdown s] [-stop-hook module:attr] [-head-flush mode] module:app
//
// With -processes n above 1, the process listens and supervises n copies of itself that
// serve the listener (workers.Spawn); Python runs only in those.
//
// With -cert and -key it serves HTTPS, HTTP/2 included; WebSockets over HTTP/2 (RFC 8441)
// also need GODEBUG=http2xconnect=1 in the environment (Go reads it at start-up).
//
// The first SIGINT or SIGTERM (or, in a worker, the supervisor's stop request) shuts
// down gracefully, as uvicorn: http.Server.Shutdown drains HTTP requests, and
// asgi.Server.Shutdown closes WebSockets (1012) and waits for running tasks with no
// limit, or for -timeout-graceful-shutdown seconds (uvicorn's flag: asgi.Options.ShutdownGrace;
// 0 cancels them at once) before it cancels them. -stop-hook names a callable each
// worker calls as the stop begins (asgi.Options.StopHook), which is how an application
// that hooks uvicorn's signal handling learns of it here: sse-starlette's streams end
// with -stop-hook mod:f where f sets sse_starlette.sse.AppStatus.should_exit = True.
// -head-flush is asgi.Options.HeadFlush: first-body (the default), suspend or immediate.
// A SIGINT after an earlier SIGINT or SIGTERM forces it, as uvicorn's second Ctrl+C, and
// so does, in a worker, a force from its supervisor (workers.Forced): asgi.Server.Close
// cancels what still runs (a running HTTP request is answered 500) and skips the
// lifespan shutdown, and once asgi's Shutdown has returned, http.Server.Close cuts the
// connections http.Server.Shutdown still drains. A SIGTERM never forces: a terminal's
// Ctrl+C reaches the -processes workers both directly (SIGINT) and from the supervisor
// (SIGTERM), which must count once. The supervisor itself ignores a second signal, as
// uvicorn's does, so it never forces its workers (a second Ctrl+C reaches them
// directly, on Windows too); it kills the workers still running 30 s after its first
// (workers.Options.Grace).
//
// PYRUN_ENV=dir uses a venv-like environment (Config.Environment). The native image and
// stdlib come from the test image, .work/testimage (built with GOWORK=.work/go.work).
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"runtime/pprof"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/moriyoshi/pythago/asgi"
	_ "github.com/moriyoshi/pythago/internal/testimage"
	"github.com/moriyoshi/pythago/py"
	"github.com/moriyoshi/pythago/workers"
)

func main() {
	cfg := py.Config{Environment: os.Getenv("PYRUN_ENV")}
	asgi.Configure(&cfg)
	if py.IsPythonCommand() {
		os.Exit(py.Main(cfg, os.Args))
	}
	addr := flag.String("addr", "127.0.0.1:8000", "listen address")
	appDir := flag.String("app-dir", ".", "directory the application is imported from")
	loops := flag.Int("workers", 0, "event loops (default: 1 with the GIL, GOMAXPROCS free-threaded)")
	cert := flag.String("cert", "", "TLS certificate file (with -key: HTTPS and HTTP/2)")
	key := flag.String("key", "", "TLS key file")
	loopThread := flag.Bool("loop-thread", false, "run every request on its worker's loop thread instead of inline (asgi.Options.LoopThread)")
	processes := flag.Int("processes", 1, "worker processes sharing the listener (workers.Spawn); the first process only supervises")
	cpuprofile := flag.String("cpuprofile", "", "write a Go CPU profile (all threads, Python's time as cgocall) until exit")
	fusedBytes := flag.Int("fused-bytes", 0, "py.Config.FusedBytes: request bodies in Go-owned bytes objects, with at most this many bytes of chunks (0: off)")
	var grace time.Duration // asgi.Options.ShutdownGrace: 0, no limit, unless the flag is given
	flag.Func("timeout-graceful-shutdown", "seconds the graceful shutdown waits for running tasks before it cancels them (uvicorn's flag; default: no limit, 0: cancel at once)", func(v string) error {
		secs, err := strconv.ParseFloat(v, 64)
		switch {
		case err != nil:
			return err
		case secs < 0:
			return errors.New("negative")
		case secs == 0:
			grace = -1 // ShutdownGrace's "cancel at once"
		default:
			grace = max(time.Duration(secs*float64(time.Second)), 1) // 0 would be "no limit"
		}
		return nil
	})
	stopHook := flag.String("stop-hook", "", "module:attr of a callable each worker calls as the shutdown begins (asgi.Options.StopHook)")
	headFlush := flag.String("head-flush", "", "when a response head is sent: first-body (default), suspend or immediate (asgi.Options.HeadFlush)")
	flag.Parse()
	cfg.FusedBytes = *fusedBytes
	if flag.NArg() != 1 {
		log.Fatal("usage: asgiserve [flags] module:app")
	}
	cfg.Files = os.DirFS(*appDir)
	index := workers.Index()
	l, err := workers.InheritedListener()
	if err != nil {
		log.Fatal(err)
	}
	if l == nil {
		if l, err = net.Listen("tcp", *addr); err != nil {
			log.Fatal(err)
		}
		if *processes > 1 { // supervise: Python is never started in this process
			if err := workers.Spawn(context.Background(), l, *processes); err != nil {
				log.Fatal(err)
			}
			return
		}
	}
	if *cpuprofile != "" {
		path := *cpuprofile
		if index >= 0 {
			path += "." + strconv.Itoa(index)
		}
		f, err := os.Create(path)
		if err != nil {
			log.Fatal(err)
		}
		pprof.StartCPUProfile(f)
		defer pprof.StopCPUProfile()
	}
	if err := py.Init(cfg); err != nil {
		log.Fatal(err)
	}
	srv, err := asgi.New(flag.Arg(0), asgi.Options{Workers: *loops, LoopThread: *loopThread,
		ShutdownGrace: grace, StopHook: *stopHook, HeadFlush: *headFlush})
	if err != nil {
		log.Fatal(err)
	}
	// Header and idle timeouts against slowloris clients; no read or write timeout,
	// which would cut streaming responses (and WebSockets) short.
	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	ctx, stop := workers.NotifyContext(context.Background()) // SIGINT, SIGTERM, or Spawn's stop pipe
	defer stop()
	var forced atomic.Bool
	go func() {
		// A SIGINT after an earlier SIGINT or SIGTERM, or the supervisor's force (see the
		// package doc).
		<-workers.Forced()
		log.Print("asgiserve: forcing the shutdown")
		forced.Store(true)
		srv.Close() // forces the Shutdown below, which returns with it
	}()
	go func() {
		<-ctx.Done()
		log.Print("asgiserve: shutting down (interrupt again to force)")
		hs.Shutdown(context.Background())
	}()
	serve := func() error { return hs.Serve(l) }
	if *cert != "" {
		serve = func() error { return hs.ServeTLS(l, *cert, *key) }
	}
	if err := serve(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
	if err := srv.Shutdown(context.Background()); err != nil {
		log.Print(err)
	}
	if forced.Load() {
		// What hs.Shutdown still drains: the tasks have ended, and each request was
		// answered (500 for a cancelled one); a response still being written is cut.
		// Not before: the 500s would be cut too.
		hs.Close()
	}
	if err := py.Finalize(); err != nil {
		log.Print(err)
	}
}
