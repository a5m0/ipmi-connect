package session

import (
	"context"
	"sync"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/supermicro"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

const (
	supermicroKVMPort   = 5900
	smPowerPollInterval = 15 * time.Second
)

// ATEN channels without effective encryption. Only firmware with "KVM SSL" encrypts the KVM; none
// protects virtual media.
const (
	supermicroPlainKVM = "KVM: plain RFB, so the screen and every keystroke cross the network unencrypted"
	// supermicroMaybeTLS is for a BMC whose "KVM SSL" port is open: whether it is used is known
	// only after login.
	supermicroMaybeTLS = "KVM: encrypted only if the BMC's \"KVM SSL\" option is on; otherwise the screen and every " +
		"keystroke cross the network unencrypted"
	supermicroMedia = "Virtual media: RC4 under a key published in the vendor's client, so disk data is effectively unencrypted"
)

func supermicroVendor() *Vendor {
	return &Vendor{
		Name:       string(bmc.TargetSupermicro),
		DetectPort: supermicroKVMPort,
		DetectRFB:  true,
		Probe: func(ctx context.Context, ep *bmc.Endpoint) ([]trust.ProbeResult, []string, error) {
			if res, ok := supermicro.ProbeKVMTLS(ctx, ep); ok {
				return []trust.ProbeResult{res}, []string{supermicroMaybeTLS, supermicroMedia}, nil
			}
			return nil, []string{supermicroPlainKVM, supermicroMedia}, nil
		},
		KVMTLSFromTicket: true,
		Connect:          connectSupermicro,
	}
}

// supermicroChannels describes the channels of a session whose KVM is carried as kvm says.
func supermicroChannels(conns map[string]trust.Connection, kvm supermicro.KVMSecurity) []bmc.ChannelSecurity {
	web, ok := conns["https"]
	out := []bmc.ChannelSecurity{tlsChannel("Web interface (login, power, tickets)", web, ok)}
	switch kvm {
	case supermicro.KVMTLS:
		c, ok := conns["kvm"]
		out = append(out, tlsChannel("KVM", c, ok))
	case supermicro.KVMPlain:
		out = append(out, bmc.ChannelSecurity{Channel: "KVM", Encryption: bmc.EncNone, Auth: bmc.AuthNone,
			Note: "plain RFB: screen and keystrokes are unencrypted"})
	default:
		out = append(out, bmc.ChannelSecurity{Channel: "KVM", Encryption: bmc.EncNone, Auth: bmc.AuthNone, Note: "not connected yet"})
	}
	return append(out, bmc.ChannelSecurity{Channel: "Virtual media", Encryption: bmc.EncWeak, Auth: bmc.AuthNone,
		Note: "RC4 under a publicly known key: effectively unencrypted"})
}

// connectSupermicro logs in, then keeps an ATEN iKVM session up in the background.
func connectSupermicro(ctx context.Context, ep *bmc.Endpoint, user, password string, d Display) (*Live, error) {
	client := supermicro.NewClient(ep, user, password)
	if err := client.Login(); err != nil {
		return nil, err
	}
	if err := client.Prepare(ctx); err != nil {
		client.Logout()
		return nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); pollPower(runCtx, d, client, smPowerPollInterval, "[Supermicro]") }()
	client.Start(runCtx, d)
	var once sync.Once
	return &Live{
		Console: client,
		Model:   "Supermicro (ATEN iKVM)",
		Stop: func() {
			once.Do(func() {
				cancel()
				client.Logout() // waits for the KVM socket to close first
				wg.Wait()
			})
		},
		Channels: func() []bmc.ChannelSecurity {
			return supermicroChannels(ep.Policy.Connections(), client.KVMSecurity())
		},
	}, nil
}
