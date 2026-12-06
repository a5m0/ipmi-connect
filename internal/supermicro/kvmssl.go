package supermicro

import (
	"context"
	"log"
	"net"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

// "KVM SSL" is an ATEN firmware option (seen on ASPEED-based boards such as the A1SRi-2558F):
// the JNLP then names a TLS port, 3520 by default, that carries the same RFB dialogue as the
// plain KVM port inside TLS.
const (
	// DefaultKVMSSLPort is the TLS KVM port unless the firmware is configured otherwise.
	DefaultKVMSSLPort = 3520
	// KVMSSLEndpoint names the TLS KVM port in the trust policy and the consent dialog. It is
	// deliberately not "kvm": that name records a KVM port that offered TLS, so that losing it
	// later looks like a downgrade (as on Dell). Here the choice of TLS comes from the ticket,
	// which arrives over the trusted web session, so there is no downgrade to watch for.
	KVMSSLEndpoint = "kvm-ssl"
)

// kvmSSLDialTimeout bounds the probe's connection attempt: X8-era boards have no TLS KVM port,
// and a firewall that drops instead of refusing must not hold up every connection for long.
const kvmSSLDialTimeout = 1500 * time.Millisecond

// ProbeKVMSSL learns the certificate on the BMC's TLS KVM port, without logging in or sending
// any application data. offered is false when nothing answers TLS there, which is the normal
// case for firmware without "KVM SSL". Which port the KVM actually uses is only known after
// login, from the ticket.
func ProbeKVMSSL(ctx context.Context, ep *bmc.Endpoint, port int) (res trust.ProbeResult, offered bool, err error) {
	if err := ep.AllowPort(port); err != nil {
		return trust.ProbeResult{}, false, err
	}
	dial := func(ctx context.Context) (net.Conn, error) {
		dctx, cancel := context.WithTimeout(ctx, kvmSSLDialTimeout)
		defer cancel()
		return ep.DialPort(dctx, port)
	}
	res, err = trust.ProbeWithFallback(ctx, dial, ep.Host, KVMSSLEndpoint)
	if err != nil {
		if ctx.Err() != nil {
			return trust.ProbeResult{}, false, ctx.Err()
		}
		log.Printf("[Supermicro] No TLS on KVM SSL port %d of %q: %q", port, ep.Host, err)
		return trust.ProbeResult{}, false, nil
	}
	return res, true, nil
}
