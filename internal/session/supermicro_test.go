package session

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

// "KVM SSL" on a port of the owner's choosing, with its own certificate: the user is asked after
// the login, and confirming connects.
func TestSupermicroWithACustomKVMTLSPort(t *testing.T) {
	cert := rsaCert(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	greeted := make(chan struct{}, 16)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.WriteString(conn, "RFB 003.008\n")
				if _, err := io.ReadFull(conn, make([]byte, 12)); err == nil {
					greeted <- struct{}{}
				}
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()

	var logins, logouts atomic.Int32
	web := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi/login.cgi":
			logins.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "0123456789abcdef"})
			_, _ = io.WriteString(w, `<html>url_redirect.cgi?url_name=mainmenu</html>`)
		case "/cgi/url_redirect.cgi":
			_, _ = fmt.Fprintf(w, `<jnlp><argument>127.0.0.1</argument><argument>tok</argument><argument>tok</argument>`+
				`<argument>null</argument><argument>5900</argument><argument>623</argument><argument>0</argument>`+
				`<argument>0</argument><argument>1</argument><argument>%d</argument></jnlp>`, ln.Addr().(*net.TCPAddr).Port)
		case "/cgi/logout.cgi":
			logouts.Add(1)
		}
	}))
	t.Cleanup(web.Close)

	store := trust.NewMemoryStore()
	if err := store.Trust("127.0.0.1", trust.Fingerprint(web.Certificate()), false); err != nil {
		t.Fatal(err)
	}
	if err := store.SetConsent("127.0.0.1", false, true); err != nil { // virtual media is never encrypted
		t.Fatal(err)
	}
	vendor := supermicroVendor()
	vendor.Probe = func(context.Context, *bmc.Endpoint) ([]trust.ProbeResult, []string, error) {
		return nil, []string{supermicroPlainKVM, supermicroMedia}, nil // port 3520 is closed
	}
	m := NewManager(Options{Trust: store, Display: &fakeDisplay{}, Vendors: map[bmc.TargetType]*Vendor{bmc.TargetSupermicro: vendor}})
	r := req(web.Listener.Addr().String())
	r.Vendor = "supermicro"
	confirmKVMCertificate(t, m, store, r)
	if len(greeted) > 1 {
		t.Errorf("%d KVM sessions, want at most the confirmed one", len(greeted))
	}
	deadline := time.Now().Add(5 * time.Second)
	for logins.Load() != logouts.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if logins.Load() != logouts.Load() {
		t.Errorf("%d logins but %d logouts", logins.Load(), logouts.Load())
	}
}
