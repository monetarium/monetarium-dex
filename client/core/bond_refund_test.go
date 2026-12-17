//go:build !harness && !botlive

package core

import (
	"bytes"
	"testing"
	"time"

	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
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
		{"no amount", "btc", &msgjson.BondAsset{ID: 0, Confs: 1}},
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

// TestRenewalOffNoWallet checks that renewal is turned off, in the DB too, when
// the bond asset's wallet cannot be used, and that nothing else is.
func TestRenewalOffNoWallet(t *testing.T) {
	const otherAsset = 0 // BTC
	for name, breakWallet := range map[string]func(*Core, *xcWallet, *TXCWallet){
		"no wallet":    func(c *Core, _ *xcWallet, _ *TXCWallet) { delete(c.wallets, dcrBondAsset.ID) },
		"disconnected": func(_ *Core, w *xcWallet, _ *TXCWallet) { w.hookedUp = false },
		"locked":       func(_ *Core, w *xcWallet, tw *TXCWallet) { tw.locked, tw.unlockErr, w.encPass = true, tErr, []byte{1} },
		"no balance":   func(_ *Core, _ *xcWallet, tw *TXCWallet) { tw.balErr = tErr },
	} {
		t.Run(name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			rig.dc.cfg.BondAssets[dex.BipIDSymbol(otherAsset)] = &msgjson.BondAsset{ID: otherAsset, Amt: 1, Confs: 1}
			acct := rig.dc.acct
			maxBonded := 9 * dcrBondAsset.Amt
			for _, tt := range []struct {
				name      string
				tier      uint64
				assetID   uint32
				turnedOff bool
			}{
				{"off", 0, dcrBondAsset.ID, true},
				{"lower", 1, dcrBondAsset.ID, false},
				{"off in another coin", 0, otherAsset, false},
			} {
				acct.isAuthed, acct.bondAsset, acct.targetTier, acct.maxBondedAmt = true, dcrBondAsset.ID, 2, maxBonded
				rig.db.acct = &db.AccountInfo{Host: acct.host, BondAsset: dcrBondAsset.ID, TargetTier: 2, MaxBondedAmt: maxBonded}
				rig.db.verifyUpdateAccountInfo = false
				for _, assetID := range []uint32{dcrBondAsset.ID, otherAsset} {
					w, tw := newTWallet(assetID)
					rig.core.wallets[assetID] = w
					if assetID == tt.assetID {
						breakWallet(rig.core, w, tw)
						if assetID == otherAsset && name == "no wallet" {
							delete(rig.core.wallets, assetID)
						}
					}
				}
				err := rig.core.UpdateBondOptions(&BondOptionsForm{Host: acct.host, TargetTier: &tt.tier, BondAssetID: &tt.assetID})
				wantTier, wantMax := uint64(2), maxBonded
				if tt.turnedOff {
					wantTier, wantMax = 0, 0
				}
				if (err == nil) != tt.turnedOff || acct.targetTier != wantTier || acct.maxBondedAmt != wantMax || acct.bondAsset != dcrBondAsset.ID {
					t.Fatalf("%s: error %v, target tier %d, max bonded %d in asset %d; want %d and %d in DCR", tt.name, err,
						acct.targetTier, acct.maxBondedAmt, acct.bondAsset, wantTier, wantMax)
				}
				if saved := rig.db.verifyUpdateAccountInfo; saved != tt.turnedOff || saved && (rig.db.acct.TargetTier != 0 || rig.db.acct.MaxBondedAmt != 0) {
					t.Fatalf("%s: saved %v, target tier %d, max bonded %d", tt.name, saved, rig.db.acct.TargetTier, rig.db.acct.MaxBondedAmt)
				}
			}
		})
	}
}

// TestRenewalOffNotSaved checks that bond options that could not be saved are
// not left set in memory.
func TestRenewalOffNotSaved(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	acct := rig.dc.acct
	acct.isAuthed, acct.bondAsset, acct.targetTier = true, dcrBondAsset.ID, 2
	rig.core.wallets[dcrBondAsset.ID], _ = newTWallet(dcrBondAsset.ID)
	rig.db.updateAccountInfoErr = tErr
	var off uint64
	if err := rig.core.UpdateBondOptions(&BondOptionsForm{Host: acct.host, TargetTier: &off}); err == nil || acct.targetTier != 2 {
		t.Fatalf("error %v, target tier %d; want an error and 2", err, acct.targetTier)
	}
}
