//go:build !harness && !botlive

package core

import (
	"errors"
	"math"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex/msgjson"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// tBondWallet records the amount of the last bond made.
type tBondWallet struct {
	*TXCWallet
	amt uint64
}

func (w *tBondWallet) MakeBondTx(ver uint16, amt, feeRate uint64, lockTime time.Time, privKey *secp256k1.PrivateKey, acctID []byte) (*asset.Bond, func(), error) {
	w.amt = amt
	return w.TXCWallet.MakeBondTx(ver, amt, feeRate, lockTime, privKey, acctID)
}

// TestServerBondAmount checks that bond rotation keeps within the user's limit,
// by the amounts really bonded, whatever bond amount the server reports.
func TestServerBondAmount(t *testing.T) {
	const tier, limit = 2, 8e8
	for _, tt := range []struct {
		name      string
		serverAmt uint64
		limit     uint64
		bonded    []uint64 // amounts of live bonds, of strength 1 each
		want      uint64   // bonded after rotation
	}{
		{"overflows at the tier", 1<<63 + limit/2, limit, nil, 0},
		{"overflows at the tier, no limit", 1<<63 + limit/2, 0, nil, 0},
		{"lowered, limit reached", 1e8, limit, []uint64{limit}, limit},
		{"lowered, part of the limit left", 1e8, limit, []uint64{limit - 1e8}, limit},
		{"raised, limit reached by strength", 5e8, limit, []uint64{1e8}, 1e8},
		{"raised above the limit", limit + 1, limit, nil, 0},
		{"unchanged", 1e8, limit, nil, tier * 1e8},
		{"no limit", 1e8, 0, nil, tier * 1e8},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			rig.core.Login(tPW)
			wallet, tWallet := newTWallet(dcrBondAsset.ID)
			tWallet.bal = &asset.Balance{Available: 1e12}
			bonder := &tBondWallet{TXCWallet: tWallet}
			wallet.Wallet = bonder
			rig.core.wallets[dcrBondAsset.ID] = wallet
			bondAsset := *dcrBondAsset
			bondAsset.Amt = tt.serverAmt
			rig.dc.cfg.BondAssets = map[string]*msgjson.BondAsset{"dcr": &bondAsset}
			acct := rig.dc.acct
			acct.isAuthed, acct.bondAsset, acct.targetTier, acct.maxBondedAmt = true, dcrBondAsset.ID, tier, tt.limit
			for i, amt := range tt.bonded {
				acct.bonds = append(acct.bonds, &db.Bond{AssetID: dcrBondAsset.ID, CoinID: []byte{byte(i)}, Amount: amt,
					Strength: 1, LockTime: uint64(time.Now().Add(365 * 24 * time.Hour).Unix())})
			}
			for pass := byte(0); pass < 3; pass++ {
				tWallet.bondTxCoinID = []byte{1, pass}
				rig.ws.queueResponse(msgjson.PreValidateBondRoute, func(msg *msgjson.Message, f msgFunc) error {
					res := &msgjson.PreValidateBondResult{AccountID: acct.id[:], AssetID: dcrBondAsset.ID, Amount: bonder.amt}
					sign(tDexPriv, res)
					resp, _ := msgjson.NewResponse(msg.ID, res, nil)
					f(resp)
					return nil
				})
				rig.core.rotateBonds(rig.core.ctx)
			}
			if total, _ := rig.dc.bondTotal(dcrBondAsset.ID); total != tt.want {
				t.Fatalf("bonded %d, want %d (limit %d)", total, tt.want, tt.limit)
			}
		})
	}
}

// TestBondLimitAtServerAmount checks the limit set with no amount of the user's
// own: the server's bond amount neither turns it into none, nor makes it too low
// to renew the bonds there are.
func TestBondLimitAtServerAmount(t *testing.T) {
	const bond = 4e8
	tier1, tier2, allTiers, comps1 := uint64(1), uint64(2), uint64(math.MaxUint64), uint16(1)
	for _, tt := range []struct {
		name      string
		serverAmt uint64
		bonded    uint64
		form      BondOptionsForm
		want      uint64 // the limit, 0 for an error and no change
	}{
		{"overflows, penalty comps", 1 << 61, bond, BondOptionsForm{PenaltyComps: &comps1}, 0},
		{"tier wraps", bond, bond, BondOptionsForm{TargetTier: &allTiers, PenaltyComps: &comps1}, 0},
		{"lowered", 1e8, bond, BondOptionsForm{TargetTier: &tier1}, bond + 1e8},
		{"lowered, penalty comps", 1e8, bond, BondOptionsForm{PenaltyComps: &comps1}, maxBondedMult * 2 * 1e8},
		// The server can list a bond that is not the user's.
		{"more bonded than the limit", 1e8, 1000 * bond, BondOptionsForm{TargetTier: &tier2}, maxBondedMult * bond},
		{"more bonded in a new asset", 1e8, 1000 * bond, BondOptionsForm{BondAssetID: &dcrBondAsset.ID}, maxBondedMult * 1e8},
		{"unchanged", bond, bond, BondOptionsForm{TargetTier: &tier1}, maxBondedMult * bond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			wallet, tWallet := newTWallet(dcrBondAsset.ID)
			tWallet.bal = &asset.Balance{Available: 1e12}
			rig.core.wallets[dcrBondAsset.ID] = wallet
			bondAsset := *dcrBondAsset
			bondAsset.Amt = tt.serverAmt
			rig.dc.cfg.BondAssets = map[string]*msgjson.BondAsset{"dcr": &bondAsset}
			acct := rig.dc.acct
			acct.isAuthed, acct.bondAsset, acct.targetTier, acct.maxBondedAmt = true, dcrBondAsset.ID, 1, maxBondedMult*bond
			if tt.form.BondAssetID != nil {
				acct.bondAsset = tUTXOAssetB.ID
			}
			acct.bonds = []*db.Bond{{AssetID: dcrBondAsset.ID, Amount: tt.bonded, Strength: 1,
				LockTime: uint64(time.Now().Add(365 * 24 * time.Hour).Unix())}}
			tt.form.Host = acct.host
			err := rig.core.UpdateBondOptions(&tt.form)
			want := tt.want
			if want == 0 {
				want = maxBondedMult * bond
			}
			if (err != nil) != (tt.want == 0) || acct.maxBondedAmt != want {
				t.Fatalf("error %v, limit %d; want limit %d", err, acct.maxBondedAmt, want)
			}
		})
	}
}

// TestNoReputation checks that a message with no reputation, or a null entry,
// neither panics nor leaves the account locked, which would stop every refund.
func TestNoReputation(t *testing.T) {
	for name, handle := range map[string]func(*testRig) error{
		"tier change": func(rig *testRig) error {
			note := &msgjson.TierChangedNotification{Tier: 1}
			sign(tDexPriv, note)
			msg, _ := msgjson.NewNotification(msgjson.TierChangeRoute, note)
			handleTierChangeMsg(rig.core, rig.dc, msg)
			return nil
		},
		"bond confirmed": func(rig *testRig) error {
			// The new bond counts, or rotation would post another in its place.
			rig.dc.acct.rep.BondedTier = 2
			rig.dc.acct.pendingBonds = []*db.Bond{{AssetID: dcrBondAsset.ID, CoinID: []byte{1}, Strength: 1}}
			return rig.core.bondConfirmed(rig.dc, dcrBondAsset.ID, []byte{1}, new(msgjson.PostBondResult))
		},
		"login": func(rig *testRig) error {
			return refusedLogin(rig, new(msgjson.ConnectResult))
		},
		"login, null bond": func(rig *testRig) error {
			rep := rig.dc.acct.rep
			return refusedLogin(rig, &msgjson.ConnectResult{Reputation: &rep, ActiveBonds: []*msgjson.Bond{nil}})
		},
		"login, null match": func(rig *testRig) error {
			rep := rig.dc.acct.rep
			return refusedLogin(rig, &msgjson.ConnectResult{Reputation: &rep, ActiveMatches: []*msgjson.Match{nil}})
		},
		"login, null order status": func(rig *testRig) error {
			rep := rig.dc.acct.rep
			return refusedLogin(rig, &msgjson.ConnectResult{Reputation: &rep, ActiveOrderStatuses: []*msgjson.OrderStatus{nil}})
		},
		"order status": func(rig *testRig) error {
			queueNullEntry(rig, msgjson.OrderStatusRoute)
			rig.dc.syncOrderStatuses(nil)
			return nil
		},
		"match status": func(rig *testRig) error {
			queueNullEntry(rig, msgjson.MatchStatusRoute)
			rig.core.resolveMatchConflicts(rig.dc, nil)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			rig.core.Login(tPW)
			acct := rig.dc.acct
			acct.isAuthed, acct.rep.BondedTier = true, 3
			func() {
				defer func() {
					if v := recover(); v != nil {
						t.Errorf("panic: %v", v)
					}
				}()
				if err := handle(rig); err != nil {
					t.Error(err)
				}
			}()
			if !acct.authMtx.TryLock() {
				t.Fatal("the account is still locked")
			}
			defer acct.authMtx.Unlock()
			if acct.rep.BondedTier != 3 {
				t.Fatalf("bonded tier %d, want the known 3", acct.rep.BondedTier)
			}
		})
	}
}

// queueNullEntry answers the route's next request with a list of one null.
func queueNullEntry(rig *testRig, route string) {
	rig.ws.queueResponse(route, func(msg *msgjson.Message, f msgFunc) error {
		resp, _ := msgjson.NewResponse(msg.ID, []any{nil}, nil)
		f(resp)
		return nil
	})
}

// refusedLogin answers a login with the result and returns an error if core
// takes it.
func refusedLogin(rig *testRig, result *msgjson.ConnectResult) error {
	rig.ws.queueResponse(msgjson.ConnectRoute, func(msg *msgjson.Message, f msgFunc) error {
		connect := new(msgjson.Connect)
		msg.Unmarshal(connect)
		sign(tDexPriv, connect)
		result.Sig = connect.Sig
		resp, _ := msgjson.NewResponse(msg.ID, result, nil)
		f(resp)
		return nil
	})
	if err := rig.core.authDEX(rig.dc); err == nil {
		return errors.New("the login was accepted")
	}
	return nil
}

// TestRenewalOffNotAuthed checks that renewal can be turned off, but not set or
// its other options changed alone, with a server that has not accepted the login.
func TestRenewalOffNotAuthed(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	rig.core.wallets[dcrBondAsset.ID], _ = newTWallet(dcrBondAsset.ID)
	acct := rig.dc.acct
	acct.isAuthed, acct.bondAsset, acct.targetTier = false, dcrBondAsset.ID, 2
	rig.db.acct.TargetTier = 2
	rig.db.verifyUpdateAccountInfo = false
	var off, on, comps = uint64(0), uint64(1), uint16(1)
	for name, form := range map[string]*BondOptionsForm{"tier 1": {TargetTier: &on}, "no tier": {PenaltyComps: &comps}} {
		form.Host = acct.host
		if err := rig.core.UpdateBondOptions(form); err == nil || acct.targetTier != 2 || acct.penaltyComps != 0 {
			t.Fatalf("%s: error %v, target tier %d, penalty comps %d; want an error, 2 and 0", name, err, acct.targetTier, acct.penaltyComps)
		}
	}
	if err := rig.core.UpdateBondOptions(&BondOptionsForm{Host: acct.host, TargetTier: &off}); err != nil || acct.targetTier != 0 || rig.db.acct.TargetTier != 0 || !rig.db.verifyUpdateAccountInfo {
		t.Fatalf("off: error %v, target tier %d, saved %t; want 0 and saved", err, acct.targetTier, rig.db.verifyUpdateAccountInfo)
	}
}
