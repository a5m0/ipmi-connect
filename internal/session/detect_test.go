package session

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
)

const discoverIDRAC8 = `<?xml version="1.0" encoding="UTF-8"?><DISCOVER><RESP><RC>0x0</RC>` +
	`<ENDPOINTTYPE>iDRAC8</ENDPOINTTYPE><ENDPOINTVER>1.00</ENDPOINTVER></RESP></DISCOVER>`

// kvmPort listens on an ephemeral port, sending banner to each client that connects. received
// gets whatever a client sends.
func kvmPort(t *testing.T, banner string) (port int, received chan []byte) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	received = make(chan []byte, 16)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.WriteString(conn, banner)
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				if b, _ := io.ReadAll(conn); len(b) > 0 {
					received <- b
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, received
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

func detectVendors(dellPort, atenPort int) map[bmc.TargetType]*Vendor {
	d, s := dellVendor(), supermicroVendor()
	d.DetectPort, s.DetectPort = dellPort, atenPort
	a := megaracVendor()
	a.DetectPort = 0 // the real one is a fixed port, which a test cannot own
	return map[bmc.TargetType]*Vendor{bmc.TargetDell: d, bmc.TargetSupermicro: s, bmc.TargetMegaRAC: a}
}

// iDRAC7/8 and ATEN share port 5900. Before the web server is trusted, only what the port itself
// says may decide, and nothing may be sent.
func TestDetectByPortTellsATENFromIDRAC(t *testing.T) {
	web := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the web server was asked before its certificate was trusted")
	}))
	defer web.Close()
	ep := bannerEndpoint(t, web)

	rfb, rfbGot := kvmPort(t, "RFB 003.008\n")
	silent, silentGot := kvmPort(t, "")
	c6220, _ := kvmPort(t, "")
	ivtp, _ := kvmPort(t, "\x17\x00\x00\x00\x00\x00\x00\x00")
	for _, c := range []struct {
		name       string
		dell, aten int
		want       bmc.TargetType
	}{
		{"C6220", c6220, closedPort(t), bmc.TargetDell},
		{"MegaRAC without KVM encryption on Dell's port", ivtp, closedPort(t), bmc.TargetMegaRAC},
		{"ATEN speaks first", closedPort(t), rfb, bmc.TargetSupermicro},
		{"an iDRAC waits", closedPort(t), silent, ""},
		{"nothing open", closedPort(t), closedPort(t), ""},
	} {
		if got := detectByPort(context.Background(), ep, detectVendors(c.dell, c.aten)); got != c.want {
			t.Errorf("%s: detectByPort = %q, want %q", c.name, got, c.want)
		}
	}
	select {
	case b := <-rfbGot:
		t.Errorf("detection sent %q", b)
	case b := <-silentGot:
		t.Errorf("detection sent %q", b)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestDetectByWeb(t *testing.T) {
	silent, _ := kvmPort(t, "")
	discover := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/cgi-bin/discover" {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, body)
		}
	}
	for _, c := range []struct {
		name     string
		handler  http.HandlerFunc
		atenPort int
		want     bmc.TargetType
	}{
		{"iDRAC8", discover(discoverIDRAC8), silent, bmc.TargetDell},
		{"iDRAC with its KVM on another port", discover(discoverIDRAC8), closedPort(t), bmc.TargetDell},
		{"ATEN with its KVM in TLS on 5900", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Server", "lighttpd/1.4.32")
			http.NotFound(w, r)
		}, silent, bmc.TargetSupermicro},
		{"only the port to go by", http.NotFound, silent, bmc.TargetSupermicro},
		{"unrelated discover reply", discover("<ENDPOINTTYPE>Printer</ENDPOINTTYPE>"), closedPort(t), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(c.handler)
			defer srv.Close()
			if got := detectByWeb(context.Background(), bannerEndpoint(t, srv), detectVendors(closedPort(t), c.atenPort)); got != c.want {
				t.Errorf("detectByWeb = %q, want %q", got, c.want)
			}
		})
	}
}

func TestDetectByWebFallsBackToTheMegaRACPort(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(http.NotFound))
	defer srv.Close()
	open, _ := kvmPort(t, "")
	vendors := detectVendors(closedPort(t), closedPort(t))
	vendors[bmc.TargetMegaRAC].DetectPort = open
	if got := detectByWeb(context.Background(), bannerEndpoint(t, srv), vendors); got != bmc.TargetMegaRAC {
		t.Errorf("detectByWeb = %q, want megarac", got)
	}
}

func TestFirstOpenPort(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	ep := bannerEndpoint(t, srv)
	open, _ := kvmPort(t, "")
	shut, shut2 := closedPort(t), closedPort(t)
	if got := firstOpenPort(context.Background(), ep, shut, open); got != open {
		t.Errorf("got %d, want the open port %d", got, open)
	}
	if got := firstOpenPort(context.Background(), ep, shut, shut2); got != shut {
		t.Errorf("got %d, want the first port %d when none is open", got, shut)
	}
}
