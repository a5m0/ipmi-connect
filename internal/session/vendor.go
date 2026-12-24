package session

import (
	"compress/gzip"
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/dell"
	"github.com/a5m0/ipmi-connect/internal/megarac"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

type netConn = net.Conn

// Vendor is one BMC family's implementation.
type Vendor struct {
	Name string
	// DetectPort, if open, identifies the vendor, though perhaps only after other checks.
	DetectPort int
	// DetectRFB means DetectPort identifies the vendor only if the server there speaks RFB.
	DetectRFB bool
	// Probe learns the certificates of TLS channels besides the web server, and lists the
	// channels that are not effectively encrypted. It must not authenticate.
	Probe func(ctx context.Context, ep *bmc.Endpoint) (tls []trust.ProbeResult, insecure []string, err error)
	// KVMTLSFromTicket means only the BMC's launch ticket, fetched after login over verified TLS,
	// tells whether the KVM uses TLS. Probe then proves neither that it does nor that it has
	// stopped doing so: the vendor's client remembers it and refuses a downgrade.
	KVMTLSFromTicket bool
	// Connect logs in and starts the session. Every connection must go through ep.
	Connect func(ctx context.Context, ep *bmc.Endpoint, user, password string, d Display) (*Live, error)
}

// Live is a running vendor session.
type Live struct {
	Host     string
	Console  bmc.Console
	Model    string
	Firmware string
	// Stop ends the session: stops the background loops, ejects virtual media and logs out.
	// It must be safe to call once and must not return before the BMC session is closed (or
	// has failed to close).
	Stop func()
	// Channels describes the security of each channel.
	Channels func() []bmc.ChannelSecurity

	stopPing func() // set by the Manager while connected
}

const (
	probeDialTimeout = 1500 * time.Millisecond
	probeHTTPTimeout = 5 * time.Second
	// rfbBannerTimeout is how long an RFB server may take to send its version.
	rfbBannerTimeout = 2 * time.Second
	// ivtpGreetingTimeout is how long a MegaRAC KVM port may take to send its first message.
	ivtpGreetingTimeout = time.Second
)

// portOpen reports whether the BMC accepts connections on port. It sends nothing.
func portOpen(ctx context.Context, ep *bmc.Endpoint, port int) bool {
	conn, err := dialProbe(ctx, ep, port)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// firstOpenPort returns the first of ports that accepts connections, or ports[0] if none does.
func firstOpenPort(ctx context.Context, ep *bmc.Endpoint, ports ...int) int {
	for _, p := range ports {
		if portOpen(ctx, ep, p) {
			return p
		}
	}
	return ports[0]
}

func dialProbe(ctx context.Context, ep *bmc.Endpoint, port int) (netConn, error) {
	if err := ep.AllowPort(port); err != nil {
		return nil, err
	}
	dctx, cancel := context.WithTimeout(ctx, probeDialTimeout)
	defer cancel()
	return ep.DialPort(dctx, port)
}

// speaksRFB reports whether the server on conn opens with an RFB version, as ATEN's plain KVM
// does. An iDRAC on the same port waits for the client to speak first.
func speaksRFB(conn netConn) bool {
	_ = conn.SetReadDeadline(time.Now().Add(rfbBannerTimeout))
	magic := make([]byte, 4)
	_, err := io.ReadFull(conn, magic)
	return err == nil && string(magic) == "RFB "
}

// speaksIVTP reports whether the server on conn opens with MegaRAC's "session accepted" message. A
// Dell on the same port (7578) waits for the client to speak first.
func speaksIVTP(conn netConn) bool {
	_ = conn.SetReadDeadline(time.Now().Add(ivtpGreetingTimeout))
	kind := make([]byte, 2)
	_, err := io.ReadFull(conn, kind)
	return err == nil && kind[0] == megarac.SessionAccepted && kind[1] == 0
}

// detectByPort identifies the vendor from its open KVM port. It sends nothing. iDRAC7/8 share
// ATEN's port, so an open one that does not speak RFB identifies nobody: detectByWeb decides.
// MegaRAC without KVM encryption shares Dell's.
func detectByPort(ctx context.Context, ep *bmc.Endpoint, vendors map[bmc.TargetType]*Vendor) bmc.TargetType {
	for _, t := range []bmc.TargetType{bmc.TargetDell, bmc.TargetSupermicro} {
		v := vendors[t]
		if v == nil || v.DetectPort == 0 {
			continue
		}
		conn, err := dialProbe(ctx, ep, v.DetectPort)
		if err != nil {
			continue
		}
		if t == bmc.TargetDell && speaksIVTP(conn) {
			_ = conn.Close()
			return bmc.TargetMegaRAC
		}
		known := !v.DetectRFB || speaksRFB(conn)
		_ = conn.Close()
		if known {
			return t
		}
	}
	return ""
}

// detectByWeb asks the web server what it is: first whether it is an iDRAC, then its banner, and
// failing both, whether the port MegaRAC or ATEN uses is open. Call it only once the web server's
// certificate is trusted: ep's client enforces the policy.
func detectByWeb(ctx context.Context, ep *bmc.Endpoint, vendors map[bmc.TargetType]*Vendor) bmc.TargetType {
	if kind := dell.DiscoverIDRAC(ctx, ep); kind != "" {
		log.Printf("[Session] %q is an %s", ep.Host, kind)
		return bmc.TargetDell
	}
	if t := detectByBanner(ctx, ep); t != "" {
		return t
	}
	// For ATEN, that is firmware that carries its KVM in TLS on this port, so it sent no RFB banner.
	for _, t := range []bmc.TargetType{bmc.TargetMegaRAC, bmc.TargetSupermicro} {
		if v := vendors[t]; v != nil && v.DetectPort != 0 && portOpen(ctx, ep, v.DetectPort) {
			return t
		}
	}
	return ""
}

// maxBannerBody bounds how much of the login page detection reads.
const maxBannerBody = 64 << 10

// detectByBanner reads the web server's Server header and its login page. Call it only once the web server's certificate is trusted: ep's client enforces the policy.
func detectByBanner(ctx context.Context, ep *bmc.Endpoint) bmc.TargetType {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.BaseURL()+"/", nil)
	if err != nil {
		return ""
	}
	resp, err := ep.HTTPClient(probeHTTPTimeout).Do(req)
	if err != nil {
		log.Printf("[Session] Vendor detection request: %v", err)
		return ""
	}
	defer resp.Body.Close()
	server := strings.ToLower(resp.Header.Get("Server"))
	if strings.Contains(server, "appweb") {
		return bmc.TargetDell
	}
	// AMI MegaRAC SP's login page is titled "Megarac SP". Look at it before the Server header: some
	// boards send none, but others run lighttpd, as ATEN's firmware does.
	if strings.Contains(strings.ToLower(readPage(resp)), "<title>megarac") || megaracSessionAPI(ctx, ep) {
		return bmc.TargetMegaRAC
	}
	if strings.Contains(server, "lighttpd") {
		return bmc.TargetSupermicro
	}
	return ""
}

// readPage returns the start of a page, unpacked: MegaRAC sends it gzip-encoded even though the
// client does not ask for compression.
func readPage(resp *http.Response) string {
	var body io.Reader = resp.Body
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(io.LimitReader(resp.Body, maxBannerBody))
		if err != nil {
			return ""
		}
		defer func() { _ = gz.Close() }()
		body = gz
	}
	page, _ := io.ReadAll(io.LimitReader(body, maxBannerBody))
	return string(page)
}

// megaracSessionAPI reports whether the web server answers MegaRAC's session check, for firmware
// whose vendor has replaced the login page. It needs no login.
func megaracSessionAPI(ctx context.Context, ep *bmc.Endpoint) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.BaseURL()+"/rpc/WEBSES/validate.asp", nil)
	if err != nil {
		return false
	}
	resp, err := ep.HTTPClient(probeHTTPTimeout).Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	page := readPage(resp)
	return resp.StatusCode == http.StatusOK && strings.Contains(page, "WEBVAR_JSONVAR_WEB_SESSION_VALIDATE") &&
		strings.Contains(page, "HAPI_STATUS")
}

// tlsChannel describes a channel carried by an accepted TLS connection.
func tlsChannel(name string, c trust.Connection, ok bool) bmc.ChannelSecurity {
	if !ok {
		return bmc.ChannelSecurity{Channel: name, Encryption: bmc.EncTLS, Auth: bmc.AuthNone, Note: "not connected yet"}
	}
	ch := bmc.ChannelSecurity{
		Channel: name, Encryption: bmc.EncTLS, Protocol: c.Version, Cipher: c.Cipher,
		Auth: c.Auth, Fingerprint: c.Fingerprint,
	}
	if c.Legacy {
		ch.Encryption = bmc.EncLegacyTLS
		ch.Note = "obsolete TLS, allowed for this device"
	}
	return ch
}
