//go:build !harness && !botlive

package core

import (
	"bytes"
	"testing"
	"time"

	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex/msgjson"
)

// tRefundDB is a TDB that keeps the coin IDs of the bonds marked refunded.
type tRefundDB struct {
	*TDB
	refunded [][]byte
}

func (tdb *tRefundDB) BondRefunded(_ string, _ uint32, coinID []byte) error {
	tdb.refunded = append(tdb.refunded, coinID)
	return nil
}

// TestRefundNoAccountKey checks that a bond stored with a view-only record is
// refunded after its lock time, also if it is disabled or the server takes no
// bonds, and that no bond is posted for such a record, also if a failed
// discovery has left its keys in memory.
func TestRefundNoAccountKey(t *testing.T) {
	for _, tt := range []struct {
		name                           string
		disabled, keyInMemory, noAsset bool
	}{{name: "enabled"}, {name: "disabled", disabled: true}, {name: "key in memory", keyInMemory: true}, {name: "no bond assets", noAsset: true}} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			rig.core.Login(tPW) // bond keys
			refundDB := &tRefundDB{TDB: rig.db}
			rig.core.db = refundDB
			wallet, tWallet := newTWallet(dcrBondAsset.ID)
			tWallet.contractExpired, tWallet.refundBondCoin = true, &tCoin{}
			rig.core.wallets[dcrBondAsset.ID] = wallet

			now := time.Now()
			bond := func(id byte, lockTime time.Time) *db.Bond {
				return &db.Bond{AssetID: dcrBondAsset.ID, CoinID: []byte{id}, Amount: dcrBondAsset.Amt, Strength: 1,
					LockTime: uint64(lockTime.Unix()), Confirmed: true}
			}
			acct := rig.dc.acct
			acct.viewOnly, acct.disabled = true, tt.disabled
			if !tt.keyInMemory {
				acct.encKey, acct.privKey = nil, nil
			}
			if tt.noAsset {
				rig.dc.cfg.BondAssets = nil
			}
			rig.queuePrevalidateBond()
			acct.bondAsset, acct.targetTier = dcrBondAsset.ID, 2
			acct.bonds = []*db.Bond{bond(1, now.Add(-time.Minute)), bond(2, now.Add(365*24*time.Hour))}

			rig.core.rotateBonds(rig.core.ctx)
			if len(refundDB.refunded) != 1 || !bytes.Equal(refundDB.refunded[0], []byte{1}) {
				t.Fatalf("refunded bonds %x, want 01", refundDB.refunded)
			}
			if len(acct.bonds) != 1 || len(acct.expiredBonds) != 0 || len(acct.pendingBonds) != 0 {
				t.Fatalf("%d live, %d expired, %d pending bonds; want 1, 0, 0",
					len(acct.bonds), len(acct.expiredBonds), len(acct.pendingBonds))
			}
		})
	}
}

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
