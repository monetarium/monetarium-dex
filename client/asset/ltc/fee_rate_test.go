package ltc

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
)

type tRoundTripper func(*http.Request) (*http.Response, error)

func (f tRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestExternalFeeRateLimit checks that a request for the fee rate has a time limit:
// the wallet's connect waits for it, and with it a login.
func TestExternalFeeRateLimit(t *testing.T) {
	was := http.DefaultClient.Transport
	defer func() { http.DefaultClient.Transport = was }()
	for _, net := range []dex.Network{dex.Mainnet, dex.Testnet, dex.Simnet} {
		asked := false
		http.DefaultClient.Transport = tRoundTripper(func(req *http.Request) (*http.Response, error) {
			asked = true
			if end, limited := req.Context().Deadline(); !limited || time.Until(end) > 4*time.Second || time.Until(end) < 2*time.Second {
				t.Errorf("%s: the request has until %v", net, end)
			}
			return nil, errors.New("test error")
		})
		if _, err := externalFeeRate(context.Background(), net); err == nil || !asked {
			t.Errorf("%s: asked %t, error %v", net, asked, err)
		}
	}
}
