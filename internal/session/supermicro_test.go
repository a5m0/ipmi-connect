package session

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/a5m0/ipmi-connect/internal/supermicro"
)

// The consent dialog shows the "KVM SSL" port's certificate when the BMC has one, and says the
// KVM is encrypted only while that option stays on; otherwise the KVM is plain RFB.
func TestProbeSupermicroKVMSSL(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler()) // any TLS server will do as the KVM port
	defer srv.Close()
	ep := bannerEndpoint(t, srv)
	port := srv.Listener.Addr().(*net.TCPAddr).Port

	results, insecure, err := probeSupermicro(context.Background(), ep, port)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Endpoint != supermicro.KVMSSLEndpoint {
		t.Errorf("results %+v, want the %s certificate", results, supermicro.KVMSSLEndpoint)
	}
	if !slices.Equal(insecure, []string{smInsecureMaybeKVM, smInsecureVMedia}) {
		t.Errorf("insecure %q, want the KVM SSL caveat and virtual media", insecure)
	}

	srv.Close()
	results, insecure, err = probeSupermicro(context.Background(), ep, port)
	if err != nil || len(results) != 0 {
		t.Fatalf("closed port: results %+v, err %v; want none", results, err)
	}
	if !slices.Equal(insecure, []string{smInsecurePlainKVM, smInsecureVMedia}) {
		t.Errorf("insecure %q, want plain KVM and virtual media", insecure)
	}
}
