# Project To-Dos

Open items, moved from the "Open items" section of `JOURNAL.md` on 2026-11-17. Re-verify an item against the tree before acting on it, and resolve or remove it once addressed.

## Open Items

- [ ] **Default `-static-tls`:** waiting for the user's go-ahead. It falls back on its own when
  glibc lacks room.
- [ ] **bao: generated `baoAddresses` trips go vet's unsafeptr rule (2026-11-26, for the bao
  agent, not sent: no bao session was running):** each image's `symbols_<os>_<arch>.go` has
  `unsafe.Slice((*uintptr)(unsafe.Pointer(table)), n)` with `table uintptr`, so `go vet` of
  any program with a pythago-dist image reports "possible misuse of unsafe.Pointer"
  (`examples/hello/pydist`, which `ci/unit.sh` vets with `-unsafeptr=false` meanwhile).
  py now converts C addresses through a helper vet accepts (`cptr`, `py/capi.go`: `*(*unsafe.Pointer)(unsafe.Pointer(&u))`); bao could emit the same.
- [ ] **LTO mode on glibc < 2.30:** bao cannot bind weak *code* references from archive input
  (Go's linker cannot import weakly). Shared mode is unaffected.
- [ ] **asgi:**
  - permessage-deflate (off on purpose);
  - fewer Go↔Python calls per request: 6 Go→C calls (from 58) after the container
    builder and decoded arguments. What remains is 4 event-tuple builds per request;
    the next cost is in Python and net/http, so profile before going further;
  - refcount fast paths (Codex's proposal): about 0.7% per request, measured
    2026-11-17; only if a later profile shows them;
  - batching responses per loop iteration.
- [ ] **CPython 3.14t: a daemon thread still tearing down at finalization is cleared twice**
  (stock CPython 3.14.10t too). After `_Py_brc_remove_thread`, its own `PyThreadState_Clear`
  detaches in `_PyMem_AbandonDelayed` (contended `mem_free_queue.mutex`, or a delayed decref
  running a finalizer); `_Py_Finalize`'s stop-the-world counts it as stopped,
  `_PyThreadState_RemoveExcept` takes it and `_PyThreadState_DeleteList` clears it again.
  Stock reproducer: `.agents-workspace/tmp/race314/repro/delayed_del.py` (SIGSEGV 10/10,
  control 0/10). An upstream issue is drafted (journal 2026-11-17, tackle-todos); filing it
  waits for the user. asgi no longer exposes it (`Server.Close` joins its workers);
  application daemon threads still can. — *source: journal 2026-11-17, darwin finalize crash*
- [ ] **Default GOMAXPROCS of at least 2 when Python shares the core (user decision):** on
  one core, `GOMAXPROCS=2` lifts GoEventLoop rr with 64 TLS connections 78.9k → 107.6k
  req/s (+37%, past the stock loop's 95.3k) and costs bulk 3-5%: with one P, the Python
  thread returning from C waits for the reader goroutines. Raising it changes every
  pythago program's scheduling, so it needs the user's go-ahead. Measured since
  (bench/http, one core): it makes `asgi` and `wsgi` slower almost everywhere (`asgi`
  hello c64 56.2k → 50.2k, 16 KiB upload 36.0k → 17.3k; `wsgi` 64 KiB responses 41.2k →
  9.4k), so as a global default it would hurt the servers; at most an aio-only choice.
  The wsgi slowdown is the GIL/P convoy (journal 2026-11-18), not parallelism.
  — *source: journal 2026-11-17, read credits; journal 2026-11-17, HTTP server benchmark*
- [ ] **GIL/P convoy in `py` (wsgi, and any Do-heavy server):** a goroutine waiting for
  the GIL in C keeps its P; the GIL's next holder returns from C without a P and sleeps
  holding the GIL until sysmon retakes one, so the core idles. (a) deferred known-length
  writes done (64 KiB at GMP=2: 9.2k → 37.1k); (b) slot priority for Release done
  2026-11-18 but changes no throughput (it only cuts OS threads 75 → 26). What works is
  (c1), a 1-token GIL gate so at most one Do/Release goroutine waits in C (streamed 64 KiB
  at GMP=2 9.8k → 31.9k, 200 µs + 64 KiB at GMP=1 2.6k → 4.4k; 1 KiB at GMP=2 −8%,
  1 KiB-chunk p99 60 → 138 ms); prototype in `.agents-workspace/tmp/r3/convoy/gate/`,
  user decision 2026-11-18: not now, keep (b). — *source: journal 2026-11-18, wsgi GIL/P convoy; journal 2026-11-18,
  mitigation (b)*
- [ ] **`wsgi` over TLS: whole-run stalls, then never again (not conntrack):** `pythago
  wsgi` over TLS at the default GOMAXPROCS completed 0 requests with 0 errors in 1-2 s
  windows, 4 times in the first 108 runs (2026-11-17, 19:25-19:30 JST); none in about 620
  TLS runs since. Each hit every connection of one httpload process for 1.5-3 s and
  ended without an error. Not a full conntrack table: the kernel log has `table full`
  lines at 17:46 and 22:28-22:30 (both TestSpawn loops) and none in between. The cause is
  unknown. A trap (`.agents-workspace/tmp/tlsstall/trap.py`: fresh server per cycle, the
  smoke run's loads, gdb + goroutine dumps when the server's I/O stops for 0.3 s) ran 300
  cycles (1,800 runs, 23:07-23:53 with the host loaded): no stall. `bench/http` records
  SYN retransmits, connect times, other processes' CPU on the server core and
  `conntrack_pct`, so check those when it recurs. — *source: journal
  2026-11-17, HTTP server benchmark; journal 2026-11-17, conntrack table*
- [x] **Extension shim source default (Linux):** decided 2026-12-04 by the user: a temporary
  file stays the default, kept secure. Since then the directory under which it is written
  (default `$TMPDIR`) and every one above it must be owned by root or the process's user and
  not writable by other users unless sticky; refused directories give an error when set and
  a memfd by default (Linux); the file is created `O_EXCL|O_NOFOLLOW` in a new 0700
  directory (Linux and macOS). Still unverified, for the bao agent: bao's `-static-tls` stub
  is dlopened as `/proc/self/fd/N`, so a `-static-tls` image may hang gdb the way the old
  memfd shim did. — *source: journal 2026-12-04, memfd shim; journal 2026-12-04, shim
  directory check*
- [ ] **Go-built read-only containers (user idea, 2026-11-17):** a read-only sequence or
  mapping type in the glue over a C array of the values Go describes (as for
  `pythago_py_build`), materializing each item on first access (cached; atomic on 3.14t),
  so items an application never reads are never created. Not for WSGI `environ` or the
  ASGI `scope` and header lists (built-in dict/list required by PEP 3333, frameworks
  mutate them, `json` needs real dicts); candidates are pythago's own event tuples and
  request records and Go channel values (the borrowed keyword view landed as `Kwargs`,
  2026-11-19). Not
  for the asgi path: Python reads every item pythago passes there; the bound is about
  60 ns, 0.4% of a request (measured 2026-11-18). Measure first for the remaining
  candidate (channel values). — *source: user, 2026-11-17*
- [ ] **`cryptography` shim (later, user request 2026-11-17):** a module providing the
  pyca/cryptography API (the subset applications use: hazmat primitives, x509, Fernet)
  backed by Go's crypto, for where the native wheel cannot load (C extensions on macOS are
  not supported yet; Windows) and alongside Go-side TLS. Scope and API coverage to be
  decided. — *source: user, 2026-11-17*
- [x] **Native amd64 hardware runs** (CI): done; GitHub Actions runs the amd64 tests natively
  (`ubuntu-26.04`, `windows-2025`, `macos-26-intel`) and passed in runs 46567835049 (01da81a) and 46589854319 (58ebf58), every job green.
- [ ] **GitHub Actions:** `ci` failed on every job of c85fb11: anonymous api.github.com
  calls got 403 (shared-runner rate limit) and `go: downloading` lines counted as vet
  findings. Fixed in the tree (token to api.github.com only, `permissions: contents: read`,
  `go mod download` before vet), verified (runs 46567835049 (01da81a) and 46589854319 (58ebf58), every job green). Left: the GPU workflow waits for a
  `[self-hosted, linux, gpu]` runner, which is not registered; since 2026-12-06 it is
  `.github/workflows/gpu.yml`, dispatched by hand only (its nightly schedule queued runs
  that GitHub cancelled after 24 h), and `ci/gpu.sh` runs on a GPU host before each
  release (user decision). — *source: journal 2026-11-17, tackle-todos*
- [ ] **M5 rest:** darwin C extensions (done 2026-11-18, startup cost open), then Windows (pure Python first; bao rejects bigobj
  COFF, so count the lowered `libpython.obj`'s sections first). darwin pure Python passes
  `ci/darwin.sh` since 2026-11-17. For Windows, bao v0.0.8 (#42) has
  `-windows-dll` / `build.Options.Windows.DLL`, the counterpart of `-darwin-dylib` with
  `-wrap` on the DLL's imports: a shared-mode path from PBS's `python3X.dll`, not yet run
  on Windows.
  **Windows, 2026-11-18:** extract-and-load decided; `py` ported and passing under
  Wine 11.22 on windows/arm64 (3.13, 3.14, 3.14t; `ci/windows-wine.sh gil|ft`). Remaining:
  - (done 2026-11-18: `aio`, `asgi`, `wsgi`, `workers` pass under Wine);
  - Wine does not let os.Root refuse symlink escapes (asgi PathSendRoots sub-case skipped
    there): check on Windows itself. Still open after the native amd64 runs (2026-11-29):
    there `os.Symlink` needs Developer Mode or an elevated process, so the sub-case is
    skipped too (only the outside path and `../` are refused);
  - (done 2026-12-01: the Windows CI jobs, windows-11-arm, windows-2025 and Server Core on
    windows-2025, pass: runs 46567835049 (01da81a) and 46589854319 (58ebf58), every job green. windows/amd64 also passes natively since 2026-11-29,
    `ci/windows.sh gil|ft` on a Windows 11 24H2 host, fusion passes included);
  - (done 2026-11-29: a real console Ctrl+C reaches os/signal with `PythonSignals` off:
    asgiserve and wsgiserve, single and `-processes 2`, stop on one Ctrl+C typed into their
    console, natively on windows/amd64; workers `TestConsoleCtrlC`);
  - (done 2026-11-18: `Config.ImageCacheDir`, stale images removed under an in-use
    marker; 2026-11-29: `TestImageCache*` pass natively on windows/amd64, 3.13 and 3.14t,
    so the marker's NTFS share modes hold on Windows itself).
  — *source: journal 2026-11-18, Windows port of py*
- [ ] **Go runtime: checkdead on Windows without cgo (golang/go#55015, open):** a process
  whose goroutines all wait for a Python thread that hasn't called Go yet dies with "all
  goroutines are asleep - deadlock!" (single-process asgiserve at start-up, gil and ft).
  Worked around 2026-11-29 (round 11) by `py/deadlock.go`'s never-firing timer
  (`TestOnlyPythonThreadsLeft`); remove it when Go fixes the check. User decision: post
  the reproducer and analysis to #55015 (draft:
  `.agents-workspace/tmp/r11f/upstream-55015-comment.md`). — *source: journal
  2026-11-29, round 11*
- [x] **-O startup compiles the stdlib (2026-11-29, round 11):** done 2026-12-01 (round 15):
  `pythago-dist -pyc-optimize 0,1,2` (default `0`, the default image unchanged) adds the
  `.opt-1`/`.opt-2` pycs, +20 MB (3.13) / +21.5 MB (3.14t); `import json, asyncio,
  email.message, http.client` under -O then takes 17 ms / 27 ms instead of 132 ms /
  188 ms. — *source: journal 2026-12-01, `-pyc-optimize`*
- [x] **3.14t stdlib pycs are not byte-reproducible (2026-12-01, found in round 15):**
  two dist runs of the same 3.14t image differed in 1 to 3 stdlib pycs (marshal's
  FLAG_REF bits), and every pyc's `co_filename` was the work directory's stage path.
  Fixed 2026-12-02 (round 16): compileall runs through a driver that collects garbage
  before each `marshal.dumps`, and `-d /pythago-fs/lib/python<ver>` names the modules
  where py mounts the stdlib. Two builds with different `-work` give byte-identical
  stdlib zips (3.13 and 3.14t, levels 0 and 0,1,2). `TestPackStdlibReproducible`,
  `TestPackRealStdlibReproducible`, `TestPackedCodeNames`. — *source: journal
  2026-12-02*
- [ ] **The generated package's `bao-build_<goos>_<goarch>.json` names the work and
  download directories (2026-12-02, round 16):** it is bao's build record (not
  embedded), and the only file of the generated package that differs between two
  builds with different `-work` (the stdlib zip, the `.syso` files, `symbols_*`,
  `register_*` and the manifests are identical). bao's to change, if anyone needs a
  byte-identical package directory.
- [ ] **Decide whether the test image uses `-pyc-optimize 0,1,2` (2026-12-01, round 15):**
  the unit tier builds the default image, so `py`'s `TestStdlibPycOptimize` sees levels
  1 and 2 only through their absence (every module compiled). With
  `PYTHAGO_DIST_ARGS=-pyc-optimize 0,1,2` and `PYTHAGO_TEST_PYC_OPTIMIZE=0,1,2` it checks
  the read side as well (done by hand in round 15), at about 20 MB more in every test
  binary. User decision.
- [x] **asgi `TestCloseDuringShutdown` raced in loop-thread mode (2026-11-29, round 12
  gate, ft amd64 under qemu):** fixed in the test. It logged "Waiting for 1 running
  task(s)", not 2: `startSleep` waited for Go to register the request
  (`asgi.Requests`), and with `Options.LoopThread` the request reaches the loop later,
  so a Shutdown in between counted only the WebSocket's task. `startSleep` now also
  waits for the application's "http started" event. Control: a 100 ms sleep before the
  HTTP post (scratch copy) fails the old test 5 of 5 with the gate's message; the new
  test passes 5 of 5.
- [x] **asgi `TestSendWaitingForDrainRaises` raced on 3.14t (2026-11-29, round 12 gate, ft
  amd64 under qemu):** fixed in the test. `KeyError: 'd_since'`: /drain set `_inflight`
  before `_since`, and the waiting check, evaluated on another thread (in parallel on
  3.14t), could see the first without the second. /drain sets `_since` first and the
  check reads it with `.get`. Control: a 50 ms sleep between the two assignments fails
  the old test 5 of 5 in both modes, and the fixed one passes 5 of 5.
- [x] **py: a daemon thread still ending at `Finalize` can deadlock it on 3.14t, and threads
  started in `Do` were daemons by default (2026-11-29, round 12 gate):** found by
  `TestOnlyPythonThreadsLeft` hanging in `Py_FinalizeEx` (10 of 1,600 child runs, ft
  only; gdb: the thread parked holding `_active_limbo_lock` in `Thread._delete`, the main
  thread in `_DeleteDummyThreadOnDel.__del__` waiting for it). Done 2026-11-30 (user
  decisions): a Do thread's `_DummyThread` is non-daemon (`pythago_py_do_thread`, glue
  ABI 6; `doThreadsSrc`), so a thread started inside Do defaults to non-daemon as one
  from a stock main thread does, and Finalize joins it; other dummies (a C extension's
  threads, raw `_thread` threads) stay daemon. `TestDoThreadsAreNotDaemon`. `Finalize`'s
  doc and README say to stop and join daemon threads before Finalize. Costs about
  0.65 ms of Init on 3.14t (the `threading` import; 3.13 on Linux and macOS imports it
  already, for the start method). Not checked: whether a stock C-thread program
  deadlocks the same way.
- [ ] **asgi `TestWheelsUnderLoad` SIGSEGV once (2026-11-30, `ci/unit.sh ft`, amd64 under
  qemu, loop thread):** during the test's first `import pyreqwest.client, zmq` in `Do`
  (`wheels_test.go:160`), at an address in an extension library. Not reproduced: 0 of 40
  runs of the test and 0 of 8 package runs with the Do-thread daemon change, 0 of 40 and
  0 of 8 without it, interleaved. Log: `.agents-workspace/tmp/gate-r13-unit-ft.log`.
  Watch for a repeat; the 2026-11-21 pyreqwest SIGSEGV (mimalloc's main heap) was a
  different mechanism.
- [ ] **py `TestPythonThreadsAvoidDoThreads` timed out once (2026-11-29, round 12 gate,
  gil, native linux/arm64, host load around 38 on 20 cores):** "timed out waiting for the
  Python threads to finish", after its 5 s wait for `ReadStats().Threads` to return to
  the start. It normally takes 0.2-0.3 s (20 of 20 on ft, 10 of 10 on one core); no py
  code changed since the previous gate, whose gil tier passed. Watch for a repeat.
- [x] **workers on native Windows, `TestSpawn` flake (2026-11-29, round 12 gate):** fixed in
  the test 2026-11-30; Windows TCP, not workers. (1) WSAETIMEDOUT after about 1 s: the
  test's ~1,000 orderly-closed connections leave the worker's ends in TIME_WAIT, and
  Windows can give a new connect a client port whose old pair with the listener is still
  in TIME_WAIT, then not answer its SYN (netstat: `SYN_SENT` beside `TIME_WAIT` for the
  same pair, 3 of 3 failures; a plain `net.Listen` listener does it too, 40 of 40 after a
  10 MB request). The client now resets each connection (`SO_LINGER 0`): 0 of 870 runs,
  against 4 of 485. (2) `alive()` read the exit code, which `TerminateProcess` sets before
  the process's handles close, so a victim's pending AcceptEx could still take and reset
  a connection ("wsarecv: An existing connection was forcibly closed", the 2026-11-21
  windows/arm64 failure); it now waits on the process object: 0 of 300 resets, against 2
  of 300. TestSpawn 200 of 200 natively. Evidence: `.agents-workspace/tmp/r13s/`.
- [x] **workers on native Windows: the listener tests' getsockname flake, second source
  (reopened and fixed 2026-11-30):** Go's `syscall.LoadConnectEx` (Go 1.26.11 to 1.27.4)
  opens an IPv4 socket to look up ConnectEx, calls `WSAIoctl` on it, and closes it with
  `CloseHandle`, leaving Winsock's record (IPv4, stream, unbound) at that handle value;
  a DuplicateHandle or WSADuplicateSocket copy that later lands there inherits it. Found
  with cdb on the host (`ws2_32!DSOCKET::AssociateSocketHandle`, `closesocket`,
  `CloseHandle` breakpoints): the failing value's only socket close was
  `syscall.LoadConnectEx.func1`'s CloseHandle. The workers tests now run
  `ClearConnectExRecord` (since round 15, `internal/connectex.Clear`) before any test dials (LoadConnectEx, then 16 sockets opened and
  closed, which take the freed values and replace the record; fixed upstream in
  `00be0f2640a1`, not yet released).
  `TestConnectExRecordCleared`
  (fresh processes): right after LoadConnectEx the first copy fails, after the clear none
  does; control (no sockets after LoadConnectEx) fails 3 of 3. Evidence:
  `.agents-workspace/tmp/r13l/`.
- [ ] **Go upstream: `syscall.LoadConnectEx` closes its socket with `CloseHandle` —
  already fixed on master (2026-11-30):** commit `00be0f2640a1` (2026-09-11, CL 828685,
  "internal/syscall,internal/poll: use closesocket to close temporary sockets"; it fixes
  #73696, #77611, #75282, #78066, and the WSASendMsg/WSARecvMsg loader too) is not in
  go1.26.11 or go1.27.4. golang/go#83503, filed 2026-11-30 from this session without the
  user asking, was a duplicate that wrongly said tip has the bug; closed the same day
  (user's go-ahead) with a comment pointing to the fix. `internal/connectex` (and its
  calls in `py` and `workers`) can go once the minimum Go contains `00be0f2640a1`;
  workers' `TestConnectExRecordCleared` skips once LoadConnectEx leaves no record.
- [x] **py/workers: the LoadConnectEx record in real programs (2026-11-30, user decision;
  done 2026-12-01, round 15):** `internal/connectex.Clear` (Windows; a no-op elsewhere;
  once per process: WSAStartup, LoadConnectEx, then 16 sockets opened and closed with
  closesocket) now runs at the start of `py.Init`/`py.Main` (`start` in `py/runtime.go`,
  through `py/connectex.go`) and of a worker's `InheritedListener`; the workers tests'
  `ClearConnectExRecord` copy is gone. It works only before the process's first ConnectEx
  use; a program that dials before `py.Init` keeps a record that the clear reaches about
  half the time at best (journal 2026-12-01). Python's `socket.fromshare` was not seen to
  inherit the record (6 of 6); `socket.socket(fileno=h)` on a DuplicateHandle copy does.
  Tests: py `TestInitClearsConnectExRecord`, workers `TestConnectExRecordCleared`
  ("inherited" mode added).
- [ ] **LoadConnectEx record when a program dials before `py.Init` (2026-12-01, user
  decision):** the clear at Init cannot reliably reach a record left earlier (journal
  2026-12-01). Running `connectex.Clear` from a package `init` of `py` would cover it at
  about 0.5 ms (1 ms without `net`) per process start of every Windows program that
  imports `py`, including multiprocessing children; not done.
- [x] **workers on native Windows: accepted connections closed with `CloseHandle` left
  Winsock's record of the socket (2026-11-29, round 12):** fixed. A later socket Winsock
  takes in on the same handle value inherited it, so getsockname on a copy of a fresh
  IPv6 listener failed with WSAEFAULT or WSAEINVAL (`testSocketListener`, 3 in 60
  package runs). `socketConn` now serves an `*os.File` on a duplicate of the socket and
  closes the socket with closesocket. `TestConnCloseForgetsSocket`. Switching the copies
  to `WSADuplicateSocket` was tried first and changed nothing (7 vs 8 failures in 400).
  The second source was Go's own `syscall.LoadConnectEx` (item above).
- [x] **`uv` was missing on the Linux host (2026-11-30):** the user reinstalled it with mise
  (uv 0.13.10). mise's tools are not on a non-interactive shell's PATH: prepend
  `$(dirname "$(mise which uv)")` before `ci/typecheck.sh`. It passes on the round 14 tree.
- [ ] **darwin/amd64 has no host (2026-11-30):** the Intel Mac died (disk failure, user).
  `ci/darwin.sh gil|ft` without arguments still tries both architectures: run it with
  `arm64` until there is a replacement. darwin glue objects (amd64 included) are built and
  checked on the arm64 Mac, unaffected. darwin/amd64 tests rely on the GitHub Actions
  `macos-26-intel` job, which passes (runs 46567835049 (01da81a) and 46589854319 (58ebf58), every job green). Done 2026-12-01 (round 15, user's choice):
  `ci/darwin.sh` has no host defaults; without architectures it runs on each one whose
  `PYTHAGO_DARWIN_*_HOST` is set, so a dead Mac is left out by not setting its host. Left
  (user decision): a replacement host.
- [x] **GitHub Actions failures (2026-12-01, runs 46391375862 for b07bee7 and 46433112781
  for 8e548fc; the last green run was 2026-11-21, and the commits in between were never
  run):**
  - every `unit` job: `gofmt: py/errors_internal_test.go`, since round 12. Local checks used
    mise's Go 1.27.4 gofmt from PATH, which aligns that map literal differently. Fixed:
    the file is reformatted with go1.26.11's gofmt, and `ci/unit.sh` now calls
    `$(go env GOROOT)/bin/gofmt`.
  - `windows (amd64 Server Core, gil)`: Docker is not running on the runner ("failed to
    connect to the docker API at npipe:////./pipe/docker_engine"); a workflow problem.
  - windows amd64 (gil, ft), since b07bee7 or earlier: `TestCloseFullSendBufferTLS` ("the
    writer closed without waiting to send close_notify: close is not graceful") and
    `TestSendWaitingForDrainRaises` ("raised ClientDisconnected at 7; want at 6"). Neither
    reproduces on the native Windows 11 host or under Wine.
  - `TestTransportSendfile` (new in round 14): on windows amd64, after a cancel
    GoEventLoop's connection is closing (`aio_test.go` step "cancelling TransmitFile
    aborts the connection"), likely Go's TransmitFile on Server editions aborting as the
    proactor's does (unverified); on windows/arm64 the TLS cancel step counted no block
    (`('GoEventLoop', 100)`), which is correct for GoEventLoop's Go copy with a small send
    buffer: the assertion now allows it.
  - `TestPyreqwestLoops/pythago` on windows/arm64 ft: a connect error, once.
  Done 2026-12-01 on the debug branch `debug/windows-ci` (journal 2026-12-01, windows-2025):
  the workflow starts the Docker service (actions/runner-images#13729); a cancel of
  GoEventLoop's Windows sendfile aborts the connection on server editions (TransmitFile,
  as the proactor's), and `GoEventLoop.set_sendfile_buffered(True)` copies instead, which
  keeps it (user decision: TransmitFile by default); `fillSendBuffer` leaves a write in
  flight; the drain test accepts the next send on Windows, where a held-back send
  completes at a reset. The pyreqwest error
  (WSAENOBUFS) did not recur in three runs. Left: the Docker start itself has not been
  exercised (the service was running in every debug run).
- [x] **asgi `TestLoopThreadUploadNotAllocated` over its bound on free-threaded builds
  (2026-12-06, round 23 gate):** done 2026-12-06 (r23a). The excess was new request
  scopes, not the read path, and 3.13 has it too. A request the loop thread releases
  last (the `body` py.Func's unref after ServeHTTP's `finish`: 18-27% of requests with
  the poll barrier on, none with it off) goes back into the loop thread's P's private
  slot of the request pool (`sync.Pool`), which ServeHTTP's Get on another P cannot
  take. That Get makes a new scope, whose bytes lane and receive buffer grow again:
  about 425 KB at 200 KiB, 1,415 B per upload over 300. `uploadBytes` now runs at
  GOMAXPROCS 1, as the other pool tests do: 200 KiB measured 1,570-1,589 B in 300 runs
  (3.13, 3.14t and 3.15t, arm64 and amd64 under qemu). The heap-chunk control still
  fails: "a posted 204800-byte upload allocates 510720 bytes". Not changed in asgi: a
  server keeps at most about one scope per P, and two GCs clear them. — *source: journal
  2026-12-06, r23a*
- [ ] **bao: generated `symbols_<os>_<arch>.go` trips go vet's unsafeptr rule in user
  modules (2026-12-06, release review):** `unsafe.Pointer(table)` (e.g. line 1470 for
  linux/arm64); users must run `go vet -unsafeptr=false` on the generated package (README
  says so). bao's to fix; send to the bao agent. Same root as the 2026-11-26 item above.
- [ ] **PBS license bundle refresh:** when `pbs.DefaultRelease` changes, run `go generate
  ./internal/pbs` (reads all full archives through zstd, about 3 GB) in the same change;
  `go run ./internal/pbs/internal/mknotices -o internal/pbs/licenses -check` verifies it.
  Optional: a CI job for the check (needs zstd). — *source: journal 2026-12-06, r24l*
- [ ] **aio `TestLoopsOnThreads` failed once under Wine ft (2026-12-01):** "Task was
  destroyed but it is pending!" for an `IocpProactor.accept` task (stock proactor on
  threads); 20 of 20 passed afterwards on the same and the previous build. Watch it.
- [ ] **Native Windows tier, follow-ups (2026-11-29):** `ci/windows.sh gil|ft` runs the
  windows/amd64 tests on a Windows host over ssh (`PYTHAGO_WINDOWS_AMD64_HOST`), with
  `ci/windows-run.ps1 -Fusion`. User decision: whether the GitHub Actions `windows` jobs
  pass `-Fusion` too (they don't; the Wine and native tiers do). There is no native
  windows/arm64 host. The host must have Smart App Control off (it blocks the unsigned
  test binaries, by cloud reputation, so some run and some don't). — *source: journal
  2026-11-29, native Windows tier*
- [ ] **Only if VTs are revived** (frozen; see the 2026-11-15 decision):
  - Locks held by a VT deferred during a nested run still deadlock a pinned waiter. Needs Go
    callbacks off the carrier stack, with C-API calls forwarded to the VT.
  - GC cost scales with live thread states: share heaps per carrier, bound live thread
    states.
  - Fail-closed thread-state recycle and handle-table identity, before turning pooling
    back on.
  - Save and restore the OpenSSL error queue per VT, don't park inside foreign C
    callbacks, use ≥ 64 KiB stack guards.
  - Socket edge cases: sticky O_NONBLOCK, MSG_WAITALL, short sends, one dup per wait.
  - amd64 context switch, darwin validation.
- [x] **Remove the experimental combiner before a release:** done 2026-11-30 (round 13, user
  approval): the glue's `pythago_comb_*` section (214 lines) and `py/spike_combiner.go` are
  gone; glue/prebuilt rebuilt and reproduced (`ci/glue.sh`, `ci/darwin.sh glue`), ABI
  unchanged (6: no shared structure changed). Correction to this item's premise: a NULL
  arena is not combiner-only (Go passes one whenever no payload is non-empty, a call
  scope's lane starting without memory); what only the combiner used was reading a
  payload as an address. `value_new` now reads `""` for an empty payload and an arena
  offset otherwise. `TestBuildNilArena` (control: a glue raising on a NULL arena fails it,
  and no other py test). The attic's `sinline -cres` needs the code from git history.
- [ ] **Finalize hang after asgi tests on darwin/amd64 3.14t (seen once, old binary):**
  not reproduced in 890 runs of the current tree (2026-11-18). `internal/testwatch` now
  fails a hung Init or Finalize after a bound with native threads and goroutines, so a
  recurrence shows up as a tier failure. Hypothesis: finalization waited on a lock held
  by a daemon thread parked in `PyThread_hang_thread`. Reading darwin samples needs
  libpython symbol names (bao-local `bao_<hash>_local_N`): a symbol map from bao, if
  wanted. Evidence: `.agents-workspace/tmp/r3/maclhang/`. — *source: journal
  2026-11-18, Finalize hang; journal 2026-11-18, TestMain watchdog*
- [x] **aio `TestLoopCloseAbortsOpen` flaked on native Windows (2026-11-30):** fixed in the
  test. Its "flushing" transport was given 16 MiB for a peer that never reads, on the
  assumption that the socket cannot take that much; Windows's loopback sometimes did (2
  of 20 package runs, 149 of 200 to 0 of 200 in one process), the writer finished before
  the close, and the connection was no longer tracked. Fixed socket buffers do not bound
  it (with SO_SNDBUF/SO_RCVBUF 64 KiB, 1 MiB still drained 49 of 50 times). The test now
  queues 16 MiB at a time until the writer's queue stays non-empty, and checks that the
  peer reads all of it. Control: a 1 MiB one-shot payload fails 48 of 50 natively; the
  same in 1 MiB chunks with the loop 0 of 50; the fix 0 of 50.
- [ ] **Wine 11.21: wineserver assertion in `set_fd_events` under the aio tests (2026-11-30,
  ft, arm64):** `wineserver: server/fd.c:1612: set_fd_events: Assertion
  'poll_users[user] == fd' failed.`, once in a few runs of the whole aio package; the
  test process then hangs for good (wineserver gone, so `-test.timeout` cannot end it).
  The same loop saw `TestSockMethods` fail once (message not kept) and
  `TestChannelPendingResultReleased` count -1 once in the gate (that one was the test's
  own race, on every platform, fixed 2026-12-01; journal). Log:
  `.agents-workspace/tmp/r12-dup/wineaio/hang-wineserver-assert.log`. A Wine defect; a
  report to WineHQ would need a reproducer outside pythago.
  Round 20 gate (2026-12-04, gil): the tier hung three times, twice silently in py's
  tests and once on this assertion in aio's; every package passed when run one at a time
  from the same binaries (journal). Compare against round 19's binaries before blaming
  Wine alone. Round 21 (2026-12-05): hung once more (py, fusion on); the next full run passed, and the py binary passed 12 of 12 standalone runs. `.agents-workspace/tmp/r21-winecatch.sh` dumps a hung container's processes.
  Round 22 (2026-12-05, r22w): the py hangs were a separate deadlock, not this assertion: Wine runs FLS callbacks under `fls_section`, and the glue's waited for the GIL; fixed with a reaper thread on Windows GIL builds (journal 2026-12-05, the Wine gil hang is a lock cycle). Only the aio `set_fd_events` assertion remains here. The tier now runs with `WINEDEBUG=-all,err+sync`, so a lock hang names its critical section after 60 s.
- [ ] **Free-threaded Windows under Wine: a Do thread's exit can deadlock (2026-12-06,
  r23w):** a reaper is not an option on free-threaded builds: their objects (biased
  refcount `ob_tid`) and mimalloc pages are keyed on the TEB address, which
  `PyThreadState_Clear` gives up and the next thread gets once the exiting one ends
  (`TestFtThreadStateClearedBeforeTebReuse`; with a reaper, 541-580 new threads per run ran
  Python on a TEB whose old state was not cleared). So the FLS callback clears on the
  exiting thread, and under Wine (`fls_section` held across FLS callbacks) that still
  closes a cycle through a stop-the-world (QSBR's array growth in `PyThreadState_New`)
  and an attached thread waiting for the loader lock. `TestFlsReaperNoDeadlock` keeps
  skipping on ft under Wine; native Windows is unaffected. No fix in the glue alone: Wine
  would have to release `fls_section` around callbacks (an upstream report is the user's
  call), or Go would need a hook before a locked goroutine's thread exits. Two of 13
  observed stalls had the exiting thread in another FLS callback (not identified). —
  *source: journal 2026-12-06, free-threaded builds cannot hand an exited thread's state
  to a reaper*
- [ ] **py.Main child crash at exit, native Windows 3.13 (2026-12-06, r23w):** aio
  `TestSubprocessAndPipes` "communicate": the child faults (0xc0000005, reading freed
  memory) in `Py_RunMain` after `sys.exit(3)`, at python313.dll+0x3bfa0; about 1 in 500
  runs, the same with round 21's glue (before the reaper). Not seen on ft, 3.15 or Wine.
  — *source: journal 2026-12-06, TestThreadStateFreedAtThreadExit recheck*
- [ ] **Wine 11.22 arm64 regression zeroes V16-V31 on SetThreadContext without
  CONTEXT_FLOATING_POINT (reported 2026-11-20):** Wine commit `5484caec5e` (MR !12587), still at
  master 2026-11-18; 11.21 is clean and a one-hunk revert fixes it (journal 2026-11-19).
  It caused the lost asgi chunk under Wine. (a) Reported to WineHQ Bugzilla (ntdll) by
  the user on 2026-11-20 from `.agents-workspace/tmp/r5/winechunk/WINE-BUG-DRAFT.txt`;
  watch it for a fix. (b) The
  Wine tier is pinned to 11.21 (`ci/windows-wine.Dockerfile`); move past 11.22 only to a
  release that fixes it. — *source: journal
  2026-11-19, Wine 11.22 regression*
- [ ] **asgi per-core gap:** inline asgi does 58.5k req/s against uvicorn's 72k on one core (87% with 4 processes); the remaining cost is mostly net/http's per-request user time. *source: JOURNAL "Spawned worker processes for asgi"*

Added by good-sleep on 2026-11-17 (journal Work summary, 2026-11-14 to 11-17):

- [ ] **Free-threaded (3.14t) inline scaling:** 2.88× on 4 cores after interning,
  per-worker scope values and recycled requests (2026-11-18: hello 174k → 204k req/s;
  212.5k and 25.8 allocs/req after the dispatch arena; uvicorn 4.26×, net/http 3.34×).
  Measured 2026-11-18 and not adopted: idle-worker dispatch (0.999-1.002 at 2 and 4
  cores). GOMAXPROCS 2N on N cores: +5.1% at 4 cores, +7.9% at 2, −8% at 1 (gil −6%),
  p99 +40% at 4 cores; most of it is the spare P (keeping `Workers` = cores keeps the
  throughput and about 60% of the p99). Options, each a default change for the user:
  `Workers` defaulting to the core count with a spare P; a C-side respond queue. Also:
  a GOGC note (GOGC=800 measured +8-13% before). `scope["asgi"]` stays one dict per
  worker (user decision 2026-11-18). — *source: journal 2026-11-18, 3.14t inline asgi;
  journal 2026-11-18, idle-worker dispatch*
- [ ] **Borrow arena leftovers (steps 1-4 landed 2026-11-19/20; design
  `.agents/docs/arena-design.md`):** the unexplained LoopThread hello cost on 3.13 after
  step 3 (ratio 0.989); (done 2026-11-25: `TestSharedLanePublishesCountedChunk` catches
  S2, through the `published` hook in `grow`'s `publish`); (done 2026-11-26: wsgi /hello 13 → 4 allocations,
  `held` from a lane, the sharded registry; journal 2026-11-26). — *source: journal 2026-11-20, asgi requests on arena scopes;
  journal 2026-11-20, wsgi requests on arena scopes*
- [ ] **OwnedBuffer and body-path leftovers (lease costs cut and the inline first chunk
  moved to the request's lane, 2026-11-20; design `.agents/docs/arena-design.md`
  section 8):** (LoopThread first chunk: done since 2026-11-20. It is read to the
  declared length into the bytes lane, as inline (`readFirstChunk`); `readChunk` is left
  only for a `receive()` chunk while the receive buffer is lent. Re-measured 2026-12-04:
  +6-7% req/s at 100 B, p99 at parity; the larger p999 is the GOMAXPROCS=1 scheduler
  item below, journal 2026-12-04.) aio lease messages (`*py.OwnedBuffer`, `*py.String`)
  make no owned Object since 2026-12-02 (`internal/pyref`; journal 2026-12-02). The per-lease `runtime.Pinner` and the `goBufs`
  map are gone since 2026-12-04: GoBuffers are pinned by reused slots (`goBufSlots`, token
  = generation and index), Go→Python Workers1 0.72 of the time, 5 to 4 allocations (journal
  2026-12-04). Not done, by decision: a
  memoryview request body (ASGI requires `bytes`, and the prototype was no faster).
  — *source: journal 2026-11-20, OwnedBuffer leases*
- [x] **LoopThread tails at GOMAXPROCS=1: fixed in asgi (2026-12-04).** The loop
  thread, in `respond` and `body`, waits for a network poll at most every 250 µs
  (`asgi/netpoll.go`: a pipe whose reader goroutine waits in the network poller).
  Without the loop goroutine to hand off to, the P runs out of work of its own and
  polls. 100 B uploads, one core: p999 24-29 ms → 2.4-2.5 ms, req/s +22%, p99 2.2-2.3
  → 2.1 ms; GOMAXPROCS=2 ft p99 9.2 → 2.6 ms; inline unchanged. Cost: CPython 3.13
  64 KiB uploads on one core lose 4-8% req/s (median; bimodal, some rounds gain), as
  the P reads more bodies before the loop copies them (L2 refills ×3.8); their p99
  halves and p999 falls from 21-26 to 3.5-3.9 ms. Windows: no barrier (its pipes are
  not in the poller), so the old tails remain there. — *source: journal 2026-12-04,
  LoopThread waits for a network poll*
- [x] **Stale numbers after the LoopThread poll barrier (2026-12-04):** re-measured 2026-12-05 (round 22, r22b): LoopThread 56.3k against 58.9k inline (3.13, one core; was 46.5k against 58.5k); LoopThread 64 KiB with the fusion: p99 3.0-4.3 → 2.6-3.1 ms, req/s +22-53%. README, `asgi.Options.LoopThread` and arena-design.md section 15 updated. — *source: journal 2026-12-05, after the LoopThread poll barrier*
- [x] **64 KiB uploads depend on core placement: explained 2026-12-06 (round 23, r23b).**
  The host's cores form two clusters (0-9 with an 8 MiB L3, 10-19 with 16 MiB; no SMT).
  r22b's core 5 with load on 6,16 put one load core in the other cluster (the server's
  `recv` copies the body across: +4-5 µs per 64 KiB in the kernel) and the server in the
  cluster with half the L3 (LoopThread 64 KiB 21% slower even with all load in cluster 0;
  at 16 connections only 6%). Rule: server and load in one cluster, preferably 15-19
  (server 15 or 17, load on the others). README's FusedBytes bullet and arena-design.md
  section 15 corrected; `bench/http/run.sh` has a placement comment. — *source: journal
  2026-12-06 (round 23, r23b)*
- [ ] **Re-measure the cross-cluster published numbers on one cluster.** Not 64 KiB
  uploads, so left alone by r23b, but taken with the server in cluster 0 and the load in
  cluster 1: README's LoopThread hello 56.3k against 58.9k inline and
  `asgi.Options.LoopThread`'s doc (r22b A3: core 5, load 15-19), and README's bench-http
  tables (server core 7, load 15-18; the 64 KiB response and 16 KiB upload rows most of
  all). Both sides of each comparison share the placement, so ratios are less affected
  than absolutes. Next bench-http run: `BENCH_SERVER_CPU=15 BENCH_LOAD_CPUS=16-19`.
  — *source: journal 2026-12-06 (round 23, r23b)*
- [ ] **bench-http's default cores cross clusters (ask the user before changing).**
  `bench/http/run.sh` defaults to server 5, load 15-19, and the bench-http skill's
  Step 1 and example (7 / 15-18) do too. Proposed: default to 15 / 16-19, and add to the
  skill's Step 1 that the server and load cores must share a cluster
  (`/sys/devices/system/cpu/cpu*/cache/index3/shared_cpu_list`). r23b recorded the
  recommendation as a comment in run.sh only. `bench/uvicorn/run.sh` (5 / 15-19) is the
  same. — *source: journal 2026-12-06 (round 23, r23b)*
- [ ] **ft LoopThread 64 KiB fusion gain on one cluster has one clean series** (r22b C2,
  1.217); r23b's Cp run (1.271) had 53-84% foreign time on the load cores. Re-run on a
  quiet host if the 22-27% range is quoted again. — *source: as above*
- [x] **Go-owned `bytes` (the fusion): landed as an opt-in, `py.Config.FusedBytes`
  (2026-11-20).** Allocator `internal/fusion` (per-chunk Go allocations, released when
  idle), glue hook and reader check, `asgi` bodies; `.agents/docs/arena-design.md`
  section 15. Linux tiers passed (`ci/unit.sh gil` and `ft`, arm64 and amd64 under qemu);
  all 12 `glue/prebuilt` objects rebuilt and reproduced.
  - [x] **Gate (2026-11-20, gate 9):** every tier passed on the fixed tree: `ci/unit.sh`
    gil and ft, `ci/windows-wine.sh` gil and ft, `ci/darwin.sh` gil and ft on arm64 and
    amd64, each with its fusion passes. Gate 8 found the Windows ft startup-check deadlock
    under `py.Main` from `init()` (journal 2026-11-20), fixed in `py/fusion.go`.
  - [ ] **Unexplained ~2% (90 ns) on 100-byte inline uploads against proto18,** in process
    (5020 against 4930 ns/op, gil core 7); not the main-interpreter check (measured
    without it). GIL `FreePath/inst` +3% against proto18, of which about 2 points appear
    with no hook installed (binary placement); no `perf` access on the host to count
    instructions.
  - [x] **Free-threaded, up to `idleKeep` (2) empty chunks stay held** until some
    collection gives them a grace: fixed 2026-11-26 (a stop-the-world pause,
    `fusion.Pause`, works under `gc.disable()`; `TestFusedBytesGCDisabled`,
    `TestSweeperTouched`). They resolve on Windows (2026-11-26, windows/arm64 3.14t under
    Wine: `TestFusedBytesGCDisabled` passes with one pause). Unverified on darwin (the
    session had no ssh access to the macOS hosts); else `Collect`, and gc-disabled chunks
    stay held there.
  - [x] **A LoopThread post never converted (the loop closed) keeps its slot,** as a lease
    keeps its request: fixed 2026-11-25 (`TestDroppedBodyPost`); since 2026-11-26 the
    lease and the fused body are `aio.Dropper`s that aio drops.
  - [ ] **Follow-ups of the dropped-post fix (2026-11-25):** (cost measured 2026-11-26:
    LoopThread 0.987-0.994 of the previous tree, but paths the fix does not touch read
    0.993-0.997 in the same runs, so at most about 0.5 points are the fix's; journal
    2026-11-26). Done 2026-11-26: tests for fused `"b"` and `readPosted` posts
    (`TestDroppedReceivePost`); aio discards completions after close and closes dropped
    dialed/accepted connections, `release` after close closes at once, asgi inline
    `worker.done` after detach (`TestReleaseAfterLoopClose`, `TestPostAfterLoopClose`,
    `TestDroppedConnClosed`, `TestReleaseAfterClose`). Done 2026-11-26 (round 3):
    `close_loop` aborts the connections and closes the listeners Python left open
    (`TestLoopCloseAbortsOpen`, `TestLoopCloseOpenTransportsPython`), and detach closes
    the inline `worker.serve` reference (`TestCloseReleasesWorkers`). Left:
    `closeAttached` attaches to the main interpreter (wrong for a loop in a
    subinterpreter, which nothing runs today). Done 2026-11-26 (round 4): an abort (goaio `abort`,
    `close_loop`) closes a TLS connection's socket under the `tls.Conn`, without
    close_notify, as asyncio's SSL transport aborts, so it never waits for the network on
    the loop thread (`TestAbortFullSendBuffer`, `TestCloseFullSendBufferTLS`); requests
    that reach a worker after its loop closed (inline queued or submitted later,
    LoopThread and WebSocket posts) are answered 503 and released (`TestLateRequest`).
    Done 2026-11-27 (round 5): a connection Python closed before `loop.close()` gets
    `flushGrace` (5 s, from close_loop) to finish its flush, then its socket is closed,
    close_notify included (`TestLoopCloseBoundsFlush`, `TestLoopCloseBoundsCloseNotify`;
    stock asyncio flushes nothing after `loop.close()`), and the writer releases what it
    never sent (`TestWriteAfterWriterFailed`); a WebSocket whose task outlived its loop
    (created while `asyncio.run` was cancelling the others, so never cancelled) is closed
    with 1012, a started denial is cut off, and a task cancelled at shutdown closes with
    1012 instead of 1011 (`TestWebSocketOutlivesLoop`); every "r" and "w" post carries a
    `headLease` whose Drop answers its request at once: 500 after a failed poll, 503
    during Close (`TestDroppedPost`). py copies a lease of 256 B or less into the call's
    arena, as a `[]byte`, which took the headLease's cost on LoopThread hello from 0.991
    to 1.000 (`TestLeaseCopiedThenReleased`).
  - [x] **A failed poll kills its asgi worker for good (found 2026-11-27, round 5):** done
    2026-11-27 (round 6). aio's `Loop.OnPollFailed` marks the worker down before the
    poll's Drops. Requests are routed around it (`pick`, `reassign`), and its slot restarts
    on the same thread with a new loop and its own lifespan startup. The backoff is 10 ms,
    doubling, capped at 5 s, and reset after 30 s of service. A request that finds no
    worker waits for one, or gets 503 "no worker is available" if a restart fails first.
    "server is shutting down" is said only during `Close`; a request lost otherwise gets
    500. Tests: `TestRestartAfterFailedPoll`, `TestRestartBackoff`,
    `TestCloseDuringRestart`, `TestFailedPollUnderLoad`. The loop itself can't survive a
    failed poll: it loses every completion of the batch (journal 2026-11-27, round 6).
    A crashed worker's lifespan shutdown never runs (asyncio.run cancels main), while its
    restart runs lifespan startup again: kept, as stock does the same (uvicorn's
    `Server._serve` has no `finally` around `shutdown()`, and its multiprocess supervisor
    and gunicorn's arbiter start a replacement that runs startup; journal 2026-11-27,
    round 7).
  - [x] **asgi logs "Exception in ASGI application" with the `CancelledError` traceback
    for every task cancelled at shutdown** (HTTP and WebSocket; found 2026-11-27). Closed
    2026-11-27 (round 6), as stock does the same, by the user's decision. uvicorn 0.54's
    `run_asgi` (h11 `h11_impl.py:414-416`, httptools `:425-427`, the WebSocket impls) logs
    every task it cancels at shutdown at ERROR, with the traceback, after one ERROR
    summary, "Cancel N running task(s), timeout graceful shutdown exceeded"
    (`server.py:302-305`). A quieter variant (one WARNING, the tracebacks at DEBUG) was
    written and dropped.
  - [x] **WebSockets at Close get no `websocket.disconnect` first (found 2026-11-27):**
    done 2026-11-27 (round 7). `Shutdown` stops as uvicorn 0.54's does: each open
    WebSocket is closed with 1012 and its application receives `websocket.disconnect`
    (1012); running tasks get `Options.ShutdownGrace` (no limit by default, as
    `--timeout-graceful-shutdown`; Close's ctx cuts it), the rest are cancelled, and the
    lifespan shutdown runs last. Tests: `TestShutdownPoliteWebSocket`,
    `TestShutdownRudeWebSocket`, `TestShutdownCutByContext`, `TestShutdownLateAccept`,
    `TestClose*`. By the user's decision the default stays no limit, so `asgiserve` waits on SIGINT for
    an application that never returns (uvicorn's way out is a second Ctrl+C; asgiserve
    has none). The graceful stop is now `Server.Shutdown(ctx)`, and `Server.Close()` is
    the way out, as uvicorn's second Ctrl+C: it ends the grace, skips the lifespan
    shutdown and lets `asyncio.run` cancel what still runs, alone or during a Shutdown,
    and is safe after one; asgiserve calls it on a second SIGINT (a SIGTERM never
    forces, as in stock). A handshake still CONNECTING at `Shutdown` or `Close`, or
    reaching the worker during the grace, gets a 500 at once, and its application's
    accept raises ClientDisconnected, as in stock (round 8).
  - [x] **SSE (audit 2026-11-28, journal "SSE audit" and "SSE fixes"):** G1: HTTP send()
    raises `ClientDisconnected` once the client has gone (ASGI 2.4), and what that causes
    (one link: Starlette's `ClientDisconnect`) isn't logged. G2: `Options.StopHook`, called
    on each worker's loop as the stop begins (sse-starlette's `AppStatus.should_exit`),
    and asgiserve `-stop-hook` and `-timeout-graceful-shutdown`. G3: `Options.HeadFlush`
    ("first-body", "suspend", "immediate"; asgiserve `-head-flush`). G4: a chunk ring and a
    double-buffered queue, 0-1 B per burst event.
  - [x] **`Options.HeadFlush`'s default (2026-11-28):** the user kept "first-body".
    "suspend" costs 2-5% of plain-request throughput inline and 3-8% on the loop thread
    (HTTP A/B, journal "SSE fixes"), so it is documented for streaming apps instead.
  - [x] **The SSE fixes' tree is 1-2% slower on uploads than 3db7b32 (2026-11-28):**
    measured 2026-11-30 (round 12), in process: `BenchmarkUpBisect` (ServeHTTP into
    `uploadecho`, 16 and 256 KiB, inline and LoopThread), 3db7b32, e67858d and the round 12
    tree interleaved, 8 rounds, cores 7-8, neighbours at most 2% busy. e67858d is 1.8%
    slower on 16 KiB inline (paired 1.011-1.032), within 1% elsewhere; the round 12 tree
    is +0.5% there (1.000-1.021) and 2-8% faster on the rest. Round 8 and G1-G4 share one
    commit, so they were not separated; with the gap closed, not pursued.
  - [x] **aio's per-iteration poll allocates 4 objects (2026-11-28):** done 2026-11-28
    (round 9). poll builds a flat list (token, kind, a, b per completion) into a reused
    `py.ListResult` (no `*py.Object` and cleanup per poll), reuses its slices, the
    batch's array and its timer: an empty poll 4 → 0 allocations, 8 events 33 → 8, a
    paced SSE event 4 → 0. (Done 2026-11-29, round 11: `sel_poll` returns a flat list into
    a reused `py.ListResult`, 0 allocations empty and with 8 events, from 4 and 25;
    `TestSelPollAllocs`.) Left: the token's box (8 B per completion with a token of 256
    or more), and, found by reading, evData's `[]byte` (24 B), evError's string (16 B), a
    count or handle of 256 or more, and a GoSelector fd of 256 or more. All need a py API
    such as `(*ListResult).BuildArgs([]py.Arg)` (user decision: new public API).
  - [x] **`Config.Files` imports trust a `.pyc` by its magic number alone (2026-11-28):**
    `get_code` validates the header as `SourceLoader.get_code` does (timestamp with
    the source's mtime and size from an Init-time table, hash per
    `--check-hash-based-pycs`) and falls back to the source; a no-mtime fs checks the size
    only (journal "SSE fixes"). (Done 2026-11-29, round 11: `.opt-1`/`.opt-2` pycs are read
    under -O/-OO and the plain one is not, as stock; `sys.pycache_prefix` is ignored on
    purpose, since pythago writes no pyc; `TestFilesPycOptimize`.)
  - [x] **A forced stop for Windows workers (2026-11-27):** done 2026-11-28 (round 10).
    `workers.Options.Force` makes Spawn force its workers (a `'f'` byte on each worker's
    stop pipe, every OS; on Unix also a SIGINT after the SIGTERM), and `workers.Forced()`
    is closed in the worker, also on a SIGINT after an earlier SIGINT or SIGTERM
    (`NotifyContext` keeps listening). The stop is an `'s'` byte, EOF a polite stop;
    the pipe doesn't count as a signal, so a console Ctrl+C reaching a Windows worker both
    ways can't force. asgiserve's worker Closes at `Forced`; its supervisor still ignores
    a second signal (uvicorn). wsgiserve's supervisor forwards a SIGINT after its first
    signal as a force (gunicorn's arbiter), and its worker `hs.Close`s. (2026-11-29: the
    console rule passes natively on windows/amd64 and under Wine, `TestConsoleCtrlC` and
    `TestConsolePipeStopThenCtrlC`; asgiserve and wsgiserve vet and build for Windows and
    were smoke-tested there by hand, one Ctrl+C graceful, two forced; round 11: their
    `TestConsoleCtrlC*` tests type real console Ctrl+C events, natively and under Wine,
    through `internal/consoletest`.) Left: a Spawn worker on Unix sees an extra fd 4.
  - [x] **A `run_websocket` task collected while pending logs "Exception in ASGI
    application" (2026-11-27):** done 2026-11-28 (round 8). Stock uvicorn logs it too
    (GeneratorExit, then an unraisable "Event loop is closed"), but its flow can't leave
    such a task and its process exits; in a long-lived host the collection lands inside a
    later server's life. `run_websocket` and `run` return quietly on a closed loop;
    asyncio's "Task was destroyed" stays (`TestWebSocketOutlivesLoop`).
  - [x] **A/B round 6's worker restart (2026-11-27):** done 2026-11-28 (round 8), base
    8410daa against 3db7b32 (rounds 6 and 7), all four modes: no cost. New/base medians
    0.996-1.029; LoopThread hello read 0.991 in the first run, and 0.999 (0.960-1.041,
    5 of 10 pairs below 1) in a 10-round rerun of that cell (journal 2026-11-28, round 8).
  - [x] **Who releases a value `Loop.Post` never converts (user question 2026-11-26):**
    done 2026-11-26, `aio.Dropper` (aio/drop.go): aio calls `Drop` once on each Dropper
    of a value never delivered; asgi's tracking list is gone. Journal 2026-11-26, "aio
    drops what it never delivers".
  - [ ] **`aio.Dropper` follow-ups (2026-11-26):** a failed poll's conversion drops
    every Dropper of the batch, because py does not report how far `From` got, which is
    why a Dropper must be new with each post (exact drops would need py to report it).
    (Done 2026-11-26: a failed poll aborts its batch's dialed and accepted connections,
    `TestFailedPollAbortsConns`.)
  - [x] **`py.Main` honors `-X tracemalloc[=N]` (2026-11-20).** It sets
    `config->tracemalloc` back to -1 after the command line, so CPython reads the option.
    `PYTHONTRACEMALLOC` stays ignored, as in `python -I`. Tests:
    `TestSysExecutableTracemalloc`, and `TestFusedBytesTracemallocAtInit` now uses the
    real flag (the test-only `initTracemalloc` hook is gone).
  - [x] **`py.Main` honors `-X dev`, `-X faulthandler` (3.13), `-X perf`/`perf_jit` and
    `-X int_max_str_digits` (2026-11-20).** `pythago_config_new` preinitializes from the
    command line, which decides dev mode and the allocators' debug hooks, and
    `pythago_config_set_argv` resets the fields the isolated config pins. Tests:
    `TestSysExecutableXOptions`, and `TestFusedBytesDevMode` for the fusion over the debug
    hooks.
  - [ ] **Later:** a public `FusedBytes` type; fused `wsgi` bodies and `aio` channel
    `bytes`; bodies over 64 KiB. (3.15 and 3.15t: done 2026-12-03, section 13's checks
    hold on 3.15.2; journal 2026-12-03.)
  - *source: journal 2026-11-20, the fusion landed as an opt-in*
- [ ] **Free-threaded vLLM** once abi3t (3.15) or cp314t wheels exist. abi3t wheels load in 3.15t and fetchwheels picks them since 2026-12-03; it waits on vLLM and torch shipping cp315t or abi3t wheels. — *source: "vLLM check"*
- [ ] **`torch.compile` and vLLM without a disk stdlib:** they need Python's C headers, which the embedded stdlib lacks; possibly intentional (use `PYTHONHOME`). — *source: "M2 (product layout, `pythago-dist`, stdlib from `fs.FS`) done"*
- [ ] **libffi closures on 16/64 KiB-page arm64 kernels** under bao's `-linux-max-text-alignment` cap: unverified. — *source: "Spike conclusions" / Accepted risks*
- [x] **Private CPython API on 3.15 (done 2026-12-03, round 17):** checked on 3.15.2: `PyConfig._init_main` and the reconfigure path unchanged, `_PyEval_StopTheWorld`/`StartTheWorld` still exported, the fusion check's readers unchanged but the stackref tag's name; the product glue has no private thread hooks or stats. At each new minor, re-check `_Py_TryIncref*`, `pycore_stackref.h`, the stop-the-world exports and the `ob_shash` write (`glue/pythago_py.c`). — *source: journal 2026-12-03*
- [ ] **CPython 3.15, after the audit (2026-12-03, round 17; journal 2026-12-03):** `ci/unit.sh gil315|ft315` pass on Linux (shared and lto, arm64; amd64 under qemu). Left:
  - (done 2026-12-04: the GitHub Actions matrix is `[gil, ft, gil315, ft315]` in the unit, windows-build, windows and darwin jobs; Server Core stays gil only. The first run on GitHub is the first full `-mode lto` unit tier and the first darwin/amd64 run for 3.15; journal 2026-12-04);
  - (done 2026-12-04, round 18: prebuilt cp315/cp315t glue, 12 new objects in `glue/prebuilt` for Linux, darwin and Windows, arm64 and amd64; shared-mode 3.15 images build without LLVM; `ci/glue.sh` and `ci/darwin.sh glue` reproduce them);
  - (done 2026-12-04: darwin, `ci/darwin.sh gil315|ft315` pass on arm64, no Intel Mac for amd64; the ctypes hook's `TestExtensionShim*` pass on both);
  - (done 2026-12-04: Windows, `internal/layout` has 3.15 and 3.15t Windows definitions, equal to 3.14.10's; `ci/windows.sh gil315|ft315` (amd64, native) and `ci/windows-wine.sh gil315|ft315` (arm64, Wine) pass; an abi3t extension loads on both builds through the image's adjacent `python3t.dll`, as PBS has no `abi3t-compat` directory; checked by hand);
  - (done 2026-12-04, round 19: `py`'s `TestAbi3tExtension` imports bcrypt 5.1.0's `cp315-abi3.abi3t` wheel (PyModExport only; on Windows it imports `python3t.dll`) on 3.15 and 3.15t in every tier: Linux arm64 and amd64, Wine, native Windows, darwin/arm64. Left: darwin/amd64 skips, as no abi3t wheel on PyPI has a macOS x86_64 build (bcrypt and cryptography dropped Intel macOS); recheck when one appears, or compile a tiny abi3t extension there with Xcode (user decision); journal 2026-12-04, abi3t regression test);
  - (done 2026-12-04, round 20: `py.Main` on 3.15 and 3.15t preinitializes as stock `python -I`: `-X utf8=0` turns UTF-8 mode off, the LC_CTYPE locale comes from the environment and a C locale is coerced (PEP 538); `PYTHONUTF8` stays ignored, as in `python -I`. 3.13, 3.14t and `py.Init` unchanged. `TestMainUTF8Mode`; journal 2026-12-04, py.Main honours -X utf8=0);
  - (audited 2026-12-04, r20p: PEP 788 not adopted. `owned_delete`'s guard is sound under `py.Finalize` (the `alive`/`deleting` handshake), but under `py.Main` nothing clears `alive`, and `Py_IsInitialized() && !Py_IsFinalizing()` is check-then-act. A Do thread's OS thread exiting while `Py_RunMain` finalizes (a goroutine that locks its thread, calls Do and returns still locked; pythago's own code never does this) hangs forever in the key destructor, on 3.13, 3.14t and 3.15t alike. A PEP 788 guard fixes it on 3.15+ only (12 prebuilt objects); a Go-only atexit hook in `setup` for `py.Main` that runs `pythago_py_stopping` detached fixes it on every version. Done 2026-12-04 (round 21, r21m): `setup` registers the hook for `py.Main` first (it runs after Setup's and the command line's atexit callbacks; unregistered in forked children); `TestMainAtexitWaitsForOwnedDelete` (Linux only so far). Revisit the guard when 3.15 is the floor, where it could replace `alive`/`deleting`. Journal 2026-12-04, owned_delete races Py_RunMain);
  - (done 2026-12-04: the stdlib compile's cost per module, measured on GitHub's 4-core runners at 3-4 s (3.13), 13-17 s (3.14t) and 7-13 s (3.15) per image, was the pool replacing a worker per module one at a time; compileall's workers now fork a child per module instead: 2.3, 3.0 and 3.0 s on 4 pinned cores, same bytes; journal 2026-12-04, stdlib compile forks).
- [ ] **(user decision) `py.Main` before 3.15 keeps LC_CTYPE "C" and forces UTF-8 mode**, unlike stock `python -I`, which sets LC_CTYPE from the environment and honours `-X utf8=0`; it also accepts an invalid `-X utf8=x` that stock rejects (`Fatal Python error: preconfig_init_utf8_mode: invalid -X utf8 option value`). 3.15's change could be applied to 3.13 and 3.14t too, but there UTF-8 mode is off by default under a UTF-8 locale (stock 3.14t `LC_ALL=C.UTF-8 python3.14t -I` reports `utf8_mode 0`), which changes `sys.flags.utf8_mode` for every `py.Main` child. — *source: journal 2026-12-04, py.Main honours -X utf8=0*
- [ ] **macOS extension shim, after the lazy load (2026-11-18):** the shim loads at the
  first extension import, dlopen of a library not loaded yet, C API lookup through ctypes,
  subinterpreter creation or fork (pyrun empty script and `import ctypes` 0.043 s, were
  0.40 and 0.38 s). Done 2026-11-19: a failed load looks like stock ctypes (`hasattr`
  False, cause on attribute/item lookups); non-Py names by attribute or item through
  `CDLL(None)` don't load it; a subclass shadowing `_handle` loads it eagerly. **User
  decision:** the first-load cost is dyld's library validation (`F_CHECK_LV`), not ours; a
  patched-trie constant-content shim (scratch prototype,
  `.agents-workspace/tmp/r5/shim3/exp/proto/`) cuts it to 0.24 s with a new file each time
  (A) or about 3.5 ms with a persistent cache file dyld loads (B: location, config and
  trust rule to decide; would allow loading eagerly again and retiring the lazy hook).
  Done 2026-12-02: `PY_TIMEOUT_MAX` is exported on Linux and macOS (rule
  `^(_?Py|PY_TIMEOUT_MAX$)`, `TestExtensionShimExports` on both). Won't do: non-Py names
  through `in_dll`, `_FuncPtr`, prototypes and `_ctypes.dlsym` still load it, by design:
  the getter cannot see the name, ctypes's types and metaclasses are immutable, and the
  only hook that sees the name first (the `ctypes.dlsym` audit event) is a permanent audit
  hook (+54-72 ns per ctypes call on 3.14, +57-64 ns per `sys._getframe`). Done 2026-12-04: an OSError from `_ctypes.dlsym` for a C API name carries the load's
  error as its cause too (a wrapper installed with `_ctypes`, put back at the load;
  +17-50 ns per call only while the shim is not loaded). Left: errors from `in_dll`,
  `_FuncPtr` and prototypes have no cause (immutable types, see above); first fork pays
  the load; Go/purego loading
  of a Py*-binding library must trigger the load itself (needs an exported `py` function:
  the user's API call); no lib-dynload. Option B (persistent cache, about 3.5 ms) would
  retire all of these at once. The hook relies on ctypes's
  `CDLL.__getitem__`, `_handle` and `CDLL._load_library`: re-check on each CPython bump.
  Executable exports would need Go linker or bao work. — *source: journal 2026-11-18,
  macOS shim loads lazily; journal 2026-11-19, macOS shim failed load; journal 2026-12-04, macOS shim: _ctypes.dlsym's OSError carries the cause*
- [ ] **Subinterpreters, leftovers (done 2026-11-19 via a frozen `encodings` stub):** on
  Windows a subinterpreter's sys.path entries become absolute (`Z:\pythago-fs\...`), imports
  still work; files of 2 GiB or more and non-UTF-8 paths are left out of the
  subinterpreter index (done 2026-11-25: the arena path for deflated zip entries and
  `Config.Stdlib` mounts, `py/subinterp_stdlib_test.go`; its checks match the
  Windows absolute paths since 2026-11-26, through `pathlib.PurePath`). If subinterpreters ever reach Go, `Do` needs an interpreter check.
  — *source: journal 2026-11-19, subinterpreters*
- [x] **`GoEventLoop` has `add_reader`/`add_writer` (2026-11-21).** It keeps a GoSelector
  whose watchers post `EV_READY` into the loop's completion queue; `zmq.asyncio` runs on
  every loop and in ASGI apps. The `sock_*` methods are asyncio's selector loop's since
  2026-11-29 (round 11, `TestSockMethods`, against stock loops). `sock_sendfile` is native
  (`os.sendfile`) on Unix since round 12.
- [x] **`loop.sendfile()` on a `GoEventLoop` transport raises `RuntimeError` (2026-11-29,
  round 12):** done 2026-11-30 (round 13). Native: `_GoTransport` is `TRY_NATIVE` and
  `GoEventLoop._sendfile_native` hands the connection's Go writer a duplicate of the
  file's descriptor (a handle on Windows), sent after what is queued through `io.Copy` →
  `TCPConn.ReadFrom` (sendfile(2) on Linux, TransmitFile on Windows); reading pauses and
  `write()` raises during it, as stock. Fallback: `_GoTransport` is a
  `transports._FlowControlMixin`, so asyncio's `_SendfileFallbackProtocol` takes it; Go
  TLS transports are FALLBACK and pipes UNSUPPORTED, as stock. Behaviour change: data and
  EOF arriving while reading is paused are held and delivered with `call_soon` on resume,
  as the proactor does (delivering them inside `resume_reading` hung
  `TestIOProxy//proxy?via=streams/post-1MiB`). `TestTransportSendfile`,
  `TestReadsWhilePaused` (stock selector and EventLoop against both Go loops; seven
  controls, `.agents-workspace/tmp/r13a/`).
  - [x] Leftovers done 2026-11-30 (round 14), matching each platform's stock loop (stock's
    sendfile code is the same in 3.13 and 3.14): a cancel leaves the position (Unix: Go
    calls sendfile(2) at explicit offsets through the RawConn) or sets the proactor's
    (Windows); an OSError before the first byte is `SendfileNotAvailableError` on Unix
    (ENOTCONN after bytes `ConnectionError`) and raised as is on Windows; the S_ISREG
    pre-check is gone (sendfile(2) refuses non-regular files, as stock); a file queued
    after `write_eof()` goes after the end of stream, and `write()` after it raises the
    platform's message; Go TLS transports stay FALLBACK but copy in Go (2098 against
    435 MB/s, 256 MiB, median of 6), cancelling between 256 KiB blocks;
    `set_write_buffer_limits` is stock's (`add_flowcontrol_defaults`; TLS 512 KiB);
    cancel tested natively on Windows. `TestWriteBufferLimits`; controls in
    `.agents-workspace/tmp/r14a/control.sh`.
  - [ ] Not copied from stock, by design: cancelling the proactor's TransmitFile aborts the
    connection (ConnectionAbortedError, winerror 1236); GoEventLoop's stays usable on client
    editions and with `set_sendfile_buffered(True)`, and aborts too by default on server
    editions, where Go uses TransmitFile (corrected 2026-12-01, journal windows-2025). After
    shutdown the proactor's TransmitFile fails with winerror 22 (PermissionError), Go's
    falls back to a send and gives WSAESHUTDOWN (BrokenPipeError): matching it would need
    TransmitFile outside the netpoller. Unix stock's `os.lseek` behind a BufferedReader
    leaves stale read buffer (GoEventLoop shares it).
  - [ ] Under Wine 11.21: `select()` in the stock selector loop crashes with
    `Windows fatal exception: code 0x80000002` (STATUS_DATATYPE_MISALIGNMENT) in the
    Windows cancel step, so the selector loops skip it and the TLS cancel step under Wine.
    One `TestTransportSendfile` hang in the first iteration of a ft count=10 run did not
    recur in 40 runs; watch it.
- [ ] **CPython: asyncio's sendfile fallback sends the wrong bytes on selector transports
  under backpressure (found 2026-11-30, round 13) — already reported, python/cpython#160321**
  (open since 2026-10-22; it names "the `loop.sendfile()` fallback reuses one bytearray for
  every block, with only `drain()` in between"). Cause: the zero-copy writes of GH-91166
  (3.12) queue a bytearray's view, not a copy; `_sendfile_fallback` (main c52b7a85d4f5,
  `Lib/asyncio/base_events.py` L1307-1333) `readinto`s the same buffer after `drain()`,
  which waits only while writing is paused (above high water). Core developers favour
  documenting over copying; PR 159504 (gh-159503) documented "data must not be mutated
  while being sent", which the fallback itself still violates; no PR fixes the fallback
  (the only one touching it, gh-152097, enlarged its buffer to 256 KiB).
  `TestTransportSendfile` compares only lengths for fallback sends on stock selector loops.
  **Not ours to fix (user, 2026-11-30): wait for upstream.** Commented there 2026-11-30 at
  the user's request (issuecomment-7274035860): still failing on main 21f63a889466, and a
  zero-copy fix (reuse a buffer once `get_write_buffer_size()` shows its block sent), in
  prose without code; local evidence in `.agents-workspace/tmp/r13cp/`. Documented in README.md (it
  affects `GoSelectorEventLoop` and asyncio's selector loops; `GoEventLoop` copies). When
  CPython fixes it, compare the fallback's bytes on the stock selector loops again in
  `TestTransportSendfile`, and drop the README note for the fixed versions.
- [x] **asgi: a send after the request was over could livelock the worker (2026-11-29,
  round 12, found by the Wine ft tier, about 1 in 60 runs):** fixed. `body`, `respond`
  and `ws_send` return None once the request is over, and `_Request.send` (and the
  WebSocket send) raise `ClientDisconnected` on it; a write error no longer queues "d"
  before "x". `TestSendAfterRequestOver`.
- [x] **asgi: per-event garbage over 100 B/event in `TestStreamEventAllocs` (2026-11-29,
  round 12):** the queue arrays were dropped after 32 small swaps in a row, which a burst
  could reach. An array is now dropped after a second of light use (`keepQuiet`): Wine
  2-19 B/event (was up to 106), Linux 5-19. `TestStreamArraysDropped`.
- [x] **Free-threaded + fusion SIGSEGV in `TestMixedThreads` (2026-11-21, fixed in the
  glue, not bao).** `pythago_py_enter` stored the Do thread state under `owned_key` before
  `pythago_py_started` had created the key: still 0, which is the native image's TLS key
  (bao). The fusion's startup check enters Python that early, on a goroutine's OS thread
  that then goes back to Go's pool; once bao's lookup cache missed on it, its TLS went to
  the thread state's memory. The key is now created on first use; regression test
  `TestThreadStateKeyNotNativeTLS`. The "a thread that ran a Python thread must not be
  reused" rule behind `runThread` came from this bug's crash rates: the reusing design
  passes with the fix; `runThread` stays (below).
  — *source: journal 2026-11-21, the TestMixedThreads SIGSEGV was the glue's TLS key*
- [x] **`runThread` vs the earlier keep design (2026-11-21): keep `runThread`** (the
  user's decision). Do threads stay alive (pyreqwest); a Python thread's OS thread exits
  at its end, as with libc. — *source: journal 2026-11-21, `runThread` kept*
- [x] **CI follow-ups (2026-11-21):** done 2026-12-01: every item below passed in runs 46567835049 (01da81a) and 46589854319 (58ebf58), every job green
  (the Wine `TestPyreqwestThreads` error has not recurred). The next run must show:
  - windows/arm64 `TestTLS` passing (echo pattern fixed);
  - darwin amd64 `TestIOProxyConcurrent` passing (peak in-flight check);
  - `TestThreadStateFreedAtThreadExit`: failed on Windows only, twice (arm64 gil in run
    44732288299, amd64 Server Core ft in 44853895032). It now waits 30 s, keeps off the
    main thread, prints deletions slower than 5 s to stderr and says on failure whether
    the OS thread still exists: read that from the next failure or stderr line.
  - aio `TestPyreqwestThreads` under Wine ft: once "invalid HTTP version parsed"
    (GoSelectorEventLoop, multithreaded) in gate 20, then 30/30; watch whether it recurs.
  - the first run on `ubuntu-26.04`/`-arm` runners (caches start cold; the other
    architecture is built, not run: `PYTHAGO_OTHER_ARCH=build`).
  - workers `TestSpawn` on native Windows: it now waits for the killed worker to be gone
    (run 44856520533 lost a request to it); not reproducible under Wine. (2026-11-29: it
    and `TestThreadStateFreedAtThreadExit` pass natively on windows/amd64, `ci/windows.sh`
    gil and ft, 3 runs each; the GitHub runners remain.)
- [x] **workers on Windows: `socketListener.Accept` returns AcceptEx's `ERROR_NETNAME_DELETED`
  and `WSAECONNRESET`** (a client reset before the accept completed), which Go's own accept
  retries (`internal/poll` `acceptOne`). `http.Server.Serve` stops on them (on Windows
  `syscall.Errno.Temporary` covers neither), so a worker would exit. Not seen failing; retry
  them in the loop. — *source: journal 2026-11-21, CI 44856520533*. Fixed 2026-11-25
  (`acceptOne` in a retry loop; `TestAcceptRetriesReset`, `TestAcceptRetryErrors`), passing
  under Wine arm64 only.
- [x] **workers on Windows, follow-ups of the Accept retry (2026-11-25):** done 2026-11-29
  (round 11), natively on windows/amd64: a reset before the AcceptEx is posted completes
  with `ERROR_NETNAME_DELETED` (64), which the loop retries (`TestAcceptEarlyReset`; Wine
  gives `ERROR_UNEXP_NET_ERR` (59), left unretried as Go's own Accept does); after
  `SO_UPDATE_ACCEPT_CONTEXT`, getpeername succeeds even after a late reset, whose first
  read fails with 64. — *source: journal 2026-11-25, tackle-todos; journal 2026-11-29,
  round 11*

  — *source: journal 2026-11-21, CI runs 44732288299, 44784093416 and 44853895032*
- [ ] **types-pythago, user decisions (2026-11-21):** publishing to PyPI; running
  `ci/typecheck.sh` in GitHub Actions (it needs uv and network access); a LICENSE copy in
  `typing/`, since the sdist carries none; checking with pyright too (only mypy 2.4.1 is
  run). — *source: journal 2026-11-21, type annotations and types-pythago*
- [x] **Native Windows CI runs the wheel tests for the first time:** done 2026-12-01: the
  arm64 and Server Core jobs pass with the wheels (runs 46567835049 (01da81a) and 46589854319 (58ebf58), every job green; `ci/windows-run.ps1` fails when
  the wheels are missing). pyreqwest and pyzmq
  passed only under Wine arm64 (pyzmq skipped there: libzmq's `mrs pmccntr_el0` is an
  illegal instruction under Wine, stock CPython too). The amd64 and arm64 runners, and
  Server Core, are untested with the wheels. (2026-11-29: both pass natively on
  windows/amd64, pyzmq included, 3.13 and 3.14t, with `ci/windows.sh`; arm64 and Server
  Core remain.) — *source: journal 2026-11-21, wheel tests*
- [ ] **Upstream: pyreqwest (mimalloc) crashes when first imported on a thread that
  exits** (stock CPython 3.14t, 10/10; 0/10 from the main thread): mimalloc keeps the
  thread it initialized on as its main thread by thread pointer, and a later thread on
  that cached stack shares the main heap. pythago no longer exits Do threads (journal
  2026-11-21), but an app that first imports such an extension on a Python thread (an
  ASGI worker, then `Server.Close` and a new server) still hits it. Report to pyreqwest
  (or mimalloc) if the user wants. — *source: journal 2026-11-21, wheel tests*
- [x] **darwin in GitHub Actions:** done 2026-12-01: `darwin` (macos-26, macos-26-intel;
  gil, ft) and `darwin-glue` pass (runs 46567835049 (01da81a) and 46589854319 (58ebf58), every job green). Added 2026-11-18 via `ci/darwin-gha.sh`
  (`darwin-glue`'s SDK comes from Xcode, the prebuilt's from the Command Line Tools).
  — *source: journal 2026-11-18, darwin tiers get GitHub Actions jobs*
- [ ] **AOT-translated small extensions** (only if pursued): ask the bao agent for .so delinking with per-component namespaces, deferred constructors and C++ unwinding. — *source: "Spike conclusions" / Dependencies on bao*
- [x] **`py`: release Go functions when Python frees them (bug):** done 2026-12-04 (round 21). Each function's self is a `GoFuncHandle(int)` whose `__del__` calls a Go release; the slot (keyed by the handle's address) is reused and the PyMethodDef freed. Glue-free, no ABI bump. `weakref.finalize` on the function was rejected: `meth_dealloc` reads `m_ml` after the weakref callbacks. Tests: `py/funcrelease_internal_test.go`. Unblocks per-object Go callback APIs (P3). — *source: journal 2026-12-04, "py: Go functions released when Python frees them"*
- [x] **A forked child of a `py.Main` process that finalizes hangs forever (2026-12-04):** done 2026-12-05 (round 22, r22k): Py_RunMain runs through an assembly thunk (`pythago_mainthunk`, py/mainfork_{arm64,amd64}.s) that, in a forked child, calls libc exit with the status instead of returning into Go (the child hung on m0 in mexit, or exited 0 whatever its status when Main ran off m0). `TestMainForkedChildFinalizes` compares with stock 3.13/3.14t/3.15t; shared and lto images. — *source: journal 2026-12-05, py.Main child forked by the command line*
- [x] **A child forked from a Python thread hangs when its thread function returns (2026-12-05):** done 2026-12-06 (round 23, r23f): `pythago_py_thread_main` ends the forking thread in C in the child (`forked_thread_exit`, glue/pythago_py.c): darwin `pthread_exit` (libpthread exits 0 after the last thread), Linux waits until `/proc/self/stat`'s num_threads is 1, then `exit(0)`, as glibc's last thread does. Stock's status (0), output (C stdio flushed, no Python finalization) and "other threads run on" match; same path under py.Main and py.Init. No ABI bump; glue/prebuilt rebuilt (all 24 objects change, Windows by line numbers only). `TestThreadForkedChildExits`. — *source: journal 2026-12-06, a child forked from a Python thread ends in C (r23f)*
- [x] **Document fork rules under `py.Init`:** done 2026-12-06 (round 23, r23f): py package doc "Forked children" section and README "Processes and signals". — *source: as above*
- [ ] **Under qemu-user the forked child does not wait for its other threads (2026-12-06):** qemu-user 8.2 emulates `/proc/self/stat` with num_threads 0, so `forked_thread_exit` exits at once when the forking thread's function returns (the "outlive" subtest skips there). Native Linux and darwin are exact. Only matters if pythago is run under qemu-user in production. Low priority. — *source: journal 2026-12-06 (r23f)*
- [ ] **Concurrent image generation shares `~/.cache/pythago-dist/work/<key>` and `~/.cache/pythago-ci/bin/pythago-dist` (2026-12-06):** agents working in scratch copies collide when they generate the same variant at the same time (r23f's first concurrent control builds left no image), and `ci/lib.sh` overwrites the shared `$CACHE/bin/pythago-dist`, which embeds the copy's `glue/prebuilt`. Scratch copies should set `PYTHAGO_CI_CACHE`, `PYTHAGO_DIST_ARGS="-work ..."` and, for `examples/hello`'s go:generate, `XDG_CACHE_HOME` (with `downloads`, `llvm` and `bin` linked back) and `GOCACHE`. Worth a note in the tackle-todos skill, or a `-work` default keyed by the glue digest. — *source: as above*
- [x] **`TestMainAtexitWaitsForOwnedDelete` is Linux-only:** done 2026-12-05 (round 22, r22x): the path is the same on darwin and Windows (mexit returns from the pthread start routine or the CreateThread procedure; the FLS callback is `owned_dtor`); the test runs on every OS, and the controls fail on darwin, Windows and Wine. Under Wine the FLS callbacks run one at a time under `fls_section`. — *source: journal 2026-12-05, py.Main's atexit hook is needed on darwin and Windows too*
- [x] **`py.ExecIn(src, nil)` panics:** done 2026-12-04 (round 21, r21m): a nil or closed globals returns `py.ErrNoGlobals` and runs nothing (a closed one used to SIGSEGV in `PyEval_EvalCode`); `TestExecInGlobals`. — *source: journal 2026-12-04, py API audit; journal 2026-12-04, py.Main atexit hook*
- [x] **`py` API growth, P1:** done 2026-12-04 (round 21, r21a): `Object.Iter`/`Iterator`/`ForEach`, `Builtin`/`NewError`/`Raise`/`OSError`/`NewException`/`Error.Matches`, `HasAttr`/`LookupAttr`/`LookupItem`/`DelAttr`/`DelItem`/`Contains`. `returnValue` now rejects a released or closed `*Object` with a RuntimeError (it returned NULL: SystemError). Windows OSError messages come from FormatMessage in the user's language, as CPython's (round 21 gate). Left: no `ErrorMatches(err, typ)` helper. — *source: journal 2026-12-04, py API P1*
- [ ] **`py` API growth, P2 (user decision 2026-12-04: later):** `Object.Type`/`TypeName`/`IsInstance`/`IsSubclass`; `Object.With(fn)` (context managers, PEP 343 semantics); `DoContext(ctx, fn)` for the admission wait only (PLAN's "context-aware DoContext"; `wsgi` could pass `r.Context()`). — *source: as above*
- [ ] **`py` API growth, P3 (after the Func fix; user decision 2026-12-04: later):** Go to Python iterators (`NewIterator`, `FromSeq` over `iter.Pull`); `NewMethod`/`NewClass` (`PyInstanceMethod_New`, `type()`); `CallMethodArgs` and keyword `Arg`s; set and ordered-dict builders; `Uint64`/`BigInt`/complex; `EvalIn` and a filename for executed code; a lazy `Error.Traceback` (breaking); `aio` `Loop.Await`. Heap types with Go slots: not planned. — *source: as above*
- [ ] **Embedded wheels extracted to a cache directory** as an extension site source; deferred in PLAN M3 until there is demand. — *source: "Spike conclusions" / Decided*
- [ ] **`py` thread start+join gap:** about 25–45 µs over stock on 3.13, noisy on 3.14t with blocked threads; explicitly not chased further. Low priority. — *source: "`py` thread start/join handshake moved to C, plus spare threads"*
- [ ] **Only if VTs are revived**, in addition to the list above: SimpleQueue's single oldest-first wake to a pinned getter; finalizers in pool-mode `tstate_free` running carrier-blocking; "fast" pinned versus "safe" forwarded Go callbacks. — *source: "PyMutex handoff audit", "deferred-VT lock residual"*
- [x] **`PYTHAGO_TEST_CHECK_BORROWS=1 go test ./py` fails `TestDispatchAllocs` (2026-11-28):**
  done 2026-11-29 (round 11). The mode withheld every released call scope, so Python→Go
  calls allocate by design (the test skips under it), and Go→Python calls and builds,
  which lend no Object, allocated too (`TestCallArgsNoAlloc` failed): scopes that lent
  nothing are reused now (`TestCheckBorrowsReusesScopesThatLendNothing`). The whole
  checked run passes; `ci/` still doesn't run it.
- [x] **py allocations wsgi's audit found (2026-11-26):** done 2026-11-28 (round 9):
  `setValue` passes the original interface to `setObject` (no re-box over 256 B);
  `Release` and `Object.Int64`/`Go` write their C out-parameter to a pooled heap cell
  (`py/capi.go` `intCells`); wsgi lends the packed environ through a `lease.Bytes` in the
  request's memory. wsgi `/hello` 4 → 3 allocations, `/list?n=4` 9 → 7, `/stream?n=2`
  7 → 3. Left:
  - (done 2026-11-28, round 10, the user chose a public API) `(*Object).CallArgs` with
    tagged `py.Arg` values (`Int`, `Float`, `Bool`, `Str`, `Bytes`, `Obj`, `Any`): wsgi's
    `serve` call boxes nothing, `/hello` 3 → 2 allocations, POST 6 → 4. Not yet: a
    keyword or method form (round 12: asgi's inline batch uses it, 7 → 2 allocations per
    request, `TestScopeArgs`; LoopThread and WebSocket posts still box, through
    `aio.Loop.Post(py.Tuple)`, and `readFusedBody`'s 1-byte probe escapes), and whether `From` of a
    nil `*Object` should be None or an error instead of a panic (Obj(nil) matches it);
  - (done 2026-11-29, round 11) the same escape in `GoString`'s C fallback, `Bytes`,
    `UnsafeBytes` and `quietStr`: a pooled two-word cell (`outCells`), 1 allocation less
    each (`py/outcell_internal_test.go`); round 12: `fetchError` 54 → 9 allocations
    (`TestFetchErrorAllocs`), and a SystemExit subclass is one (`TestSystemExitStock`).
  — *source: journal 2026-11-26, tackle-todos round 2; journal 2026-11-28, round 9*
