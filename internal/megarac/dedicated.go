package megarac

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

// Boards that do not tunnel everything through the web port give the KVM and each virtual drive a
// port of its own. The message sequence is upstream ipmi-connect's (Anton Musin), which worked on
// a Lenovo ThinkServer RD450X.

// Default ports, for a launch that does not name them.
const (
	KVMTLSPort   = 7582
	kvmPlainPort = 7578
)

var (
	mediaTLSPorts   = map[string]int{serviceCD: 5124, serviceFloppy: 5126, serviceHardDisk: 5127}
	mediaPlainPorts = map[string]int{serviceCD: 5120, serviceFloppy: 5122, serviceHardDisk: 5123}
)

// Descriptions of unencrypted channels, for the user's consent.
const (
	plainKVMChannel   = "KVM: the BMC's settings turn its encryption off, so the screen and every keystroke cross the network unencrypted"
	plainMediaChannel = "Virtual media: the BMC's settings turn its encryption off, so disk data crosses the network unencrypted"
)

// ErrKVMTLSLost means the KVM was encrypted before and the BMC now offers it only without TLS, or
// that the user has not allowed an unencrypted one.
var ErrKVMTLSLost = errors.New("the BMC now offers its KVM only without encryption, which is not allowed for this device; " +
	"if you turned KVM encryption off on the BMC, disconnect, Forget the device and connect again")

var errPlainMedia = errors.New("the BMC offers virtual media only without encryption, which is not allowed for this device; " +
	"turn on media encryption on the BMC, or disconnect, Forget the device and connect again to allow it")

// checkChannels returns a *bmc.UnconfirmedChannels if a dedicated-port launch uses channels the
// user has not accepted. It sends nothing but a TLS hello to the KVM port.
func checkChannels(ctx context.Context, ep *bmc.Endpoint, l Launch) error {
	var found bmc.UnconfirmedChannels
	if l.Secure {
		r, err := probeKVM(ctx, ep, l.KVMPort)
		if err != nil {
			return fmt.Errorf("MegaRAC KVM port %d: %w", l.KVMPort, err)
		}
		if u := (*bmc.UnconfirmedChannels)(nil); errors.As(ep.Unconfirmed(r), &u) {
			found.TLS = u.TLS
		}
	} else if !ep.PlainKVMAllowed() {
		found.Insecure, found.PlainKVM = []string{plainKVMChannel}, true
	}
	if !l.MediaSecure && (found.PlainKVM || !ep.InsecureChannelsAllowed()) {
		found.Insecure = append(found.Insecure, plainMediaChannel)
	}
	if len(found.TLS) == 0 && len(found.Insecure) == 0 {
		return nil
	}
	return &found
}

func probeKVM(ctx context.Context, ep *bmc.Endpoint, port int) (trust.ProbeResult, error) {
	dial := func(ctx context.Context) (net.Conn, error) { return dialRaw(ctx, ep, port) }
	return trust.ProbeWithFallback(ctx, dial, ep.Host, "kvm")
}

func dialRaw(ctx context.Context, ep *bmc.Endpoint, port int) (net.Conn, error) {
	if err := ep.AllowPort(port); err != nil {
		return nil, err
	}
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	return ep.DialPort(dctx, port)
}

// dialDedicated connects to a dedicated port, over TLS unless secure is false. The caller has
// checked that an unencrypted channel is allowed.
func dialDedicated(ctx context.Context, ep *bmc.Endpoint, port int, secure bool, endpoint string) (net.Conn, error) {
	raw, err := dialRaw(ctx, ep, port)
	if err != nil || !secure {
		return raw, err
	}
	conn, err := ep.TLSClient(ctx, raw, endpoint)
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("TLS: %w", err)
	}
	return conn, nil
}

// dialKVM opens the dedicated KVM port named by l.
func (c *Client) dialKVM(ctx context.Context, l Launch) (net.Conn, error) {
	if !l.Secure && !c.ep.PlainKVMAllowed() {
		return nil, ErrKVMTLSLost
	}
	conn, err := dialDedicated(ctx, c.ep, l.KVMPort, l.Secure, "kvm")
	if err != nil {
		return nil, fmt.Errorf("KVM port %d: %w", l.KVMPort, err)
	}
	if l.Secure {
		if err := c.ep.RememberKVMTLS(); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("remembering that the KVM is encrypted: %w", err)
		}
	}
	return conn, nil
}

// dialMediaPort opens the dedicated port of service's drive.
func dialMediaPort(ctx context.Context, ep *bmc.Endpoint, l Launch, service string) (net.Conn, error) {
	if !l.MediaSecure && !ep.InsecureChannelsAllowed() {
		return nil, errPlainMedia
	}
	port := l.mediaPort(service)
	conn, err := dialDedicated(ctx, ep, port, l.MediaSecure, "vmedia")
	if err != nil {
		return nil, fmt.Errorf("port %d: %w", port, err)
	}
	return conn, nil
}

func (l Launch) mediaPort(service string) int {
	named := map[string]int{serviceCD: l.CDPort, serviceFloppy: l.FloppyPort, serviceHardDisk: l.DiskPort}[service]
	switch {
	case named != 0:
		return named
	case l.MediaSecure:
		return mediaTLSPorts[service]
	}
	return mediaPlainPorts[service]
}

// dedicatedValidationLen is the VALIDATE_VIDEO_SESSION payload on a dedicated port: the
// single-port fields, then the client's MAC address.
const dedicatedValidationLen = validationPayload + 49

func dedicatedValidation(cred credentials) []byte {
	p := make([]byte, dedicatedValidationLen)
	putValidation(p, cred.kvmToken, cred.clientIP, cred.user)
	putField(p[validationPayload:], cred.clientMAC)
	return append(header(typeValidateSession, dedicatedValidationLen, 0), p...)
}

// localAddress returns the IP address conn uses and, if its interface has one, the MAC address in
// the dash-separated form JViewer sends.
func localAddress(conn net.Conn) (ip, mac string) {
	addr, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok {
		return "", ""
	}
	interfaces, _ := net.Interfaces()
	for _, i := range interfaces {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(addr.IP) {
				return addr.IP.String(), strings.ReplaceAll(i.HardwareAddr.String(), ":", "-")
			}
		}
	}
	return addr.IP.String(), ""
}
