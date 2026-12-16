//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/server/account"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// tTickWallet runs tick in the middle of the first bond it makes, as a bond
// rotation that comes while PostBond waits for the wallet.
type tTickWallet struct {
	*TXCWallet
	tick func()
}

func (w *tTickWallet) MakeBondTx(ver uint16, amt, feeRate uint64, lockTime time.Time, privKey *secp256k1.PrivateKey, acctID []byte) (*asset.Bond, func(), error) {
	if tick := w.tick; tick != nil {
		w.tick = nil
		tick()
	}
	return w.TXCWallet.MakeBondTx(ver, amt, feeRate, lockTime, privKey, acctID)
}

// TestViewOnlyFirstBond checks the first bond on a kept view-only connection:
// one that fails leaves no target tier for bond rotation to post later, one
// that rotation interrupts is posted once, and one that is posted saves and
// sets the tier options asked for.
func TestViewOnlyFirstBond(t *testing.T) {
	// newRig is logged in, with a view-only connection and a funded wallet. Its
	// server knows no account for the client's keys.
	newRig := func(t *testing.T) (*testRig, *tTickWallet, func(...func(*PostBondForm)) error) {
		rig := newTestRig()
		t.Cleanup(rig.shutdown)
		rig.core.Login(tPW)
		rig.db.acct = &db.AccountInfo{Host: tDexHost, DEXPubKey: rig.acct.dexPubKey}
		rig.dc.acct = newDEXAccount(rig.db.acct, true)
		xcWallet, tWallet := newTWallet(tUTXOAssetA.ID)
		tWallet.bal = &asset.Balance{Available: 4e9}
		tWallet.setConfs(tWallet.bondTxCoinID, 0, nil)
		tickWallet := &tTickWallet{TXCWallet: tWallet}
		xcWallet.Wallet = tickWallet
		rig.core.wallets[tUTXOAssetA.ID] = xcWallet
		return rig, tickWallet, func(opts ...func(*PostBondForm)) error {
			rig.queueConnect(msgjson.NewError(msgjson.AccountNotFoundError, "not found"), nil, nil)
			form := &PostBondForm{
				Addr:    tDexHost,
				AppPass: tPW,
				Asset:   &dcrBondAsset.ID,
				Bond:    dcrBondAsset.Amt,
			}
			for _, opt := range opts {
				opt(form)
			}
			_, err := rig.core.PostBond(form)
			return err
		}
	}
	rotate := func(rig *testRig) {
		ctx, cancel := context.WithTimeout(rig.core.ctx, time.Second)
		defer cancel()
		rig.core.rotateBonds(ctx)
	}
	wantOpts := func(t *testing.T, rig *testRig, wantTier, wantMax uint64) {
		t.Helper()
		assetID, tier, maxBonded := rig.dc.bondOpts()
		if tier != wantTier || maxBonded != wantMax {
			t.Fatalf("target tier %d, max bonded %d; want %d and %d", tier, maxBonded, wantTier, wantMax)
		}
		if wantTier > 0 && assetID != dcrBondAsset.ID {
			t.Fatalf("bond asset %d, want %d", assetID, dcrBondAsset.ID)
		}
	}
	tErr := errors.New("test error")

	for _, tt := range []struct {
		name        string
		fail, clear func(*testRig, *tTickWallet)
	}{
		{
			name:  "wallet cannot fund the bond",
			fail:  func(_ *testRig, w *tTickWallet) { w.makeBondTxErr = tErr },
			clear: func(_ *testRig, w *tTickWallet) { w.makeBondTxErr = nil },
		}, {
			name:  "server refuses the bond", // no prevalidate response queued
			fail:  func(*testRig, *tTickWallet) {},
			clear: func(*testRig, *tTickWallet) {},
		}, {
			name: "account not saved",
			fail: func(rig *testRig, _ *tTickWallet) {
				rig.queuePrevalidateBond()
				rig.db.updateAccountInfoErr = tErr
			},
			clear: func(rig *testRig, _ *tTickWallet) { rig.db.updateAccountInfoErr = nil },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig, wallet, postBond := newRig(t)
			tt.fail(rig, wallet)
			if err := postBond(); err == nil {
				t.Fatal("no error from PostBond")
			}
			tt.clear(rig, wallet)

			rig.queuePrevalidateBond()
			rotate(rig)
			if n := len(rig.dc.acct.pendingBonds); n != 0 {
				t.Fatalf("bond rotation posted %d bonds after a failed first bond", n)
			}
			wantOpts(t, rig, 0, 0)

			// The user's own retry posts it; the prevalidate response is still queued.
			if err := postBond(); err != nil {
				t.Fatalf("PostBond retry: %v", err)
			}
			if n := len(rig.dc.acct.pendingBonds); n != 1 || rig.dc.acct.isViewOnly() {
				t.Fatalf("%d pending bonds, view-only %v after the retry; want 1 and false", n, rig.dc.acct.isViewOnly())
			}
		})
	}

	t.Run("rotation during the post", func(t *testing.T) {
		rig, wallet, postBond := newRig(t)
		wallet.tick = func() { rotate(rig) }
		rig.queuePrevalidateBond()
		rig.queuePrevalidateBond() // for a second bond, if rotation posts one
		if err := postBond(); err != nil {
			t.Fatal(err)
		}
		if n := len(rig.dc.acct.pendingBonds); n != 1 {
			t.Fatalf("%d bonds posted, want 1", n)
		}
		wantOpts(t, rig, 1, maxBondedMult*dcrBondAsset.Amt)
		if ai := rig.db.acct; ai.TargetTier != 1 || ai.MaxBondedAmt != maxBondedMult*dcrBondAsset.Amt || ai.BondAsset != dcrBondAsset.ID {
			t.Fatalf("saved target tier %d, max bonded %d, bond asset %d", ai.TargetTier, ai.MaxBondedAmt, ai.BondAsset)
		}
		// The pending bond covers the target tier.
		rotate(rig)
		if n := len(rig.dc.acct.pendingBonds); n != 1 {
			t.Fatalf("%d bonds after a rotation, want 1", n)
		}
	})

	// The connection holds other options before the post, in another coin.
	for _, tt := range []struct {
		name              string
		opt               func(*PostBondForm)
		wantTier, wantMax uint64
	}{
		{"renewal declined", func(f *PostBondForm) { f.MaintainTier = new(bool) }, 0, 0},
		{"own maximum", func(f *PostBondForm) { maxBonded := 3 * f.Bond; f.MaxBondedAmt = &maxBonded }, 1, 3 * dcrBondAsset.Amt},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig, _, postBond := newRig(t)
			acct := rig.dc.acct
			acct.bondAsset, acct.targetTier, acct.maxBondedAmt = tUTXOAssetB.ID, 2, 9*dcrBondAsset.Amt
			rig.queuePrevalidateBond()
			if err := postBond(tt.opt); err != nil {
				t.Fatal(err)
			}
			wantOpts(t, rig, tt.wantTier, tt.wantMax)
			if ai := rig.db.acct; acct.bondAsset != dcrBondAsset.ID || ai.BondAsset != dcrBondAsset.ID || ai.TargetTier != tt.wantTier || ai.MaxBondedAmt != tt.wantMax {
				t.Fatalf("bond asset %d; saved asset %d, target tier %d, max bonded %d; want %d, %d and %d", acct.bondAsset,
					ai.BondAsset, ai.TargetTier, ai.MaxBondedAmt, dcrBondAsset.ID, tt.wantTier, tt.wantMax)
			}
		})
	}
}

// TestViewOnlyBondOptions checks that a view-only connection takes no bond
// options: a target tier on it would have bond rotation post a first bond, also
// when discovery authorized the account but could not save it.
func TestViewOnlyBondOptions(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	acct := rig.dc.acct
	acct.viewOnly, acct.isAuthed = true, true
	wallet, tWallet := newTWallet(tUTXOAssetA.ID)
	tWallet.bal = &asset.Balance{Available: 4e9}
	rig.core.wallets[tUTXOAssetA.ID] = wallet
	tier := uint64(1)
	form := &BondOptionsForm{Host: tDexHost, TargetTier: &tier, BondAssetID: &dcrBondAsset.ID}
	if err := rig.core.UpdateBondOptions(form); err == nil || acct.targetTier != 0 {
		t.Fatalf("view-only: error %v, target tier %d", err, acct.targetTier)
	}
	acct.viewOnly = false
	if err := rig.core.UpdateBondOptions(form); err != nil || acct.targetTier != 1 {
		t.Fatalf("account: error %v, target tier %d", err, acct.targetTier)
	}
}

// TestExchangeInfoViewOnly checks that a view-only connection reads as one
// with and without the server's config.
func TestExchangeInfoViewOnly(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	cfg := rig.dc.cfg
	for _, viewOnly := range []bool{true, false} {
		rig.dc.acct.viewOnly = viewOnly
		for name, c := range map[string]*msgjson.ConfigResult{"config": cfg, "no config": nil} {
			rig.dc.cfg = c
			if got := rig.core.exchangeInfo(rig.dc).ViewOnly; got != viewOnly {
				t.Errorf("%s: ViewOnly %v, want %v", name, got, viewOnly)
			}
		}
	}
}

// TestLiveBonds checks that a posted bond is listed as pending until it is
// confirmed, then as live with its amount and lock time, then as expired, and
// that the list is a copy.
func TestLiveBonds(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	rig.core.Login(tPW)
	acct := rig.dc.acct
	acct.isAuthed = true
	wallet, tWallet := newTWallet(tUTXOAssetA.ID)
	tWallet.bal = &asset.Balance{Available: 4e9}
	tWallet.setConfs(tWallet.bondTxCoinID, 0, nil)
	rig.core.wallets[tUTXOAssetA.ID] = wallet
	rig.queuePrevalidateBond()
	if _, err := rig.core.PostBond(&PostBondForm{
		Addr:    tDexHost,
		AppPass: tPW,
		Asset:   &dcrBondAsset.ID,
		Bond:    dcrBondAsset.Amt,
	}); err != nil {
		t.Fatal(err)
	}
	// check returns the live bonds of the exchange a consumer reads.
	check := func(stage string, pending, live, expired int) []*db.Bond {
		t.Helper()
		auth := rig.core.exchangeInfo(rig.dc).Auth
		if len(auth.PendingBonds) != pending || len(auth.LiveBonds) != live || len(auth.ExpiredBonds) != expired {
			t.Fatalf("%s: %d pending, %d live, %d expired bonds; want %d, %d, %d", stage,
				len(auth.PendingBonds), len(auth.LiveBonds), len(auth.ExpiredBonds), pending, live, expired)
		}
		return auth.LiveBonds
	}
	check("posted", 1, 0, 0)

	if err := rig.core.bondConfirmed(rig.dc, dcrBondAsset.ID, tWallet.bondTxCoinID, &msgjson.PostBondResult{
		Reputation: &account.Reputation{BondedTier: 1},
	}); err != nil {
		t.Fatal(err)
	}
	live := check("confirmed", 0, 1, 0)
	minLockTime := uint64(time.Now().Add(MinBondLifetime(rig.core.net, int64(rig.dc.cfg.BondExpiry)) - time.Minute).Unix())
	if live[0] == nil {
		t.Fatal("nil live bond")
	}
	if b := live[0]; !bytes.Equal(b.CoinID, tWallet.bondTxCoinID) || b.Amount != dcrBondAsset.Amt || b.LockTime < minLockTime {
		t.Fatalf("live bond %x of %d locked until %d, want %x of %d, locked until at least %d",
			b.CoinID, b.Amount, b.LockTime, tWallet.bondTxCoinID, dcrBondAsset.Amt, minLockTime)
	}
	live[0] = nil
	if acct.bonds[0] == nil {
		t.Fatal("LiveBonds shares the account's slice")
	}

	acct.bonds[0].LockTime = uint64(time.Now().Unix()) + rig.dc.cfg.BondExpiry - 1
	check("expired", 0, 0, 1)
}
