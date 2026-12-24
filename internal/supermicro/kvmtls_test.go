package supermicro

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

// testCert returns a self-signed certificate to serve, and its parsed form to pin.
func testCert(t *testing.T) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	return srv.TLS.Certificates[0], srv.Certificate()
}

func tlsListener(t *testing.T, cert tls.Certificate) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
}

// kvmClient is a logged-in client whose BMC hands out TLS tickets or plain ones, whose KVM
// connections go to addr, and which trusts pin on the KVM port. ports receives each port dialled.
func kvmClient(t *testing.T, web *fakeBMCWeb, addr string, pin *x509.Certificate) (c *Client, ports chan int) {
	t.Helper()
	web.password, web.sid = "pw", "0123456789abcdef"
	c = NewClient(testEndpoint(t, "127.0.0.1", pin), "ADMIN", "pw")
	c.web = newFakeWeb(t, web)
	ports = make(chan int, 64)
	c.dial = func(ctx context.Context, port int) (net.Conn, error) {
		ports <- port
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
	c.retryMin = 10 * time.Millisecond
	if err := c.Login(); err != nil {
		t.Fatalf("Login: %v", err)
	}
	return c, ports
}

func remembersKVMTLS(c *Client) bool {
	d, _ := c.ep.Policy.Store.Get(c.ep.Policy.Device)
	return d.KVMTLS
}

func TestClientUsesTLSWhenTheTicketNamesATLSPort(t *testing.T) {
	cert, leaf := testCert(t)
	addr, _ := serveFakeRFB(t, tlsListener(t, cert), func(int) rfbConn { return rfbConn{keyboardMouse: true} })
	c, ports := kvmClient(t, &fakeBMCWeb{kvmTLS: true}, addr, leaf)
	if got := c.KVMSecurity(); got != KVMNotConnected {
		t.Errorf("KVMSecurity before connecting = %d, want not connected", got)
	}
	sink := &recordingSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); c.Logout() }()
	go c.Run(ctx, sink)

	waitFor(t, "a decoded frame over TLS", func() bool { n, _, _, _, _ := sink.snapshot(); return n > 0 })
	if port := <-ports; port != 3520 {
		t.Errorf("dialled port %d, want the ticket's TLS port 3520", port)
	}
	if got := c.KVMSecurity(); got != KVMTLS {
		t.Errorf("KVMSecurity = %d, want TLS", got)
	}
	if conn, ok := c.ep.Policy.Connections()["kvm"]; !ok || conn.Auth != trust.AuthPinned {
		t.Errorf("kvm connection = %+v (%v), want one with the pinned certificate", conn, ok)
	}
	if !remembersKVMTLS(c) {
		t.Error("the encrypted KVM was not remembered for the device")
	}
}

func TestClientReportsAPlainKVM(t *testing.T) {
	addr, _ := fakeRFB(t)
	c, ports := kvmClient(t, &fakeBMCWeb{}, addr, nil)
	sink := &recordingSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); c.Logout() }()
	go c.Run(ctx, sink)

	waitFor(t, "a decoded frame", func() bool { n, _, _, _, _ := sink.snapshot(); return n > 0 })
	if port := <-ports; port != 5900 {
		t.Errorf("dialled port %d, want 5900", port)
	}
	if got := c.KVMSecurity(); got != KVMPlain {
		t.Errorf("KVMSecurity = %d, want plain", got)
	}
	if remembersKVMTLS(c) {
		t.Error("a plain KVM was remembered as encrypted")
	}
}

// Once a device's KVM has been encrypted, a plain ticket must not be used, whatever was allowed.
func TestClientRefusesAPlainKVMAfterAnEncryptedOne(t *testing.T) {
	c, ports := kvmClient(t, &fakeBMCWeb{}, "127.0.0.1:1", nil)
	if err := c.ep.RememberKVMTLS(); err != nil {
		t.Fatal(err)
	}
	runUntilStopped(t, c, "encrypted before")
	if len(ports) != 0 {
		t.Error("the plain KVM port was dialled")
	}
}

// A certificate the user has not accepted ends the attempts, and the one-time token stays here.
func TestClientStopsOnAnUntrustedKVMCertificate(t *testing.T) {
	cert, _ := testCert(t)
	ln := tlsListener(t, cert)
	t.Cleanup(func() { _ = ln.Close() })
	var sent atomic.Int64
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				n, _ := io.Copy(io.Discard, conn) // application data only
				sent.Add(n)
				_ = conn.Close()
			}()
		}
	}()
	c, ports := kvmClient(t, &fakeBMCWeb{kvmTLS: true}, ln.Addr().String(), nil)
	runUntilStopped(t, c, "certificate is not trusted")
	if n := len(ports); n != 1 {
		t.Errorf("%d connections, want 1: retrying cannot help", n)
	}
	if n := sent.Load(); n != 0 {
		t.Errorf("%d bytes sent to a server whose certificate is not trusted", n)
	}
	if remembersKVMTLS(c) {
		t.Error("a failed connection was remembered as encrypted")
	}
}

// Only the ticket names a "KVM SSL" port other than the default, so its certificate has to be put to
// the user after login.
func TestPrepareReportsAnUnconfirmedKVMCertificate(t *testing.T) {
	cert, leaf := testCert(t)
	addr, _ := serveFakeRFB(t, tlsListener(t, cert), func(int) rfbConn { return rfbConn{keyboardMouse: true} })
	_, port, _ := net.SplitHostPort(addr)
	kvmPort, _ := strconv.Atoi(port)

	c, _ := kvmClient(t, &fakeBMCWeb{kvmTLS: true, kvmPort: kvmPort}, addr, nil)
	var found *bmc.UnconfirmedChannels
	if err := c.Prepare(context.Background()); !errors.As(err, &found) || len(found.TLS) != 1 ||
		found.TLS[0].Endpoint != "kvm" || found.TLS[0].Cert.Fingerprint != trust.Fingerprint(leaf) {
		t.Fatalf("Prepare = %v, want the KVM port's certificate to confirm", err)
	}

	web := &fakeBMCWeb{kvmTLS: true, kvmPort: kvmPort}
	c, ports := kvmClient(t, web, addr, leaf)
	if err := c.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare with the certificate accepted: %v", err)
	}
	sink := &recordingSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); c.Logout() }()
	go c.Run(ctx, sink)
	waitFor(t, "a decoded frame", func() bool { n, _, _, _, _ := sink.snapshot(); return n > 0 })
	if got := <-ports; got != kvmPort {
		t.Errorf("dialled port %d, want %d", got, kvmPort)
	}
	web.mu.Lock()
	defer web.mu.Unlock()
	if web.tickets != 1 {
		t.Errorf("%d tickets fetched, want 1: the first connection uses Prepare's", web.tickets)
	}
}

// What Prepare cannot find out is left to Run, which retries.
func TestPrepareLeavesFailuresToRun(t *testing.T) {
	c, _ := kvmClient(t, &fakeBMCWeb{jnlpFails: 100}, "127.0.0.1:1", nil)
	if err := c.Prepare(context.Background()); err != nil {
		t.Errorf("no ticket: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	c, _ = kvmClient(t, &fakeBMCWeb{kvmTLS: true, kvmPort: closed}, "127.0.0.1:1", nil)
	if err := c.Prepare(context.Background()); err != nil {
		t.Errorf("closed KVM port: %v", err)
	}
}

// runUntilStopped runs c, which must give up by itself with want in its last status.
func runUntilStopped(t *testing.T, c *Client, want string) {
	t.Helper()
	sink := &recordingSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx, sink)
	select {
	case <-c.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("still retrying")
	}
	_, _, _, _, statuses := sink.snapshot()
	if len(statuses) == 0 || !strings.Contains(statuses[len(statuses)-1], want) {
		t.Errorf("statuses %q, want the last to contain %q", statuses, want)
	}
}

// silentListener accepts connections and never answers.
func silentListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	return ln
}

// A port that accepts the connection but never finishes the TLS handshake must fail the attempt,
// so that Run can retry.
func TestClientTimesOutAStalledTLSHandshake(t *testing.T) {
	c, _ := kvmClient(t, &fakeBMCWeb{kvmTLS: true}, silentListener(t).Addr().String(), nil)
	c.handshakeWait = 100 * time.Millisecond
	done := make(chan error, 1)
	go func() { _, err := c.serveOnce(context.Background(), &recordingSink{}, false); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "TLS handshake") {
			t.Errorf("err = %v, want a TLS handshake error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveOnce hung on a stalled TLS handshake")
	}
}

func TestProbeKVMTLS(t *testing.T) {
	port := func(ln net.Listener) int { return ln.Addr().(*net.TCPAddr).Port }
	cert, leaf := testCert(t)

	t.Run("TLS", func(t *testing.T) {
		ln := tlsListener(t, cert)
		serveFakeRFB(t, ln, func(int) rfbConn { return rfbConn{} })
		res, ok := probeKVMTLS(context.Background(), testEndpoint(t, "127.0.0.1", nil), port(ln))
		if !ok || res.Endpoint != "kvm" || res.Cert.Fingerprint != trust.Fingerprint(leaf) {
			t.Errorf("probe = %+v, %v; want the port's certificate", res, ok)
		}
	})
	t.Run("plain RFB", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		serveFakeRFB(t, ln, func(int) rfbConn { return rfbConn{} })
		if _, ok := probeKVMTLS(context.Background(), testEndpoint(t, "127.0.0.1", nil), port(ln)); ok {
			t.Error("a plain port was taken for TLS")
		}
	})
	t.Run("closed", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_ = ln.Close()
		if _, ok := probeKVMTLS(context.Background(), testEndpoint(t, "127.0.0.1", nil), port(ln)); ok {
			t.Error("a closed port was taken for TLS")
		}
	})
}
