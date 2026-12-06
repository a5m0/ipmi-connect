package supermicro

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

// selfSignedCert is a BMC-style self-signed certificate.
func selfSignedCert(t *testing.T) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "IPMI"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, leaf
}

// fakeKVMSSL is fakeRFB inside TLS, as on "KVM SSL" firmware.
func fakeKVMSSL(t *testing.T, cert tls.Certificate) (addr string, conns chan net.Conn) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	return serveFakeRFB(t, ln, func(int) rfbConn { return rfbConn{keyboardMouse: true} })
}

// newKVMSSLClient is a logged-in client whose web session hands out "KVM SSL" tickets and whose
// KVM dials go to rfbAddr. ep holds the KVM's trust decisions; the dialled ports are recorded.
func newKVMSSLClient(t *testing.T, ep *bmc.Endpoint, rfbAddr string) (*Client, func() []int) {
	t.Helper()
	c := NewClient(ep, "ADMIN", "pw")
	c.web = newFakeWeb(t, &fakeBMCWeb{password: "pw", sid: "0123456789abcdef", kvmTLS: true})
	var mu sync.Mutex
	var ports []int
	c.dial = func(ctx context.Context, port int) (net.Conn, error) {
		mu.Lock()
		ports = append(ports, port)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, "tcp", rfbAddr)
	}
	if err := c.Login(); err != nil {
		t.Fatalf("Login: %v", err)
	}
	return c, func() []int { mu.Lock(); defer mu.Unlock(); return slices.Clone(ports) }
}

// A "KVM SSL" ticket names a TLS port: the client connects there and speaks RFB inside TLS,
// with the certificate checked by the device's trust policy.
func TestClientUsesKVMSSLWhenTheTicketNamesATLSPort(t *testing.T) {
	cert, leaf := selfSignedCert(t)
	rfbAddr, _ := fakeKVMSSL(t, cert)
	ep := testEndpoint(t, "127.0.0.1", leaf) // the user pinned this certificate
	c, ports := newKVMSSLClient(t, ep, rfbAddr)

	sink := &recordingSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); c.Logout() }()
	go c.Run(ctx, sink)

	waitFor(t, "a decoded frame over TLS", func() bool { n, _, _, _, _ := sink.snapshot(); return n > 0 })
	if p := ports(); p[0] != DefaultKVMSSLPort {
		t.Errorf("dialled port %d, want the ticket's TLS port %d", p[0], DefaultKVMSSLPort)
	}
	if !c.KVMOverTLS() {
		t.Error("KVMOverTLS = false after a KVM SSL connection")
	}
	conn, ok := ep.Policy.Connections()[KVMSSLEndpoint]
	if !ok || conn.Auth != trust.AuthPinned {
		t.Errorf("trust policy recorded %+v (%v), want a pinned %s connection", conn, ok, KVMSSLEndpoint)
	}
}

// A certificate the user has not accepted ends the session instead of retrying, and the
// one-time ticket is never sent to that server.
func TestClientStopsOnAnUntrustedKVMSSLCertificate(t *testing.T) {
	cert, _ := selfSignedCert(t)
	rfbAddr, _ := fakeKVMSSL(t, cert)
	c, ports := newKVMSSLClient(t, testEndpoint(t, "127.0.0.1", nil), rfbAddr)
	c.retryMin = 10 * time.Millisecond

	sink := &recordingSink{}
	done := make(chan struct{})
	go func() { c.Run(context.Background(), sink); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run kept retrying an untrusted KVM SSL certificate")
	}
	defer c.Logout()
	if n := len(ports()); n != 1 {
		t.Errorf("%d connection attempts, want 1", n)
	}
	if c.KVMOverTLS() {
		t.Error("KVMOverTLS = true though no TLS session was accepted")
	}
	_, _, _, _, statuses := sink.snapshot()
	if len(statuses) == 0 || !strings.Contains(statuses[len(statuses)-1], "connect again") {
		t.Errorf("statuses %q, want a certificate problem telling the user to reconnect", statuses)
	}
}

// A TLS KVM port that accepts the connection but never completes the handshake must fail the
// attempt within the handshake timeout, so Run can retry, instead of hanging.
func TestClientTimesOutAStalledKVMSSLHandshake(t *testing.T) {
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
			t.Cleanup(func() { _ = conn.Close() }) // accept, then say nothing
		}
	}()
	c, _ := newKVMSSLClient(t, testEndpoint(t, "127.0.0.1", nil), ln.Addr().String())
	c.handshakeWait = 100 * time.Millisecond
	defer c.Logout()

	done := make(chan error, 1)
	go func() { _, err := c.serveOnce(context.Background(), &recordingSink{}, false); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "KVM SSL port") || isTrustError(err) {
			t.Errorf("err = %v, want a KVM SSL handshake failure that Run retries", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveOnce hung on a stalled TLS handshake")
	}
}

func TestProbeKVMSSL(t *testing.T) {
	cert, leaf := selfSignedCert(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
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
			go func() { _ = conn.(*tls.Conn).Handshake(); _ = conn.Close() }()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	ep := testEndpoint(t, "127.0.0.1", nil)

	res, offered, err := ProbeKVMSSL(context.Background(), ep, port)
	if err != nil || !offered {
		t.Fatalf("ProbeKVMSSL = %v, %v; want the TLS port found", offered, err)
	}
	if res.Endpoint != KVMSSLEndpoint || res.Cert.Fingerprint != trust.Fingerprint(leaf) {
		t.Errorf("probe result %s %s, want %s %s", res.Endpoint, res.Cert.Fingerprint, KVMSSLEndpoint, trust.Fingerprint(leaf))
	}

	// Firmware without "KVM SSL": nothing listens there.
	_ = ln.Close()
	if _, offered, err := ProbeKVMSSL(context.Background(), ep, port); err != nil || offered {
		t.Errorf("ProbeKVMSSL on a closed port = %v, %v; want not offered, no error", offered, err)
	}
}
