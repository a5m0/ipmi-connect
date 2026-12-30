package megarac

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a5m0/ipmi-connect/internal/aspeed"
	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/trust"
	"github.com/a5m0/ipmi-connect/internal/vmedia"
)

func launchPage(args ...string) string {
	var b strings.Builder
	b.WriteString("<jnlp><application-desc>")
	for _, a := range append([]string{"-kvmtoken", "KVMTOKEN0123456"}, args...) {
		fmt.Fprintf(&b, "<argument>%s</argument>", a)
	}
	return b.String() + "</application-desc></jnlp>"
}

func TestParseDedicatedLaunch(t *testing.T) {
	for _, c := range []struct {
		name          string
		args          []string
		kvm           int
		secure, media bool
		cd, fd, hd    int
	}{
		{"nothing named", nil, 7582, true, true, 5124, 5126, 5127},
		{"named ports", []string{"-kvmsecure", "1", "-vmsecure", "1", "-kvmport", "8582", "-cdport", "6124", "-fdport", "6126", "-hdport", "6127"},
			8582, true, true, 6124, 6126, 6127},
		{"encryption off", []string{"-kvmsecure", "0", "-vmsecure", "0"}, 7578, false, false, 5120, 5122, 5123},
		{"only media unencrypted", []string{"-kvmsecure", "1", "-vmsecure", "0"}, 7582, true, false, 5120, 5122, 5123},
		{"malformed flags mean TLS", []string{"-kvmsecure", "00", "-vmsecure", "false"}, 7582, true, true, 5124, 5126, 5127},
		{"repeated flags mean TLS", []string{"-kvmsecure", "1", "-kvmsecure", "0", "-vmsecure", "0", "-vmsecure", "0"}, 7582, true, true, 5124, 5126, 5127},
		{"bad ports", []string{"-kvmport", "65536", "-cdport", "x", "-hdport", "0"}, 7582, true, true, 5124, 5126, 5127},
	} {
		l, err := parseLaunch(launchPage(c.args...))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if l.SinglePort || l.KVMPort != c.kvm || l.Secure != c.secure || l.MediaSecure != c.media {
			t.Errorf("%s: %+v", c.name, l)
		}
		if cd, fd, hd := l.mediaPort(serviceCD), l.mediaPort(serviceFloppy), l.mediaPort(serviceHardDisk); cd != c.cd || fd != c.fd || hd != c.hd {
			t.Errorf("%s: media ports %d %d %d, want %d %d %d", c.name, cd, fd, hd, c.cd, c.fd, c.hd)
		}
	}
}

// dedicatedBMC simulates a board with a KVM port and a port per drive, each with web's certificate
// or without TLS.
type dedicatedBMC struct {
	t     *testing.T
	web   *httptest.Server
	kvm   chan *fakeBMC
	media chan *fakeMediaBMC
}

func listen(t *testing.T, cert *tls.Certificate, serve func(net.Conn)) (port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				if cert != nil {
					tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{*cert}})
					if tc.Handshake() != nil {
						_ = c.Close() // a probe
						return
					}
					c = tc
				}
				t.Cleanup(func() { _ = c.Close() })
				serve(c)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func newDedicatedBMC(t *testing.T, secure bool) *dedicatedBMC {
	t.Helper()
	b := &dedicatedBMC{t: t, kvm: make(chan *fakeBMC, 4), media: make(chan *fakeMediaBMC, 4)}
	var page string
	b.web = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rpc/WEBSES/create.asp":
			_, _ = fmt.Fprintf(w, sessionReply, "COOKIE123", "")
		case "/Java/jviewer.jnlp":
			_, _ = io.WriteString(w, page)
		case "/rpc/hoststatus.asp", "/rpc/WEBSES/logout.asp":
			_, _ = io.WriteString(w, "'JF_STATE' : 1, HAPI_STATUS:0")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(b.web.Close)
	var cert *tls.Certificate
	flag := "0"
	if secure {
		cert, flag = &b.web.TLS.Certificates[0], "1"
	}
	args := []string{"-kvmsecure", flag, "-vmsecure", flag, "-kvmport",
		fmt.Sprint(listen(t, cert, func(c net.Conn) { b.kvm <- &fakeBMC{t: t, conn: c, r: bufio.NewReader(c)} }))}
	for name, service := range map[string]string{"-cdport": serviceCD, "-fdport": serviceFloppy, "-hdport": serviceHardDisk} {
		args = append(args, name, fmt.Sprint(listen(t, cert, func(c net.Conn) {
			b.media <- &fakeMediaBMC{t: t, service: service, conn: c, r: bufio.NewReader(c)}
		})))
	}
	page = launchPage(args...) // no -webcookie, as some firmware leaves it out
	return b
}

func (b *dedicatedBMC) client() (*Client, *bmc.Endpoint) {
	ep := testEndpoint(b.t, b.web.Listener.Addr().String(), b.web.Certificate())
	c := NewClient(ep, "admin", "pw")
	if err := c.Login(); err != nil {
		b.t.Fatal(err)
	}
	return c, ep
}

func (b *dedicatedBMC) nextKVM() *fakeBMC {
	b.t.Helper()
	select {
	case k := <-b.kvm:
		return k
	case <-time.After(5 * time.Second):
		b.t.Fatal("no KVM connection")
		return nil
	}
}

func (b *dedicatedBMC) nextMedia() *fakeMediaBMC {
	b.t.Helper()
	select {
	case m := <-b.media:
		return m
	case <-time.After(5 * time.Second):
		b.t.Fatal("no media connection")
		return nil
	}
}

// dedicatedHandshake plays the BMC's side up to the client's first power request.
func (f *fakeBMC) dedicatedHandshake() {
	f.t.Helper()
	f.send(f.msg(typeSessionAccepted, 0, nil))
	f.expect(typeConnectionDone)
	p := f.expect(typeValidateSession).Payload
	if len(p) != 373 {
		f.t.Fatalf("validation of %d bytes, want 373", len(p))
	}
	field := func(from, to int) string { return strings.TrimRight(string(p[from:to]), "\x00") }
	if p[0] != 0 || field(1, 130) != "KVMTOKEN0123456" || field(130, 195) != "127.0.0.1" || field(195, 324) != "admin" {
		f.t.Errorf("validation token %q, address %q, user %q", field(1, 130), field(130, 195), field(195, 324))
	}
	f.send(f.msg(typeValidateResponse, 0, []byte{validationOK}))
	f.expect(typeResumeRedirection)
	f.expect(typePowerStatus)
}

func startDedicated(t *testing.T, b *dedicatedBMC, c *Client) (*fakeBMC, *recordingSink) {
	t.Helper()
	sink := &recordingSink{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { c.CloseMedia(); cancel(); c.Logout() })
	c.Start(ctx, sink)
	k := b.nextKVM()
	k.dedicatedHandshake()
	return k, sink
}

func TestDedicatedPortSession(t *testing.T) {
	old := keepAliveInterval
	keepAliveInterval = 20 * time.Millisecond
	t.Cleanup(func() { keepAliveInterval = old })
	b := newDedicatedBMC(t, true)
	c, ep := b.client()
	if err := c.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	k, sink := startDedicated(t, b, c)
	k.expect(typeKeepAlive)

	frames := readRecording(t)
	k.frame(frames[0])
	waitFor(t, "a picture", func() bool { n, _, _, _ := sink.snapshot(); return n == 1 })

	if err := c.RequestFrameRefresh(); err != nil {
		t.Fatal(err)
	}
	for m := (message{}); m.Type != typeRefresh; {
		var err error
		if m, err = readMessage(k.r); err != nil {
			t.Fatalf("waiting for the refresh request: %v", err)
		}
	}
	if d, _ := ep.Policy.Store.Get(ep.Policy.Device); !d.KVMTLS {
		t.Error("the encrypted KVM was not remembered")
	}
	if l, ok := c.Launched(); !ok || l.SinglePort || !l.Secure || l.WebCookie != "COOKIE123" {
		t.Errorf("launched %+v, %v", l, ok)
	}
}

func addISO(t *testing.T, c *Client, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, bytes.Repeat([]byte{name[0]}, 4*2048), 0o600); err != nil {
		t.Fatal(err)
	}
	im, err := c.AddImage(p, true)
	if err != nil {
		t.Fatal(err)
	}
	return im.ID
}

// Dedicated ports serve several drives at once, and one failing leaves the others alone.
func TestDedicatedPortsServeDrivesIndependently(t *testing.T) {
	b := newDedicatedBMC(t, true)
	c, _ := b.client()
	startDedicated(t, b, c)
	mount := func(name string, target bmc.MediaTarget) *fakeMediaBMC {
		t.Helper()
		id := addISO(t, c, name)
		res := make(chan error, 1)
		go func() { res <- c.MapImage(id, target) }()
		m := b.nextMedia()
		m.accept(1)
		if err := <-res; err != nil {
			t.Fatalf("mapping %s: %v", name, err)
		}
		return m
	}
	read := []byte{0x28, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0}
	cd := mount("cd.iso", bmc.TargetCD)
	disk := mount("disk.img", bmc.TargetRemovable)
	if cd.service != serviceCD || disk.service != serviceHardDisk {
		t.Fatalf("drives dialled %s and %s", cd.service, disk.service)
	}

	r := cd.scsiRaw(read)
	if n := binary.LittleEndian.Uint32(r[iusbHeaderLen:]); n != 2048 || !bytes.Equal(r[scsiDataAt:], bytes.Repeat([]byte("c"), 2048)) {
		t.Errorf("CD read: length field %d, %d bytes", n, len(r)-scsiDataAt)
	}
	if r := cd.scsiRaw([]byte{0xF3}); r[scsiStatusAt] != 0 || len(r) != scsiDataAt {
		t.Errorf("private opcode answered % x", r[scsiStatusAt:])
	}

	_ = cd.conn.Close() // the BMC drops the CD
	waitFor(t, "the CD to be reported lost", func() bool { return c.MediaStatus().Error != "" })
	if st := c.MediaStatus(); len(st.Drives) != 1 || st.Drives[0].Target != bmc.TargetRemovable ||
		!strings.Contains(st.Error, vmedia.TargetCD.String()) {
		t.Errorf("after losing the CD: drives %+v, error %q", st.Drives, st.Error)
	}
	if r := disk.scsiRaw([]byte{0x00}); len(r) != scsiDataAt {
		t.Errorf("the other drive answered %d bytes", len(r))
	}

	mount("again.iso", bmc.TargetCD) // straight away: no two-minute wait
	if err := c.UnmapDrive(bmc.TargetRemovable); err != nil {
		t.Fatal(err)
	}
	_ = disk.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := disk.r.ReadByte(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("after an eject the drive's connection gave %v, want it closed", err)
	}
	if st := c.MediaStatus(); len(st.Drives) != 1 || st.Drives[0].Target != bmc.TargetCD {
		t.Errorf("drives after the eject: %+v", st.Drives)
	}
}

// Dedicated ports expect other replies to writes, failures and MODE SELECT than the ASMB8 does.
func TestDedicatedPortDiskCommands(t *testing.T) {
	block := bytes.Repeat([]byte{0x3A}, 512)
	write10 := []byte{0x2A, 0, 0, 0, 0, 1, 0, 0, 1, 0, 0, 0}
	write12 := []byte{0xAA, 0, 0, 0, 0, 2, 0, 0, 0, 1, 0, 0}
	readPastEnd := []byte{0x28, 0, 0, 0, 0, 64, 0, 0, 1, 0, 0, 0}
	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("read-only=%t", readOnly), func(t *testing.T) {
			b := newDedicatedBMC(t, true)
			c, _ := b.client()
			startDedicated(t, b, c)
			p := filepath.Join(t.TempDir(), "disk.img")
			if err := os.WriteFile(p, make([]byte, 64*512), 0o600); err != nil {
				t.Fatal(err)
			}
			im, err := c.AddImage(p, readOnly)
			if err != nil {
				t.Fatal(err)
			}
			res := make(chan error, 1)
			go func() { res <- c.MapImage(im.ID, bmc.TargetRemovable) }()
			m := b.nextMedia()
			m.accept(1)
			if err := <-res; err != nil {
				t.Fatal(err)
			}
			// exchange checks the reply is the first echo bytes of the request with the two data
			// lengths 0, status set, the direction to the BMC and a valid checksum.
			exchange := func(what string, cdb, data []byte, echo int, status [4]byte) {
				t.Helper()
				m.seq++
				req := scsiRequest(m.seq, cdb, data)
				if len(data) > 0 {
					binary.LittleEndian.PutUint32(req[scsiDataLenAt:], uint32(len(data)))
				}
				m.write(req)
				want := bytes.Clone(req[:echo])
				want[19] = directionIn
				binary.LittleEndian.PutUint32(want[12:], uint32(echo-iusbHeaderLen))
				clear(want[iusbHeaderLen : iusbHeaderLen+4])
				copy(want[scsiStatusAt:], status[:])
				clear(want[scsiDataLenAt:scsiDataAt])
				setIUSBChecksum(want)
				if got := m.read(); !bytes.Equal(got, want) {
					t.Errorf("%s: reply of %d bytes, status % x; want %d bytes, status % x",
						what, len(got), got[scsiStatusAt:scsiDataLenAt], len(want), status)
				}
			}
			senseIs := func(key, asc byte) {
				t.Helper()
				r := m.scsiRaw([]byte{0x03, 0, 0, 0, 18, 0})
				if len(r) != scsiDataAt+18 || r[scsiDataAt+2] != key || r[scsiDataAt+12] != asc {
					t.Errorf("REQUEST SENSE: % x, want key %02x asc %02x", r[scsiDataAt:], key, asc)
				}
			}

			var status [4]byte
			if readOnly {
				status = [4]byte{1, 0x07, 0x27, 0} // data protect: write protected
			}
			exchange("WRITE(10)", write10, block, scsiDataAt+512, status)
			exchange("WRITE(12)", write12, block, scsiDataAt+512, status)
			if readOnly {
				senseIs(0x07, 0x27)
			}
			senseIs(0, 0) // reading it cleared it
			exchange("short WRITE", write10, block[:100], scsiDataAt+100, func() [4]byte {
				if readOnly {
					return status
				}
				return [4]byte{1, 0x05, 0x24, 0}
			}())
			exchange("READ past the end", readPastEnd, nil, scsiDataAt, [4]byte{1, 0x05, 0x21, 0})
			senseIs(0x05, 0x21)
			exchange("MODE SELECT(6)", []byte{0x15, 0x10, 0, 0, 12}, make([]byte, 12), scsiDataAt, [4]byte{})
			exchange("MODE SELECT(10)", []byte{0x55, 0x10, 0, 0, 0, 0, 0, 0, 16}, make([]byte, 16), scsiDataAt, [4]byte{})

			want := make([]byte, 64*512)
			if !readOnly {
				copy(want[512:], bytes.Repeat(block, 2))
			}
			if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, want) {
				t.Errorf("the image does not hold what was written (err %v)", err)
			}
		})
	}
}

func (f *fakeMediaBMC) scsiRaw(cdb []byte) []byte {
	f.t.Helper()
	f.seq++
	f.write(scsiRequest(f.seq, cdb, nil))
	return f.read()
}

func TestDedicatedPortsWithoutEncryption(t *testing.T) {
	b := newDedicatedBMC(t, false)
	c, ep := b.client()
	err := c.Prepare(context.Background())
	var found *bmc.UnconfirmedChannels
	if !errors.As(err, &found) || !found.PlainKVM || len(found.Insecure) != 2 || len(found.TLS) != 0 {
		t.Fatalf("Prepare = %v, want to ask about an unencrypted KVM and media", err)
	}
	select {
	case <-b.kvm:
		t.Fatal("the KVM port was used before the user agreed")
	default:
	}

	if err := ep.Policy.Store.SetConsent(ep.Policy.Device, false, true); err != nil {
		t.Fatal(err)
	}
	if err := c.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare with consent: %v", err)
	}
	startDedicated(t, b, c)
}

// A BMC whose KVM was encrypted may not lose that on a reconnect, even with consent on record.
func TestDedicatedPortRefusesADowngrade(t *testing.T) {
	b := newDedicatedBMC(t, false)
	c, ep := b.client()
	if err := ep.Policy.Store.SetConsent(ep.Policy.Device, false, true); err != nil {
		t.Fatal(err)
	}
	if err := ep.RememberKVMTLS(); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	c.Start(context.Background(), sink)
	select {
	case <-c.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the client kept trying")
	}
	if _, _, _, st := sink.snapshot(); len(st) == 0 || !strings.Contains(st[len(st)-1], "without encryption") {
		t.Errorf("statuses %q", st)
	}
	select {
	case <-b.kvm:
		t.Error("the unencrypted KVM port was used")
	default:
	}
}

func TestPrepareAsksAboutTheKVMCertificate(t *testing.T) {
	b := newDedicatedBMC(t, true)
	c, ep := b.client()
	// The user trusts another certificate than the one the KVM port shows.
	if err := ep.Policy.Store.Replace(ep.Policy.Device, []string{strings.Repeat("AB", 32)}); err != nil {
		t.Fatal(err)
	}
	l, err := parseLaunch(launchPage("-kvmport", fmt.Sprint(listen(t, &b.web.TLS.Certificates[0], func(net.Conn) {}))))
	if err != nil {
		t.Fatal(err)
	}
	err = checkChannels(context.Background(), c.ep, l)
	var found *bmc.UnconfirmedChannels
	if !errors.As(err, &found) || len(found.TLS) != 1 || found.TLS[0].Cert.Fingerprint != trust.Fingerprint(b.web.Certificate()) {
		t.Errorf("checkChannels = %v, want the KVM certificate", err)
	}
}

func TestVideoAcceptsLumaTablesForChroma(t *testing.T) {
	f := amiFrame(aspeed.Header{Width: 8, Height: 8}, make([]byte, 16), false)
	f[offTableMapping] = 1
	if h, _, err := parseFrame(f); err != nil || !h.ChromaUsesLuma {
		t.Errorf("mapping 1: %+v, %v", h, err)
	}
	f[offTableMapping] = 2
	if _, _, err := parseFrame(f); err == nil {
		t.Error("mapping 2: want an error")
	}
}

// FuzzParseLaunch checks that whatever the BMC sends, an accepted launch has usable ports and
// tokens that fit their packets.
func FuzzParseLaunch(f *testing.F) {
	f.Add(launchPage("-kvmsecure", "0", "-kvmport", "7578", "-cdport", "0"))
	f.Add(launchPage("-singleportenabled", "1", "-kvmsecure", "1", "-webcookie", "c"))
	f.Fuzz(func(t *testing.T, page string) {
		l, err := parseLaunch(page)
		if err != nil {
			return
		}
		for _, p := range []int{l.KVMPort, l.WebPort, l.mediaPort(serviceCD), l.mediaPort(serviceFloppy), l.mediaPort(serviceHardDisk)} {
			if p < 1 || p > 65535 {
				t.Fatalf("port %d in %+v", p, l)
			}
		}
		if len(l.KVMToken) == 0 || len(l.KVMToken) >= validationTokenLen {
			t.Fatalf("token of %d bytes", len(l.KVMToken))
		}
	})
}
