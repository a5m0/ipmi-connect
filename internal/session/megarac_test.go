package session

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

// fakeMegaRAC simulates a board with a dedicated KVM port, which speaks TLS with cert or, if that
// is nil, no TLS. kvm receives the type of the first message the client sends there. args are
// extra launch arguments.
func fakeMegaRAC(t *testing.T, cert *tls.Certificate, args ...string) (web *httptest.Server, kvm chan byte, logins, logouts *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	kvm = make(chan byte, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if cert != nil {
					conn = tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{*cert}})
				}
				if _, err := conn.Write([]byte{23, 0, 0, 0, 0, 0, 0, 0}); err != nil {
					return // a probe
				}
				first := make([]byte, 8)
				if _, err := io.ReadFull(conn, first); err == nil {
					kvm <- first[0]
				}
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()

	logins, logouts = new(atomic.Int32), new(atomic.Int32)
	page := "<jnlp>"
	for _, a := range append([]string{"-kvmtoken", "TOKEN", "-kvmport", fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)}, args...) {
		page += "<argument>" + a + "</argument>"
	}
	web = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rpc/WEBSES/create.asp":
			logins.Add(1)
			_, _ = io.WriteString(w, "'SESSION_COOKIE' : 'COOKIE', HAPI_STATUS:0")
		case "/rpc/WEBSES/logout.asp":
			logouts.Add(1)
			_, _ = io.WriteString(w, "HAPI_STATUS:0")
		case "/Java/jviewer.jnlp":
			_, _ = io.WriteString(w, page+"</jnlp>")
		case "/rpc/hoststatus.asp":
			_, _ = io.WriteString(w, "'JF_STATE' : 1, HAPI_STATUS:0")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(web.Close)
	return web, kvm, logins, logouts
}

func megaracManager(t *testing.T, web *httptest.Server) (*Manager, *trust.Store, Request) {
	t.Helper()
	store := trust.NewMemoryStore()
	if err := store.Trust("127.0.0.1", trust.Fingerprint(web.Certificate()), false); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Options{Trust: store, Display: &fakeDisplay{}, Vendors: detectVendors(closedPort(t), closedPort(t))})
	r := req(web.Listener.Addr().String())
	r.Vendor = "megarac"
	return m, store, r
}

func waitKVM(t *testing.T, kvm chan byte) {
	t.Helper()
	select {
	case typ := <-kvm:
		if typ != 58 {
			t.Errorf("the client opened with message %d, want 58", typ)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no KVM session")
	}
}

func TestMegaRACDedicatedPortCertificate(t *testing.T) {
	cert := rsaCert(t)
	web, _, logins, logouts := fakeMegaRAC(t, &cert)
	m, store, r := megaracManager(t, web)
	confirmKVMCertificate(t, m, store, r)
	if logins.Load() != logouts.Load() {
		t.Errorf("%d logins but %d logouts", logins.Load(), logouts.Load())
	}
}

func TestMegaRACWithoutEncryptionNeedsConsent(t *testing.T) {
	web, kvm, _, _ := fakeMegaRAC(t, nil, "-kvmsecure", "0", "-vmsecure", "0")
	m, store, r := megaracManager(t, web)
	_, err := m.Connect(context.Background(), r)
	var need *ConsentRequired
	if !errors.As(err, &need) || len(need.InsecureChannels) != 2 || len(need.Certificates) != 0 {
		t.Fatalf("Connect = %v, want to ask about unencrypted channels", err)
	}
	if len(kvm) != 0 {
		t.Error("the KVM was used before the user agreed")
	}

	r.AllowInsecureChannels = true
	st, err := m.Connect(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	waitKVM(t, kvm)
	if st = m.Status(); st.SecurityLevel != bmc.SecurityInsecure {
		t.Errorf("security level %v with channels %+v, want insecure", st.SecurityLevel, st.Channels)
	}
	m.Disconnect()

	// Agreed once: no question next time. But once the KVM has been encrypted, ask afresh.
	r.AllowInsecureChannels = false
	if _, err := m.Connect(context.Background(), r); err != nil {
		t.Fatalf("second connection: %v", err)
	}
	m.Disconnect()
	if err := store.SetKVMTLS("127.0.0.1", true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Connect(context.Background(), r); !errors.As(err, &need) || !strings.Contains(need.InsecureChannels[0], "WARNING") {
		t.Errorf("Connect after a downgrade = %v, want a warning", err)
	}
}

func TestMegaRACOnlyMediaUnencrypted(t *testing.T) {
	cert := rsaCert(t)
	web, kvm, _, _ := fakeMegaRAC(t, &cert, "-vmsecure", "0")
	m, _, r := megaracManager(t, web)
	_, err := m.Connect(context.Background(), r)
	var need *ConsentRequired
	if !errors.As(err, &need) || len(need.Certificates) != 1 || len(need.InsecureChannels) != 1 ||
		!strings.HasPrefix(need.InsecureChannels[0], "Virtual media") {
		t.Fatalf("Connect = %v, want one question about the KVM's certificate and unencrypted virtual media", err)
	}
	r.TrustFingerprints = []string{need.Certificates[0].Cert.Fingerprint}
	r.AllowInsecureChannels = true
	if _, err := m.Connect(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	defer m.Disconnect()
	waitKVM(t, kvm)
}

// The ASMB8 tunnels everything through the web port: nothing more to ask, whatever its flags say
// about virtual media.
func TestMegaRACSinglePortAsksNothing(t *testing.T) {
	web, _, _, _ := fakeMegaRAC(t, nil, "-kvmsecure", "1", "-singleportenabled", "1", "-webcookie", "COOKIE", "-vmsecure", "0")
	m, _, r := megaracManager(t, web)
	st, err := m.Connect(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Disconnect()
	if st.SecurityLevel == bmc.SecurityInsecure {
		t.Errorf("channels %+v reported insecure", st.Channels)
	}
}
