package aio

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"testing"
	"time"

	"github.com/moriyoshi/pythago/py"
)

// loopThreadBound is how long an abort, a close or close_loop may take on the loop thread
// with a full send buffer: well under the 5 s tls.Conn.Close gives close_notify.
const loopThreadBound = 500 * time.Millisecond

// selfSigned is a certificate for the server end of tlsConnPair.
func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"localhost"}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
}

// abortPair returns, for l, a connection's handle (newConn; over TLS as listen_tls makes
// one when tlsOn, its handshake done), its socket, and the peer's socket. The peer's TLS
// client is done with once the handshake is: the peer never reads after it.
func abortPair(t *testing.T, l *aioLoop, tlsOn bool) (h int64, raw, peer net.Conn) {
	t.Helper()
	h, raw, peer, _ = peerPair(t, l, tlsOn)
	return h, raw, peer
}

// peerPair is abortPair that also returns the peer's end as an application reads it:
// its TLS client when tlsOn, else peer itself.
func peerPair(t *testing.T, l *aioLoop, tlsOn bool) (h int64, raw, peer, app net.Conn) {
	t.Helper()
	ln := testListener(t)
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			c = nil
		}
		accepted <- c
	}()
	peer, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	raw = <-accepted
	if raw == nil {
		t.Fatal("accept failed")
	}
	if !tlsOn {
		return newConn(l, raw), raw, peer, peer
	}
	srv := tls.Server(newNBConn(raw), &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}})
	cli := tls.Client(peer, &tls.Config{InsecureSkipVerify: true})
	done := make(chan error, 1)
	go func() { done <- cli.Handshake() }()
	if err := handshake(srv, 5*time.Second); err != nil {
		t.Fatal("server handshake:", err)
	}
	if err := <-done; err != nil {
		t.Fatal("client handshake:", err)
	}
	return newConn(l, srv), raw, peer, cli
}

// fillSendBuffer writes to raw, the socket itself (under TLS, past the tls.Conn), until
// the kernel takes nothing more for 100 ms: its send buffer and the peer's receive buffer
// are full, as when the writer has handed everything Python wrote to a peer that stopped
// reading. Then it plugs it (plugSendBuffer): what the connection writes next waits.
func fillSendBuffer(t *testing.T, raw, peer net.Conn) int {
	t.Helper()
	if tc, ok := raw.(*net.TCPConn); ok {
		tc.SetWriteBuffer(64 << 10)
	}
	if tc, ok := peer.(*net.TCPConn); ok {
		tc.SetReadBuffer(64 << 10)
	}
	chunk := make([]byte, 64<<10)
	total := 0
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		n, err := raw.Write(chunk)
		total += n
		if errors.Is(err, os.ErrDeadlineExceeded) && n == 0 {
			raw.SetWriteDeadline(time.Time{})
			return total + plugSendBuffer(raw)
		}
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal("filling the send buffer:", err)
		}
	}
	t.Fatalf("the send buffer took %d bytes and was still not full after 10 s", total)
	return 0
}

// plugSendBuffer leaves a write to raw in flight, which goes once the peer reads, or
// fails once the socket is closed: a write after it waits for it (Go's write lock). A
// full buffer alone may not hold the next write back: Windows takes a write at once while
// what it holds is under its limit, whatever the write's size, and a held-back write that
// a deadline cancelled may still go, which made room for close_notify after the fill on
// GitHub's windows-2025 (Windows Server 2025). It writes until a write stays in flight
// for 100 ms, and returns what the writes it saw end took.
func plugSendBuffer(raw net.Conn) int {
	took, stop := make(chan int), make(chan struct{})
	go func() {
		chunk := make([]byte, 64<<10)
		for {
			n, err := raw.Write(chunk)
			if err != nil {
				return
			}
			select {
			case took <- n:
			case <-stop: // the peer reads now
				return
			}
		}
	}()
	total := 0
	for {
		select {
		case n := <-took:
			total += n
		case <-time.After(100 * time.Millisecond):
			close(stop)
			return total
		}
	}
}

// peerSeesClose reads what peer is sent (the raw fill, not TLS) until the end of the
// stream; nil if it ends (EOF or a reset) within 5 s.
func peerSeesClose(peer net.Conn) error {
	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err := io.Copy(io.Discard, peer)
	if err == nil || !errors.Is(err, os.ErrDeadlineExceeded) {
		return nil
	}
	return err
}

// onLoopThread runs src the way the loop thread runs goaio's calls: from Python, attached
// (the GIL held on 3.13), and returns how long it took.
func onLoopThread(t *testing.T, src string) time.Duration {
	t.Helper()
	start := time.Now()
	if err := py.Do(func() error { return py.Exec("import _goaio\n" + src) }); err != nil {
		t.Fatal(err)
	}
	return time.Since(start)
}

// An abort (goaio abort, or close_loop's of a transport Python left open) of a
// connection whose peer does not read and whose send buffer is full returns at once and
// sends nothing more: over TLS no close_notify, which tls.Conn.Close would wait up to 5 s
// to write, on the loop thread with its thread state attached. asyncio's SSL transport
// aborts the same way (_force_close of the socket). The peer sees the close, and the
// connection's writer and reader exit without the peer reading.
func TestAbortFullSendBuffer(t *testing.T) {
	for _, tlsOn := range []bool{false, true} {
		for _, how := range []string{"abort", "close_loop"} {
			name := map[bool]string{false: "tcp", true: "tls"}[tlsOn] + "/" + how
			t.Run(name, func(t *testing.T) {
				l := &aioLoop{batch: newBatch[completion]()}
				lh := register(l)
				defer func() {
					if lookup[*aioLoop](lh) != nil {
						closeLoop(l)
						unregister(lh)
					}
				}()
				h, raw, peer := abortPair(t, l, tlsOn)
				ac := lookup[*aioConn](h)
				ac.token.Store(1)
				ac.readerOn.Store(true) // start_reading
				go ac.reader()
				n := fillSendBuffer(t, raw, peer)
				t.Logf("the send buffer took %d bytes", n)

				var took time.Duration
				if how == "abort" {
					took = onLoopThread(t, fmt.Sprintf("_goaio.abort(%d)", h))
				} else {
					took = onLoopThread(t, fmt.Sprintf("_goaio.close_loop(%d)", lh))
				}
				if took > loopThreadBound {
					t.Errorf("%s took %v on the loop thread with the send buffer full, want under %v: it waited for the network",
						how, took, loopThreadBound)
				}
				// Closed by the call itself, not later by something it started.
				if err := raw.SetDeadline(time.Time{}); !errors.Is(err, net.ErrClosed) {
					t.Errorf("the socket is still open when %s returns (SetDeadline: %v)", how, err)
				}
				if lookup[*aioConn](h) != nil {
					t.Errorf("the connection's handle is still registered after %s", how)
				}
				// Before the peer reads: nothing of the connection waits for it.
				if !exited(ac.stop) {
					t.Errorf("the connection's writer goroutine did not exit after %s while the peer does not read", how)
				}
				if !exited(ac.readerDone) {
					t.Errorf("the connection's reader goroutine did not exit after %s", how)
				}
				if err := peerSeesClose(peer); err != nil {
					t.Errorf("the peer did not see the connection close after %s: %v", how, err)
				}
			})
		}
	}
}

// A close (goaio close) of a TLS connection whose peer does not read and whose send
// buffer is full returns at once too, and stays graceful: the writer, not the loop
// thread, sends close_notify, so it waits for room in the buffer, and exits once the
// peer reads again.
func TestCloseFullSendBufferTLS(t *testing.T) {
	l := &aioLoop{batch: newBatch[completion]()}
	defer closeLoop(l)
	h, raw, peer := abortPair(t, l, true)
	ac := lookup[*aioConn](h)
	ac.token.Store(1)
	fillSendBuffer(t, raw, peer)

	if took := onLoopThread(t, fmt.Sprintf("_goaio.close(%d)", h)); took > loopThreadBound {
		t.Errorf("close took %v on the loop thread with the send buffer full, want under %v", took, loopThreadBound)
	}
	select {
	case <-ac.stop:
		t.Error("the writer closed without waiting to send close_notify: close is not graceful")
	case <-time.After(300 * time.Millisecond):
	}
	if err := peerSeesClose(peer); err != nil {
		t.Errorf("the peer did not see the connection close: %v", err)
	}
	if !exited(ac.stop) {
		t.Error("the writer did not exit once the peer read")
	}
}
