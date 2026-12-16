//go:build !harness && !botlive

package core

import (
	"testing"

	"decred.org/dcrdex/dex/msgjson"
)

// TestBondAssetMismatch checks that core ignores a bond asset in the server's
// config that is not a known asset under its own ID.
func TestBondAssetMismatch(t *testing.T) {
	for _, tt := range []struct {
		name, symbol string
		bondAsset    *msgjson.BondAsset
	}{
		{"another asset's ID", "btc", &msgjson.BondAsset{ID: 2, Amt: 1, Confs: 1}},
		{"unknown symbol", "notacoin", &msgjson.BondAsset{ID: 0, Amt: 1, Confs: 1}},
		{"null", "btc", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			rig.dc.cfg.BondAssets = map[string]*msgjson.BondAsset{"dcr": dcrBondAsset, tt.symbol: tt.bondAsset}
			rig.queueConfig()
			if _, err := rig.dc.refreshServerConfig(); err != nil {
				t.Fatal(err)
			}
			assets, _ := rig.dc.bondAssets()
			if len(assets) != 1 || assets[dcrBondAsset.ID] == nil {
				t.Fatalf("bond assets %v, want DCR only", assets)
			}
			if assets := rig.core.dexBondConfig(rig.dc, 0).bondAssets; len(assets) != 1 || assets[dcrBondAsset.ID] == nil {
				t.Fatalf("bond assets for rotation %v, want DCR only", assets)
			}
		})
	}
}
