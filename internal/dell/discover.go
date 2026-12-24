package dell

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/a5m0/ipmi-connect/internal/bmc"
)

const (
	discoverTimeout = 5 * time.Second // an iDRAC8 web server can take about 2s to answer
	maxDiscoverBody = 4 << 10         // real replies are about 250 bytes
)

var endpointTypeRegex = regexp.MustCompile(`<ENDPOINTTYPE>(iDRAC[0-9A-Za-z]{0,8})</ENDPOINTTYPE>`)

// DiscoverIDRAC asks the web server whether it is an iDRAC, which needs no login, and returns the
// name it gives itself ("iDRAC7", "iDRAC8"), or "" if it is not one. Call it only once the web
// server's certificate is trusted: ep's client enforces the policy.
func DiscoverIDRAC(ctx context.Context, ep *bmc.Endpoint) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.BaseURL()+"/cgi-bin/discover", nil)
	if err != nil {
		return ""
	}
	resp, err := ep.HTTPClient(discoverTimeout).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoverBody))
	if err != nil {
		return ""
	}
	if m := endpointTypeRegex.FindSubmatch(body); m != nil {
		return string(m[1])
	}
	return ""
}
