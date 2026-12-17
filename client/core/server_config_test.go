//go:build !harness && !botlive

package core

import (
	"testing"

	"decred.org/dcrdex/dex/msgjson"
)

// TestMalformedServerConfig checks that a config with a value core would divide
// by or dereference is refused with an error, and the one in use is kept.
func TestMalformedServerConfig(t *testing.T) {
	for name, spoil := range map[string]func(*msgjson.ConfigResult){
		"no broadcast timeout":       func(cfg *msgjson.ConfigResult) { cfg.BroadcastTimeout = 0 },
		"broadcast timeout of 1 ms":  func(cfg *msgjson.ConfigResult) { cfg.BroadcastTimeout = 1 },
		"broadcast timeout of years": func(cfg *msgjson.ConfigResult) { cfg.BroadcastTimeout = 9e12 },
		"overflowing timeout":        func(cfg *msgjson.ConfigResult) { cfg.BroadcastTimeout = 76480200929599801 },
		"null asset":                 func(cfg *msgjson.ConfigResult) { cfg.Assets[0] = nil },
		"null market":                func(cfg *msgjson.ConfigResult) { cfg.Markets[0] = nil },
		"market without its asset":   func(cfg *msgjson.ConfigResult) { cfg.Assets = cfg.Assets[1:] },
		"market with no lot size":    func(cfg *msgjson.ConfigResult) { cfg.Markets[0].LotSize = 0 },
		"market with no epoch":       func(cfg *msgjson.ConfigResult) { cfg.Markets[0].EpochLen = 0 },
		"market with no parcel size": func(cfg *msgjson.ConfigResult) { cfg.Markets[0].ParcelSize = 0 },
		"market with a parcel of 1 << 64": func(cfg *msgjson.ConfigResult) {
			cfg.Markets[0].LotSize, cfg.Markets[0].ParcelSize = 1<<33, 1<<31
		},
		"endless bond expiry": func(cfg *msgjson.ConfigResult) { cfg.BondExpiry = 1 << 63 },
		"bad pubkey":          func(cfg *msgjson.ConfigResult) { cfg.DEXPubKey = []byte{1} },
	} {
		t.Run(name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			rig.dc.acct.dexPubKey = nil // as on a first connection
			inUse := rig.dc.cfg
			queueConfig(t, rig, spoil)
			tick := rig.dc.ticker.Dur()
			if _, err := rig.dc.refreshServerConfig(); err == nil {
				t.Fatal("no error")
			}
			if rig.dc.cfg != inUse || rig.dc.ticker.Dur() != tick {
				t.Fatal("the refused config replaced the one in use")
			}
			rig.core.exchangeInfo(rig.dc)
		})
	}
}

// queueConfig answers the next config request with the config in use, changed.
func queueConfig(t *testing.T, rig *testRig, change func(*msgjson.ConfigResult)) {
	inUse := rig.dc.cfg
	rig.ws.queueResponse(msgjson.ConfigRoute, func(msg *msgjson.Message, f msgFunc) error {
		resp, _ := msgjson.NewResponse(msg.ID, inUse, nil)
		cfg := new(msgjson.ConfigResult)
		if err := resp.UnmarshalResult(cfg); err != nil {
			t.Error(err)
		}
		change(cfg)
		resp, _ = msgjson.NewResponse(msg.ID, cfg, nil)
		f(resp)
		return nil
	})
}

// TestServerConfigLimits checks the first and the last value that is taken.
func TestServerConfigLimits(t *testing.T) {
	timeout := func(ms uint64) func(*msgjson.ConfigResult) {
		return func(cfg *msgjson.ConfigResult) { cfg.BroadcastTimeout = ms }
	}
	expiry := func(secs uint64) func(*msgjson.ConfigResult) {
		return func(cfg *msgjson.ConfigResult) { cfg.BondExpiry = secs }
	}
	for _, tt := range []struct {
		name   string
		change func(*msgjson.ConfigResult)
		taken  bool
	}{
		{"timeout under 1 s", timeout(999), false},
		{"timeout of 1 s", timeout(1000), true},
		{"timeout of a day", timeout(86_400_000), true},
		{"timeout over a day", timeout(86_400_001), false},
		{"bond expiry of 120 days", expiry(10_368_000), true},
		{"bond expiry over 120 days", expiry(10_368_001), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			queueConfig(t, rig, tt.change)
			if _, err := rig.dc.refreshServerConfig(); (err == nil) != tt.taken {
				t.Fatalf("error %v, want taken %t", err, tt.taken)
			}
		})
	}
}

// TestNullPriceFeed checks a price update after a null price feed, which must
// not leave the spots locked.
func TestNullPriceFeed(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	rig.ws.queueResponse(msgjson.PriceFeedRoute, func(msg *msgjson.Message, f msgFunc) error {
		resp, _ := msgjson.NewResponse(msg.ID, nil, nil)
		f(resp)
		return nil
	})
	rig.dc.subPriceFeed()
	note, _ := msgjson.NewNotification(msgjson.PriceUpdateRoute, &msgjson.Spot{BaseID: tUTXOAssetA.ID, QuoteID: tUTXOAssetB.ID, Rate: 7})
	if err := handlePriceUpdateNote(rig.core, rig.dc, note); err != nil {
		t.Fatal(err)
	}
	if spot := rig.dc.coreMarket(tDcrBtcMktName).SpotPrice; spot == nil || spot.Rate != 7 {
		t.Fatalf("spot price %v, want rate 7", spot)
	}
}

// TestZeroBinSize checks that a candle size too short to divide by is left out.
func TestZeroBinSize(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	book := newBookie(rig.dc, tUTXOAssetA.ID, tUTXOAssetB.ID, []string{"0s", "999us", "-1h", "1ms", "1h"}, tLogger)
	if len(book.candleCaches) != 2 || book.candleCaches["1ms"] == nil || book.candleCaches["1h"] == nil {
		t.Fatalf("candle sizes %v, want 1ms and 1h only", book.candleCaches)
	}
}
