package dell

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDiscoverIDRAC(t *testing.T) {
	reply8 := `<?xml version="1.0" encoding="UTF-8"?><DISCOVER><RESP><RC>0x0</RC><ENDPOINTTYPE>iDRAC8</ENDPOINTTYPE></RESP></DISCOVER>`
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"iDRAC8", http.StatusOK, reply8, "iDRAC8"},
		{"iDRAC7", http.StatusOK, strings.Replace(reply8, "iDRAC8", "iDRAC7", 1), "iDRAC7"},
		{"not found", http.StatusNotFound, reply8, ""},
		{"another page", http.StatusOK, "<html>login</html>", ""},
		{"a name that is not one", http.StatusOK, "<ENDPOINTTYPE>iDRAC<b>8</b></ENDPOINTTYPE>", ""},
		{"beyond the size limit", http.StatusOK, strings.Repeat(" ", maxDiscoverBody) + reply8, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/cgi-bin/discover" {
					t.Errorf("asked for %s", r.URL.Path)
				}
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}))
			defer srv.Close()
			ep := pinnedEndpoint(t, srv.Listener.Addr().String(), srv.Certificate())
			if got := DiscoverIDRAC(context.Background(), ep); got != c.want {
				t.Errorf("DiscoverIDRAC = %q, want %q", got, c.want)
			}
			if got := DiscoverIDRAC(context.Background(), pinnedEndpoint(t, srv.Listener.Addr().String(), nil)); got != "" {
				t.Errorf("an untrusted web server was believed: %q", got)
			}
		})
	}
}
