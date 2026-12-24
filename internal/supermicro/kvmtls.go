package supermicro

import (
	"context"
	"errors"
	"log"
	"net"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

// "KVM SSL" firmware serves the same RFB dialogue inside TLS on a port of its own. Only the KVM
// ticket, fetched after login, says whether the option is on and which port it uses. The ticket
// comes over the web server's verified TLS, so the client follows it.

// kvmTLSPort is the "KVM SSL" port unless the BMC is configured otherwise.
const kvmTLSPort = 3520

const (
	kvmProbeDialTimeout = 1500 * time.Millisecond
	kvmProbeTimeout     = 10 * time.Second
)

// ErrKVMTLSLost means a BMC whose KVM was encrypted before now hands out a ticket for a plain one.
var ErrKVMTLSLost = errors.New(`this BMC's KVM was encrypted before and now is not; turn "KVM SSL" back on in ` +
	"the BMC's web interface, or forget this device in the connection manager and connect again to accept it")

// errKVMUntrusted means the "KVM SSL" port presented a certificate the user has not accepted.
var errKVMUntrusted = errors.New("the KVM's certificate is not trusted")

// KVMSecurity is how the most recent KVM connection was carried.
type KVMSecurity int

// KVM connection states.
const (
	KVMNotConnected KVMSecurity = iota // none has been established yet
	KVMPlain                           // plain RFB
	KVMTLS                             // RFB inside TLS
)

// KVMSecurity reports how the most recent KVM connection was carried.
func (c *Client) KVMSecurity() KVMSecurity {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.kvm
}

// setKVMSecurity notes an established KVM connection. The first encrypted one is remembered for
// the device, so a later plain ticket is refused.
func (c *Client) setKVMSecurity(s KVMSecurity) {
	c.mu.Lock()
	c.kvm = s
	c.mu.Unlock()
	if s != KVMTLS {
		return
	}
	if err := c.ep.RememberKVMTLS(); err != nil {
		log.Printf("[Supermicro] Could not remember that the KVM is encrypted: %v", err)
	}
}

// Prepare fetches the ticket for the first KVM connection after Login. If it names a TLS port whose
// certificate the user has not accepted, it returns a *bmc.UnconfirmedChannels: the probe before
// login knows only the default port. Any other failure is left for Run, which retries.
func (c *Client) Prepare(ctx context.Context) error {
	ticket, err := c.web.FetchTicket(c.host)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		log.Printf("[Supermicro] KVM ticket: %v", err)
		return nil
	}
	if ticket.TLS {
		if res, ok := probeKVMTLS(ctx, c.ep, ticket.Port); ok {
			if err := c.ep.Unconfirmed(res); err != nil {
				return err
			}
		}
	}
	c.mu.Lock()
	c.prepared = &ticket
	c.mu.Unlock()
	return ctx.Err()
}

// ProbeKVMTLS learns the certificate of the "KVM SSL" port, without authenticating, so that the
// user can confirm it before logging in. It reports false if nothing there speaks TLS. An open
// port does not prove that the KVM will use it: see the ticket.
func ProbeKVMTLS(ctx context.Context, ep *bmc.Endpoint) (trust.ProbeResult, bool) {
	return probeKVMTLS(ctx, ep, kvmTLSPort)
}

func probeKVMTLS(ctx context.Context, ep *bmc.Endpoint, port int) (trust.ProbeResult, bool) {
	if err := ep.AllowPort(port); err != nil {
		return trust.ProbeResult{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, kvmProbeTimeout)
	defer cancel()
	dial := func(ctx context.Context) (net.Conn, error) {
		dctx, dcancel := context.WithTimeout(ctx, kvmProbeDialTimeout)
		defer dcancel()
		return ep.DialPort(dctx, port)
	}
	res, err := trust.ProbeWithFallback(ctx, dial, ep.Host, "kvm")
	return res, err == nil
}
