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

// The ATEN channels without effective encryption. Virtual media is always RC4 under a public
// key. The KVM is plain RFB unless the firmware's "KVM SSL" option is on, which only the ticket
// says for sure, after login.
const (
	smInsecurePlainKVM = "KVM: plain RFB, so the screen and every keystroke cross the network unencrypted"
	smInsecureMaybeKVM = "KVM: inside TLS while the BMC's \"KVM SSL\" option is on (its TLS KVM port answered); " +
		"plain RFB, with the screen and every keystroke unencrypted, if that option is turned off"
	smInsecureVMedia = "Virtual media: RC4 under a key published in the vendor's client, so disk data is effectively unencrypted"
)

func supermicroVendor() *Vendor {
	return &Vendor{
		Name:       string(bmc.TargetSupermicro),
		DetectPort: supermicroKVMPort,
		Probe: func(ctx context.Context, ep *bmc.Endpoint) ([]trust.ProbeResult, []string, error) {
			return probeSupermicro(ctx, ep, supermicro.DefaultKVMSSLPort)
		},
		Connect: connectSupermicro,
	}
}

// probeSupermicro learns the certificate of the "KVM SSL" port, if the BMC has one, so the user
// can review it with the web server's before anything is sent.
func probeSupermicro(ctx context.Context, ep *bmc.Endpoint, kvmSSLPort int) ([]trust.ProbeResult, []string, error) {
	res, offered, err := supermicro.ProbeKVMSSL(ctx, ep, kvmSSLPort)
	if err != nil {
		return nil, nil, err
	}
	if !offered {
		return nil, []string{smInsecurePlainKVM, smInsecureVMedia}, nil
	}
	return []trust.ProbeResult{res}, []string{smInsecureMaybeKVM, smInsecureVMedia}, nil
}

// connectSupermicro logs in, then keeps an ATEN iKVM session up in the background.
func connectSupermicro(ctx context.Context, ep *bmc.Endpoint, user, password string, d Display) (*Live, error) {
	client := supermicro.NewClient(ep, user, password)
	if err := client.Login(); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		client.Logout()
		return nil, ctx.Err()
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
			conns := ep.Policy.Connections()
			web, ok := conns["https"]
			kvm := bmc.ChannelSecurity{Channel: "KVM", Encryption: bmc.EncNone, Auth: bmc.AuthNone, Note: "plain RFB: screen and keystrokes are unencrypted"}
			if client.KVMOverTLS() {
				c, ok := conns[supermicro.KVMSSLEndpoint]
				kvm = tlsChannel("KVM (\"KVM SSL\")", c, ok)
			}
			return []bmc.ChannelSecurity{
				tlsChannel("Web interface (login, power, tickets)", web, ok),
				kvm,
				{Channel: "Virtual media", Encryption: bmc.EncWeak, Auth: bmc.AuthNone, Note: "RC4 under a publicly known key: effectively unencrypted"},
			}
		},
	}, nil
}
