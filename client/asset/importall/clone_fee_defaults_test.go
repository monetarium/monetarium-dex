// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package importall

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
)

// TestCloneFeeDefaults checks that every wallet type that the btc driver and its
// clones register has its own coin's fallback fee and fee rate limit: in the
// options it shows, which core fills in for missing settings, and without those
// settings, when opened and when reconfigured. Values the user set win. An order
// on a server whose maximum fee rate is over the limit is refused.
func TestCloneFeeDefaults(t *testing.T) {
	for _, tt := range []struct {
		symbol, walletType string
		fallback, limit    uint64 // sats/byte
	}{
		{"btc", "bitcoindRPC", 100, 1400},
		{"btc", "SPV", 100, 1400},
		{"btc", "electrumRPC", 100, 1400},
		{"ltc", "litecoindRPC", 10, 100},
		{"ltc", "SPV", 10, 100},
		{"ltc", "electrumRPC", 10, 100},
		{"bch", "bitcoindRPC", 100, 1400},
		{"dgb", "digibytedRPC", 200, 5000},
		{"doge", "dogecoindRPC", 4000, 50_000},
		{"dash", "dashdRPC", 1, 20},
		{"firo", "firodRPC", 1, 20},
		{"firo", "electrumRPC", 1, 20},
		{"zcl", "zclassicdRPC", 10, 1000},
	} {
		t.Run(tt.symbol+"/"+tt.walletType, func(t *testing.T) {
			assetID, _ := dex.BipSymbolID(tt.symbol)
			def, err := asset.WalletDef(assetID, tt.walletType)
			if err != nil {
				t.Fatal(err)
			}
			shown := make(map[string]string)
			for _, opt := range def.ConfigOpts {
				shown[opt.Key] = opt.DefaultValue
			}
			perKB := func(rate uint64) string { return strconv.FormatFloat(float64(rate)*1000/1e8, 'f', -1, 64) }
			if f, l := shown["fallbackfee"], shown["feeratelimit"]; f != perKB(tt.fallback) || l != perKB(tt.limit) {
				t.Errorf("shows a fallback of %s and a limit of %s, want %s and %s", f, l, perKB(tt.fallback), perKB(tt.limit))
			}

			settings := func(more ...string) map[string]string {
				s := map[string]string{"rpcuser": "u", "rpcpassword": "p", "rpcport": "1"}
				for i := 0; i < len(more); i += 2 {
					s[more[i]] = more[i+1]
				}
				return s
			}
			w, err := asset.OpenWallet(assetID, &asset.WalletConfig{
				Type:     tt.walletType,
				Settings: settings(),
				DataDir:  t.TempDir(),
			}, dex.StdOutLogger("T", dex.LevelOff), dex.Mainnet)
			if err != nil {
				t.Fatalf("OpenWallet: %v", err)
			}
			// The bond fee buffer follows the rate up to the limit, and from there
			// on it is that of the fallback.
			check := func(when string, fallback, limit uint64) {
				t.Helper()
				buffer := w.(asset.Bonder).BondsFeeBuffer
				one := buffer(1)
				if under, at := buffer(limit-1)/one, buffer(limit)/one; under != limit-1 || at != fallback {
					t.Errorf("%s: a rate of %d is taken as %d and %d as %d, want %d and the fallback %d",
						when, limit-1, under, limit, at, limit-1, fallback)
				}
				want := fmt.Sprintf("%s: server's max fee rate %d higher than configued fee rate limit %d", tt.symbol, limit+1, limit)
				refused := func(name string, fund func() error) {
					t.Helper()
					defer func() {
						if r := recover(); r != nil { // it went on to the node, which is not connected
							t.Errorf("%s: %s did not refuse the order: %v", when, name, r)
						}
					}()
					if err := fund(); err == nil || err.Error() != want {
						t.Errorf("%s: %s error %v, want %s", when, name, err, want)
					}
				}
				refused("FundOrder", func() error {
					_, _, _, err := w.FundOrder(&asset.Order{Value: 1e8, MaxSwapCount: 1, MaxFeeRate: limit + 1})
					return err
				})
				refused("FundMultiOrder", func() error {
					_, _, _, err := w.FundMultiOrder(&asset.MultiOrder{Values: []*asset.MultiOrderValue{{Value: 1e8, MaxSwapCount: 1}}, MaxFeeRate: limit + 1}, 0)
					return err
				})
			}
			check("opened", tt.fallback, tt.limit)

			reconfigure := func(s map[string]string) {
				t.Helper()
				// Another type leaves the node alone; the settings are taken all the same.
				if _, err := w.(asset.LiveReconfigurer).Reconfigure(context.Background(), &asset.WalletConfig{Type: "other", Settings: s}, ""); err != nil {
					t.Fatalf("Reconfigure: %v", err)
				}
			}
			reconfigure(settings("fallbackfee", perKB(7), "feeratelimit", perKB(33)))
			check("set by the user", 7, 33)
			reconfigure(settings())
			check("reconfigured without them", tt.fallback, tt.limit)
		})
	}
}

// TestCreateWithoutFeeSettings checks that a native BTC wallet can be created
// with no fee settings.
func TestCreateWithoutFeeSettings(t *testing.T) {
	if err := asset.CreateWallet(0, &asset.CreateWalletParams{
		Type:    "SPV",
		Seed:    make([]byte, 32),
		Pass:    []byte("pass"),
		DataDir: t.TempDir(),
		Net:     dex.Regtest,
		Logger:  dex.StdOutLogger("T", dex.LevelOff),
	}); err != nil {
		t.Fatal(err)
	}
}
