//go:build !harness && !botlive

package core

import (
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex/msgjson"
)

// tFeeRateReq is a fee_rate request the server has not answered yet.
type tFeeRateReq struct {
	assetID uint32
	answer  func(rate uint64)
}

// queueFeeRateRequests passes the next n fee_rate requests to the channel, for
// the test to answer.
func queueFeeRateRequests(rig *testRig, n int) <-chan *tFeeRateReq {
	reqs := make(chan *tFeeRateReq, n)
	for i := 0; i < n; i++ {
		rig.ws.queueResponse(msgjson.FeeRateRoute, func(msg *msgjson.Message, f msgFunc) error {
			req := &tFeeRateReq{answer: func(rate uint64) {
				resp, _ := msgjson.NewResponse(msg.ID, rate, nil)
				f(resp)
			}}
			msg.Unmarshal(&req.assetID)
			reqs <- req
			return nil
		})
	}
	return reqs
}

// TestBondOptionsFeeRateWait checks that UpdateBondOptions does not hold the
// account lock while a server has not answered its fee_rate request, and that
// it then goes by the account as it is after the answer.
func TestBondOptionsFeeRateWait(t *testing.T) {
	const wait = 10 * time.Second
	btcBondAsset := &msgjson.BondAsset{ID: tUTXOAssetB.ID, Amt: 3 * dcrBondAsset.Amt, Confs: 1}
	rates := map[uint32]uint64{dcrBondAsset.ID: 50, btcBondAsset.ID: 70}

	for _, tt := range []struct {
		name      string
		during    func(*dexAccount) // before the answer, under the account lock
		wantAsset *msgjson.BondAsset
		wantErr   bool
	}{
		{"no change", func(*dexAccount) {}, dcrBondAsset, false},
		{"bond asset changed", func(a *dexAccount) { a.bondAsset = btcBondAsset.ID }, btcBondAsset, false},
		{"no longer logged in", func(a *dexAccount) { a.isAuthed = false }, dcrBondAsset, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			rig.dc.cfg.BondAssets = map[string]*msgjson.BondAsset{"dcr": dcrBondAsset, "btc": btcBondAsset}
			tWallets := make(map[uint32]*TXCWallet)
			for assetID := range rates {
				rig.core.wallets[assetID], tWallets[assetID] = newTWallet(assetID)
				tWallets[assetID].bal = &asset.Balance{Available: 1e12}
			}
			acct := rig.dc.acct
			acct.isAuthed, acct.bondAsset = true, dcrBondAsset.ID

			reqs := queueFeeRateRequests(rig, len(rates))
			tier, comps := uint64(1), uint16(1)
			done := make(chan error, 1)
			go func() {
				done <- rig.core.UpdateBondOptions(&BondOptionsForm{Host: acct.host, TargetTier: &tier, PenaltyComps: &comps})
			}()

			var err error
			during := tt.during
			for waiting := true; waiting; {
				select {
				case req := <-reqs:
					locked := make(chan struct{})
					go func(change func(*dexAccount)) {
						acct.authMtx.Lock()
						defer acct.authMtx.Unlock()
						if acct.targetTier != 0 || acct.penaltyComps != 0 {
							t.Errorf("target tier %d, penalty comps %d while waiting for the rate, want 0 and 0", acct.targetTier, acct.penaltyComps)
						}
						change(acct)
						close(locked)
					}(during)
					select {
					case <-locked:
					case <-time.After(wait):
						t.Fatal("the account is locked while the server has not answered fee_rate")
					}
					during = func(*dexAccount) {} // only once
					req.answer(rates[req.assetID])
				case err = <-done:
					waiting = false
				case <-time.After(wait):
					t.Fatal("no fee_rate request and no return")
				}
			}

			var wantTier, wantReserves uint64
			if !tt.wantErr {
				wantTier = tier
				wantReserves = 2*tt.wantAsset.Amt + tWallets[tt.wantAsset.ID].BondsFeeBuffer(rates[tt.wantAsset.ID])
			}
			reserves := tWallets[tt.wantAsset.ID].reserves.Load()
			if (err != nil) != tt.wantErr || acct.targetTier != wantTier || reserves != wantReserves {
				t.Fatalf("error %v, target tier %d, reserves %d; want error %t, %d and %d",
					err, acct.targetTier, reserves, tt.wantErr, wantTier, wantReserves)
			}
		})
	}
}

// TestBondOptionsInOrder checks that turning renewal off while an earlier call
// waits for a server's fee rate is not undone by that call.
func TestBondOptionsInOrder(t *testing.T) {
	const wait = 10 * time.Second
	rig := newTestRig()
	defer rig.shutdown()
	wallet, tWallet := newTWallet(dcrBondAsset.ID)
	tWallet.bal = &asset.Balance{Available: 1e12}
	rig.core.wallets[dcrBondAsset.ID] = wallet
	acct := rig.dc.acct
	acct.isAuthed, acct.bondAsset, acct.targetTier = true, dcrBondAsset.ID, 1

	reqs := queueFeeRateRequests(rig, 1)
	update := func(tier uint64) <-chan error {
		done := make(chan error, 1)
		go func() { done <- rig.core.UpdateBondOptions(&BondOptionsForm{Host: acct.host, TargetTier: &tier}) }()
		return done
	}
	result := func(done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("UpdateBondOptions error: %v", err)
			}
		case <-time.After(wait):
			t.Fatal("UpdateBondOptions did not return")
		}
	}

	raise := update(3)
	var req *tFeeRateReq
	select {
	case req = <-reqs:
	case <-time.After(wait):
		t.Fatal("no fee_rate request")
	}
	off := update(0)
	time.Sleep(200 * time.Millisecond) // for the second call to be applied, if it does not wait
	req.answer(50)
	result(raise)
	result(off)
	if _, tier, _ := rig.dc.bondOpts(); tier != 0 {
		t.Fatalf("target tier %d after renewal was turned off, want 0", tier)
	}
}

// TestBondOptionsNoFeeRate checks that a change that needs no fee rate asks no
// server for one, and that turning renewal off still reserves for another
// account that bonds in the asset, with a fee buffer at the rate of a synced
// book if there is one.
func TestBondOptionsNoFeeRate(t *testing.T) {
	const bookRate = 60
	off, tier, tooHigh := uint64(0), uint64(1), uint64(1e6)
	otherReserves := 2 * dcrBondAsset.Amt // the other account's bond and the next
	for _, tt := range []struct {
		name         string
		form         BondOptionsForm
		addOtherDC   bool // another account that renews bonds in the asset
		bookRate     uint64
		wantReserves uint64
		wantErr      bool
	}{
		{"off", BondOptionsForm{TargetTier: &off}, false, 0, 0, false},
		{"off, another account", BondOptionsForm{TargetTier: &off}, true, 0, otherReserves, false},
		{"off, another account, synced book", BondOptionsForm{TargetTier: &off}, true, bookRate,
			otherReserves + (*TXCWallet)(nil).BondsFeeBuffer(bookRate), false},
		{"same tier and asset", BondOptionsForm{TargetTier: &tier, BondAssetID: &dcrBondAsset.ID}, true, 0, 0, false},
		{"refused", BondOptionsForm{TargetTier: &tooHigh, MaxBondedAmt: &tier}, true, 0, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			wallet, tWallet := newTWallet(dcrBondAsset.ID)
			rig.core.wallets[dcrBondAsset.ID] = wallet
			acct := rig.dc.acct
			acct.isAuthed, acct.bondAsset, acct.targetTier = true, dcrBondAsset.ID, tier
			rig.ws.queueResponse(msgjson.FeeRateRoute, func(*msgjson.Message, msgFunc) error {
				t.Error("fee_rate requested")
				return tErr
			})
			if tt.addOtherDC {
				dc, _, otherAcct := testDexConnection(rig.core.ctx, rig.crypter.(*tCrypter))
				otherAcct.host, otherAcct.bondAsset, otherAcct.targetTier = "someotherhost.com", dcrBondAsset.ID, tier
				rig.core.conns[otherAcct.host] = dc
			}
			if tt.bookRate > 0 {
				book := newBookie(rig.dc, tUTXOAssetA.ID, tUTXOAssetB.ID, nil, tLogger)
				book.logEpochReport(&msgjson.EpochReportNote{BaseFeeRate: tt.bookRate})
				rig.dc.books[tDcrBtcMktName] = book
			}
			tt.form.Host = acct.host
			err := rig.core.UpdateBondOptions(&tt.form)
			if reserves := tWallet.reserves.Load(); (err != nil) != tt.wantErr || reserves != tt.wantReserves {
				t.Fatalf("error %v, reserves %d; want error %t and %d", err, reserves, tt.wantErr, tt.wantReserves)
			}
		})
	}
}
