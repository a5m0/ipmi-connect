package session

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
	"github.com/a5m0/ipmi-connect/internal/megarac"
	"github.com/a5m0/ipmi-connect/internal/trust"
)

const megaracPowerPollInterval = 15 * time.Second

// megaracVendor is AMI MegaRAC SP. Some boards (the ASUS ASMB8-iKVM) tunnel the KVM through the web
// server's TLS port, so there is no other channel to probe; others (the Lenovo RD450X) have
// dedicated KVM and media ports, with or without TLS. Which it is, only the launch fetched after
// login tells, so Connect asks about those channels.
func megaracVendor() *Vendor {
	return &Vendor{
		Name:       string(bmc.TargetMegaRAC),
		DetectPort: megarac.KVMTLSPort,
		Probe: func(context.Context, *bmc.Endpoint) ([]trust.ProbeResult, []string, error) {
			return nil, nil, nil
		},
		KVMTLSFromTicket: true,
		Connect:          connectMegaRAC,
	}
}

// connectMegaRAC logs in, then keeps a KVM session up in the background.
func connectMegaRAC(ctx context.Context, ep *bmc.Endpoint, user, password string, d Display) (*Live, error) {
	client := megarac.NewClient(ep, user, password)
	if err := client.Login(); err != nil {
		return nil, err
	}
	if err := client.Prepare(ctx); err != nil {
		client.Logout()
		return nil, err
	}
	if ctx.Err() != nil {
		client.Logout()
		return nil, ctx.Err()
	}
	runCtx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); pollPower(runCtx, d, client, megaracPowerPollInterval, "[MegaRAC]") }()
	client.Start(runCtx, d)
	var once sync.Once
	return &Live{
		Console: client,
		Model:   "AMI MegaRAC SP",
		Stop: func() {
			once.Do(func() {
				client.CloseMedia() // first, as JViewer does: MEDIA_STATE 0 goes out on the live KVM session
				cancel()
				client.Logout() // waits for the KVM session to close first
				wg.Wait()
			})
		},
		Channels: func() []bmc.ChannelSecurity {
			l, launched := client.Launched()
			return megaracChannels(ep.Policy.Connections(), l, launched)
		},
	}, nil
}

// megaracChannels describes the channels of a session opened with l.
func megaracChannels(conns map[string]trust.Connection, l megarac.Launch, launched bool) []bmc.ChannelSecurity {
	web, ok := conns["https"]
	out := []bmc.ChannelSecurity{tlsChannel("Web interface (login, power, tickets)", web, ok)}
	if launched && l.SinglePort {
		return append(out,
			tlsChannel("KVM (tunnelled through the web port)", web, ok),
			tlsChannel("Virtual media (tunnelled through the web port)", web, ok))
	}
	channel := func(name, endpoint string, secure bool) bmc.ChannelSecurity {
		c, ok := conns[endpoint]
		if launched && !secure {
			return bmc.ChannelSecurity{Channel: name, Encryption: bmc.EncNone, Auth: bmc.AuthNone, Note: "encryption is off in the BMC's settings"}
		}
		return tlsChannel(name, c, ok)
	}
	return append(out, channel("KVM", "kvm", l.Secure), channel("Virtual media", "vmedia", l.MediaSecure))
}

// pollPower refreshes the reported power state; a failed read is UNKNOWN rather than a stale value.
func pollPower(ctx context.Context, d Display, r bmc.PowerReader, every time.Duration, tag string) {
	update := func() {
		state, err := r.PowerState()
		if err != nil {
			log.Printf("%s Power status: %v", tag, err)
			state = bmc.PowerStateUnknown
		}
		d.SetPower(state)
	}
	update()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			update()
		}
	}
}
