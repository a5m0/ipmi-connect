package session

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

// idracPacket frames one packet as the Avocent KVM does.
func idracPacket(id uint16, payload []byte) []byte {
	pkt := append([]byte("BEEF"), 0, 0, 0, 0)
	binary.BigEndian.PutUint16(pkt[4:6], id)
	binary.BigEndian.PutUint16(pkt[6:8], uint16(8+len(payload)))
	return append(pkt, payload...)
}

func readIDRACPacket(r io.Reader) (id uint16, err error) {
	hdr := make([]byte, 8)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return 0, err
	}
	_, err = io.CopyN(io.Discard, r, int64(binary.BigEndian.Uint16(hdr[6:8]))-8)
	return binary.BigEndian.Uint16(hdr[4:6]), err
}

// dvcRedFrame is a whole 32x2 frame in 15-bit DVC: one red literal, then 63 repeats of it.
func dvcRedFrame() []byte {
	return []byte{
		0xDE, 0xAD, 0xBE, 0xEF, 0, 2, 0, 32, 0x07, 0, 0, 0, // height 2, width 32, start+end+full
		0xFC, 0x00, // literal: red 31
		0x3F, 0x21, // repeat left, 31 + 1<<5 = 63
	}
}

// fakeIDRAC simulates an iDRAC8: the web server, and a KVM port that takes the APCP greeting and
// then speaks TLS with kvmCert, or the web server's certificate if that is nil. video receives the IDs the client sends on the video
// channel, and control those on the control channel.
func fakeIDRAC(t *testing.T, kvmCert *tls.Certificate) (web *httptest.Server, video, control chan uint16) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	port := ln.Addr().(*net.TCPAddr).Port

	web = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/cgi-bin/discover":
			_, _ = io.WriteString(w, discoverIDRAC8)
		case r.URL.Path == "/data/login":
			_, _ = io.WriteString(w, `<root><status>ok</status><authResult>0</authResult>`+
				`<forwardUrl>index.html?ST1=abc123,ST2=def456</forwardUrl></root>`)
		case strings.HasPrefix(r.URL.Path, "/viewer.jnlp(") && strings.HasSuffix(r.URL.Path, "@ST1=abc123)"):
			_, _ = fmt.Fprintf(w, `<jnlp><application-desc><argument>user=111</argument><argument>passwd=222</argument>`+
				`<argument>kmport=%d</argument><argument>vport=%d</argument></application-desc></jnlp>`, port, port)
		case r.URL.Path == "/data":
			_, _ = io.WriteString(w, `<root><pwState>1</pwState><status>ok</status></root>`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(web.Close)

	video, control = make(chan uint16, 64), make(chan uint16, 64)
	cert := web.TLS.Certificates[0]
	if kvmCert != nil {
		cert = *kvmCert
	}
	serve := func(raw net.Conn) {
		defer raw.Close()
		if _, err := io.ReadFull(raw, make([]byte, 53)); err != nil {
			return
		}
		reply := make([]byte, 53)
		copy(reply, "APCP")
		binary.BigEndian.PutUint32(reply[14:18], 0x04) // TLS
		if _, err := raw.Write(reply); err != nil {
			return
		}
		conn := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		first, err := readIDRACPacket(conn)
		if err != nil {
			return // a probe
		}
		sent := control
		if first == 258 {
			login := make([]byte, 107)
			binary.BigEndian.PutUint32(login[4:8], 0xCAFEF00D)
			_, _ = conn.Write(idracPacket(0x8300, login))
		} else {
			sent = video
			_, _ = conn.Write(idracPacket(132, make([]byte, 8)))
			_, _ = conn.Write(idracPacket(129, dvcRedFrame()))
		}
		for {
			id, err := readIDRACPacket(conn)
			if err != nil {
				return
			}
			select {
			case sent <- id:
			default:
			}
		}
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return web, video, control
}

type frame struct {
	w, h int
	pix  []byte
}

// frameDisplay hands on each picture.
type frameDisplay struct {
	fakeDisplay
	frames chan frame
}

func (d *frameDisplay) UpdateScreen(w, h int, pix []byte) {
	select {
	case d.frames <- frame{w, h, append([]byte(nil), pix...)}:
	default:
	}
}

func waitForID(t *testing.T, ids chan uint16, want uint16, what string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case id := <-ids:
			if id == want {
				return
			}
		case <-deadline:
			t.Fatalf("the client never sent %s", what)
		}
	}
}

// From an address with type "auto" to a decoded picture on a simulated iDRAC8.
func TestConnectToAnIDRAC(t *testing.T) {
	web, video, control := fakeIDRAC(t, nil)
	store := trust.NewMemoryStore()
	if err := store.Trust("127.0.0.1", trust.Fingerprint(web.Certificate()), false); err != nil {
		t.Fatal(err)
	}
	vendors := detectVendors(closedPort(t), closedPort(t))
	// The real Probe looks at the fixed ports 7578 and 5900, which a test cannot own.
	vendors[bmc.TargetDell].Probe = func(context.Context, *bmc.Endpoint) ([]trust.ProbeResult, []string, error) {
		return nil, nil, nil
	}
	d := &frameDisplay{frames: make(chan frame, 4)}
	m := NewManager(Options{Trust: store, Display: d, Vendors: vendors})
	r := req(web.Listener.Addr().String())
	r.Vendor = "auto"
	st, err := m.Connect(context.Background(), r)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer m.Disconnect()

	if st.Vendor != "dell" || d.state.Model != "Dell iDRAC8" {
		t.Errorf("connected to vendor %q, model %q; want a Dell iDRAC8", st.Vendor, d.state.Model)
	}
	if st.SecurityLevel == bmc.SecurityInsecure {
		t.Errorf("channels %+v reported insecure", st.Channels)
	}
	select {
	case f := <-d.frames:
		if f.w != 32 || f.h != 2 || len(f.pix) != 32*2*4 {
			t.Fatalf("frame %dx%d, %d bytes", f.w, f.h, len(f.pix))
		}
		for i := 0; i < len(f.pix); i += 4 {
			if px := [4]byte(f.pix[i:]); px != [4]byte{0xF8, 0, 0, 0xFF} {
				t.Fatalf("pixel %d = %v, want red", i/4, px)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no picture")
	}
	waitForID(t, video, 0, "a video acknowledgement, without which an iDRAC8 drops the video")
	waitForID(t, control, 0x0403, "the DVC colour mode confirmation")
}

// A KVM port only the JNLP names, with its own certificate: the user is asked after the login, and
// confirming connects.
func TestIDRACWithACustomKVMPortCertificate(t *testing.T) {
	cert := rsaCert(t)
	web, _, _ := fakeIDRAC(t, &cert)
	store := trust.NewMemoryStore()
	if err := store.Trust("127.0.0.1", trust.Fingerprint(web.Certificate()), false); err != nil {
		t.Fatal(err)
	}
	vendors := detectVendors(closedPort(t), closedPort(t))
	vendors[bmc.TargetDell].Probe = func(context.Context, *bmc.Endpoint) ([]trust.ProbeResult, []string, error) {
		return nil, nil, nil // the default ports are closed
	}
	m := NewManager(Options{Trust: store, Display: &fakeDisplay{}, Vendors: vendors})
	confirmKVMCertificate(t, m, store, req(web.Listener.Addr().String()))
}

// confirmKVMCertificate checks that r is refused only for the KVM port's new certificate, and
// connects once that is confirmed.
func confirmKVMCertificate(t *testing.T, m *Manager, store *trust.Store, r Request) {
	t.Helper()
	_, err := m.Connect(context.Background(), r)
	var need *ConsentRequired
	if !errors.As(err, &need) || len(need.Certificates) != 1 || need.Certificates[0].Endpoint != "kvm" ||
		need.Certificates[0].Status != "unknown" || len(need.InsecureChannels) != 0 {
		t.Fatalf("Connect = %v, want one decision, on the KVM's new certificate", err)
	}
	r.TrustFingerprints = []string{need.Certificates[0].Cert.Fingerprint}
	st, err := m.Connect(context.Background(), r)
	if err != nil {
		t.Fatalf("Connect after confirming: %v", err)
	}
	defer m.Disconnect()
	if st.Phase != PhaseConnected {
		t.Errorf("status %+v", st)
	}
	if dev, _ := store.Get("127.0.0.1"); len(dev.Fingerprints) != 2 {
		t.Errorf("pins %v, want the web server's and the KVM's", dev.Fingerprints)
	}
}
