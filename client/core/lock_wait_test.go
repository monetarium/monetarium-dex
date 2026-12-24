//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
)

const tLockWait = 10 * time.Second

// returnsInTime fails the test if f, which may wait for a lock for good, has
// not returned within tLockWait.
func returnsInTime(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(tLockWait):
		t.Fatalf("%s did not return", what)
	}
}

// tHookedWallet calls the hooks it is given in Connect and Unlock.
type tHookedWallet struct {
	*TXCWallet
	onConnect, onUnlock func()
}

func (w *tHookedWallet) Connect(ctx context.Context) (*sync.WaitGroup, error) {
	if w.onConnect != nil {
		w.onConnect()
	}
	return w.TXCWallet.Connect(ctx)
}

func (w *tHookedWallet) Unlock(pw []byte) error {
	if w.onUnlock != nil {
		w.onUnlock()
	}
	return w.TXCWallet.Unlock(pw)
}

// disconnectedWallet gives the asset a wallet that is synced once connected.
func disconnectedWallet(rig *testRig, assetID uint32, onConnect func()) (*xcWallet, *TXCWallet) {
	wallet, tWallet := newTWallet(assetID)
	wallet.hookedUp = false
	wallet.balance = &WalletBalance{Balance: new(db.Balance)} // as loadWallet sets it
	tWallet.bal = new(asset.Balance)
	wallet.connector = dex.NewConnectionMaster(&tHookedWallet{TXCWallet: tWallet, onConnect: onConnect})
	rig.core.wallets[assetID] = wallet
	return wallet, tWallet
}

// TestSetWalletPasswordConnects checks that the password of a wallet that is
// not connected can be set, and what happens when the wallet is disabled,
// removed or replaced while it connects.
func TestSetWalletPasswordConnects(t *testing.T) {
	const assetID = 0 // tUTXOAssetB
	oldPW, newPW := []byte{0x01}, []byte("def")
	for _, tt := range []struct {
		name          string
		onConnect     func(*Core, *xcWallet)
		wantErrCode   int // -1 for no error
		wantConnected bool
		wantPW        []byte
		wantOtherPW   []byte
	}{
		{"no change", func(*Core, *xcWallet) {}, -1, true, newPW, oldPW},
		{"disabled", func(c *Core, _ *xcWallet) {
			w, _ := c.wallet(assetID)
			w.setDisabled(true)
		}, connectionErr, false, oldPW, oldPW},
		{"removed", func(c *Core, _ *xcWallet) { c.removeWallet(assetID) }, missingWalletErr, false, oldPW, oldPW},
		{"replaced", func(c *Core, other *xcWallet) { c.updateWallet(assetID, other) }, -1, false, oldPW, newPW},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			other, _ := newTWallet(assetID)
			wallet, _ := disconnectedWallet(rig, assetID, func() { tt.onConnect(rig.core, other) })
			defer wallet.Disconnect()

			var err error
			returnsInTime(t, "SetWalletPassword", func() { err = rig.core.SetWalletPassword(tPW, assetID, newPW) })
			if (tt.wantErrCode == -1 && err != nil) || (tt.wantErrCode != -1 && !errorHasCode(err, tt.wantErrCode)) {
				t.Fatalf("error %v, want code %d (-1 for none)", err, tt.wantErrCode)
			}
			if wallet.connected() != tt.wantConnected || !bytes.Equal(wallet.encPW(), tt.wantPW) || !bytes.Equal(other.encPW(), tt.wantOtherPW) {
				t.Fatalf("connected %t, password %q, the other wallet's %q; want %t, %q and %q",
					wallet.connected(), wallet.encPW(), other.encPW(), tt.wantConnected, tt.wantPW, tt.wantOtherPW)
			}
		})
	}
}

// TestSetWalletPasswordOneAtATime checks that two password changes at once do
// not try their passwords on the wallet at the same time.
func TestSetWalletPasswordOneAtATime(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	wallet, tWallet := disconnectedWallet(rig, tUTXOAssetB.ID, nil)
	defer wallet.Disconnect()
	var unlocking atomic.Int32
	wallet.Wallet = &tHookedWallet{TXCWallet: tWallet, onUnlock: func() {
		if unlocking.Add(1) > 1 {
			t.Error("two password changes at the same time")
		}
		time.Sleep(50 * time.Millisecond)
		unlocking.Add(-1)
	}}
	returnsInTime(t, "SetWalletPassword", func() {
		var wg sync.WaitGroup
		for _, pw := range []string{"abc", "def"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := rig.core.SetWalletPassword(tPW, tUTXOAssetB.ID, []byte(pw)); err != nil {
					t.Errorf("SetWalletPassword error: %v", err)
				}
			}()
		}
		wg.Wait()
	})
}

// tLockWaitTrade adds a DCR sell order with n matches whose swaps are broadcast.
// The rig must have a DCR wallet.
func tLockWaitTrade(rig *testRig, side order.MatchSide, status order.MatchStatus, n int) (*trackedTrade, []*matchTracker) {
	btcWallet, _ := newTWallet(tUTXOAssetB.ID)
	rig.core.wallets[tUTXOAssetB.ID] = btcWallet
	walletSet, _, _, _ := rig.core.walletSet(rig.dc, tUTXOAssetA.ID, tUTXOAssetB.ID, true)
	lo, dbOrder, preImg, _ := makeLimitOrder(rig.dc, true, uint64(n)*dcrBtcLotSize, dcrBtcRateStep)
	dbOrder.MetaData.Status = order.OrderStatusExecuted
	tracker := newTrackedTrade(dbOrder, preImg, rig.dc, rig.core.lockTimeTaker, rig.core.lockTimeMaker,
		rig.db, rig.queue, walletSet, nil, rig.core.notify, rig.core.formatDetails)
	tracker.redeemFeeSuggestion.stamp = time.Now() // no fee_rate request for the redeem
	rig.dc.trades[tracker.ID()] = tracker

	matches := make([]*matchTracker, n)
	for i := range matches {
		now := uint64(time.Now().UnixMilli())
		m := &matchTracker{
			prefix: lo.Prefix(),
			trade:  lo.Trade(),
			MetaMatch: db.MetaMatch{
				MetaData: &db.MatchMetaData{
					Proof: db.MatchProof{
						ContractData: encode.RandomBytes(36),
						MakerSwap:    encode.RandomBytes(36),
						SecretHash:   encode.RandomBytes(32),
						Auth:         db.MatchAuth{MatchStamp: now, AuditStamp: now, InitSig: []byte{1}},
					},
				},
				UserMatch: &order.UserMatch{
					MatchID:  ordertest.RandomMatchID(),
					Side:     side,
					Address:  ordertest.RandomAddress(),
					Status:   status,
					Quantity: dcrBtcLotSize,
					Rate:     dcrBtcRateStep,
				},
			},
		}
		if side == order.Taker {
			m.MetaData.Proof.TakerSwap = encode.RandomBytes(36)
		}
		tracker.matches[m.MatchID] = m
		matches[i] = m
	}
	return tracker, matches
}

// TestResumeTradeConnects checks that a trade is resumed when a wallet is
// connected only then: the trade is locked while the wallet connects, and not
// while the wallet's bond reserves wait for a server's fee rate.
func TestResumeTradeConnects(t *testing.T) {
	const oldAddr = "old"
	for _, tt := range []struct {
		name          string
		replaced      bool // while it connects
		wantConnected bool
		wantAddr      string
	}{
		{"same wallet", false, true, ""}, // DepositAddress gives ""
		{"replaced", true, false, oldAddr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			rig.dc.cfg.BondAssets = map[string]*msgjson.BondAsset{"dcr": dcrBondAsset}
			rig.dc.acct.bondAsset, rig.dc.acct.targetTier = dcrBondAsset.ID, 1
			rig.db.wallet.Address = oldAddr

			var tracker *trackedTrade
			wallet, tWallet := disconnectedWallet(rig, tUTXOAssetA.ID, func() {
				if tracker.mtx.TryLock() {
					tracker.mtx.Unlock()
					t.Error("the trade is not locked while its wallet connects")
				}
				if tt.replaced {
					other, _ := newTWallet(tUTXOAssetA.ID)
					rig.core.updateWallet(tUTXOAssetA.ID, other)
				}
			})
			defer wallet.Disconnect()
			wallet.address, tWallet.ownsAddress = oldAddr, false
			tracker, _ = tLockWaitTrade(rig, order.Maker, order.MakerSwapCast, 1)
			tracker.readyToTick = false

			reqs := queueFeeRateRequests(rig, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				rig.core.resumeTrades(rig.crypter)
			}()
			if !tt.replaced {
				select {
				case req := <-reqs:
					returnsInTime(t, "locking the trade", func() {
						tracker.mtx.Lock()
						defer tracker.mtx.Unlock()
						if !tracker.readyToTick {
							t.Error("the trade is not resumed while the server has not answered fee_rate")
						}
					})
					req.answer(50)
				case <-time.After(tLockWait):
					t.Fatal("no fee_rate request")
				}
			}
			returnsInTime(t, "resumeTrades", func() { <-done })
			if !tracker.readyToTick || wallet.connected() != tt.wantConnected || rig.db.wallet.Address != tt.wantAddr {
				t.Fatalf("ready to tick %t, wallet connected %t, stored address %q; want true, %t and %q",
					tracker.readyToTick, wallet.connected(), rig.db.wallet.Address, tt.wantConnected, tt.wantAddr)
			}
		})
	}
}

// TestResumeTradeConnectsQuote checks that a buy order is resumed when its quote
// wallet, which it sells from, is connected only then.
func TestResumeTradeConnectsQuote(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	base, _ := newTWallet(tUTXOAssetA.ID)
	rig.core.wallets[tUTXOAssetA.ID] = base
	quote, _ := disconnectedWallet(rig, tUTXOAssetB.ID, nil)
	defer quote.Disconnect()
	walletSet, _, _, _ := rig.core.walletSet(rig.dc, tUTXOAssetA.ID, tUTXOAssetB.ID, false)
	_, dbOrder, preImg, _ := makeLimitOrder(rig.dc, false, dcrBtcLotSize, dcrBtcRateStep)
	dbOrder.MetaData.Status = order.OrderStatusExecuted
	tracker := newTrackedTrade(dbOrder, preImg, rig.dc, rig.core.lockTimeTaker, rig.core.lockTimeMaker,
		rig.db, rig.queue, walletSet, nil, rig.core.notify, rig.core.formatDetails)
	rig.dc.trades[tracker.ID()] = tracker
	tracker.readyToTick = false

	returnsInTime(t, "resumeTrades", func() { rig.core.resumeTrades(rig.crypter) })
	if !tracker.readyToTick || !quote.connected() {
		t.Fatalf("ready to tick %t, quote wallet connected %t; want both", tracker.readyToTick, quote.connected())
	}
}

// registerLockWaitToken registers a token of tUTXOAssetA, once for repeated runs.
var registerLockWaitToken = sync.OnceValue(func() uint32 {
	const tokenID = 4242001
	asset.RegisterToken(tokenID, &dex.Token{ParentID: tUTXOAssetA.ID, Name: "lock wait token"}, &asset.WalletDefinition{}, nil)
	return tokenID
})

// TestResumeTradeConnectsParent checks that a token's parent wallet is
// connected before the token's.
func TestResumeTradeConnectsParent(t *testing.T) {
	tokenID := registerLockWaitToken()
	rig := newTestRig()
	defer rig.shutdown()
	parent, _ := disconnectedWallet(rig, tUTXOAssetA.ID, nil)
	defer parent.Disconnect()
	tracker, _ := tLockWaitTrade(rig, order.Maker, order.MakerSwapCast, 1)
	token, _ := disconnectedWallet(rig, tokenID, func() {
		if !parent.connected() {
			t.Error("the token wallet connects before its parent")
		}
	})
	defer token.Disconnect()
	token.parent = parent
	tracker.wallets.baseWallet, tracker.wallets.fromWallet = token, token
	tracker.readyToTick = false

	returnsInTime(t, "resumeTrades", func() { rig.core.resumeTrades(rig.crypter) })
	if !tracker.readyToTick || !parent.connected() || !token.connected() {
		t.Fatalf("ready to tick %t, parent connected %t, token connected %t; want all",
			tracker.readyToTick, parent.connected(), token.connected())
	}
}

// refundNotes counts the refund notifications and tells whether a balance
// update of the DCR wallet follows the last one.
func refundNotes(feed *NoteFeed) (refunded, failed int, balanceAfter bool) {
	for {
		select {
		case n := <-feed.C:
			switch {
			case n.Topic() == TopicMatchesRefunded:
				refunded++
				balanceAfter = false
			case n.Topic() == TopicRefundFailure:
				failed++
				balanceAfter = false
			case n.Type() == NoteTypeBalance && n.(*BalanceNote).AssetID == tUTXOAssetA.ID:
				balanceAfter = true
			}
		default:
			return
		}
	}
}

// TestRefundFeeRateWait checks refunds whose fee rate only a server can tell:
// the trade is neither locked nor kept from ticking while the server has not
// answered, and each match is then refunded once, unless it was redeemed
// meanwhile or the wallet no longer reports the swap's lock time as expired.
func TestRefundFeeRateWait(t *testing.T) {
	for _, tt := range []struct {
		name      string
		rate      uint64
		redeemed  int  // matches redeemed while waiting, of two
		notReady  bool // the wallet, after waiting
		refundErr error
	}{
		{"rate", 50, 0, false, nil},
		{"the server has no rate", 0, 0, false, nil},
		{"one redeemed", 50, 1, false, nil},
		{"both redeemed", 50, 2, false, nil},
		{"wallet not ready", 50, 0, true, nil},
		{"refund error", 50, 0, false, tErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			wallet, tWallet := newTWallet(tUTXOAssetA.ID)
			rig.core.wallets[tUTXOAssetA.ID] = wallet
			tracker, matches := tLockWaitTrade(rig, order.Taker, order.TakerSwapCast, 2)
			tWallet.contractExpired = true
			tWallet.refundCoin, tWallet.refundErr = encode.RandomBytes(36), tt.refundErr
			tWallet.refundFeeSuggestion = 1 // not asked yet
			feed := rig.core.NotificationFeed()
			defer feed.ReturnFeed()

			tick := func() {
				t.Helper()
				returnsInTime(t, "tick", func() {
					if _, err := rig.core.tick(tracker); err != nil {
						t.Errorf("tick error: %v", err)
					}
				})
			}
			reqs := queueFeeRateRequests(rig, 3)
			tick()
			var req *tFeeRateReq
			select {
			case req = <-reqs:
			case <-time.After(tLockWait):
				t.Fatal("no fee_rate request")
			}
			tick() // leaves the refunds to the first

			// Hold the tick lock as a tick does between its checks and its actions.
			tracker.tickLock.Lock()
			returnsInTime(t, "locking the trade", func() {
				tracker.mtx.Lock()
				defer tracker.mtx.Unlock()
				for _, m := range matches[:tt.redeemed] {
					m.Status = order.MakerRedeemed
				}
				tWallet.contractExpired = !tt.notReady
			})
			req.answer(tt.rate)
			time.Sleep(100 * time.Millisecond) // for a refund that does not wait for the tick
			if tWallet.refundFeeSuggestion != 1 {
				t.Error("refunded during a tick")
			}
			tracker.tickLock.Unlock()
			returnsInTime(t, "the refund", rig.core.wg.Wait)

			if len(reqs) != 0 {
				t.Errorf("%d more fee_rate requests", len(reqs))
			}
			for i, m := range matches {
				want := i >= tt.redeemed && !tt.notReady && tt.refundErr == nil
				if refunded := len(m.MetaData.Proof.RefundCoin) != 0; refunded != want || m.awaitingRefundRate {
					t.Errorf("match %d: refunded %t, still waiting %t; want %t and false", i, refunded, m.awaitingRefundRate, want)
				}
			}
			wantRate, wantRefunded, wantFailed := tt.rate, 1, 0
			switch {
			case tt.redeemed == len(matches), tt.notReady:
				wantRate, wantRefunded = 1, 0
			case tt.refundErr != nil:
				wantRefunded, wantFailed = 0, 1
			}
			if tWallet.refundFeeSuggestion != wantRate {
				t.Errorf("refund at rate %d, want %d", tWallet.refundFeeSuggestion, wantRate)
			}
			refunded, failed, balanceAfter := refundNotes(feed)
			if refunded != wantRefunded || failed != wantFailed || !balanceAfter {
				t.Errorf("%d refund and %d failure notes, balance updated after %t; want %d, %d and true",
					refunded, failed, balanceAfter, wantRefunded, wantFailed)
			}
		})
	}
}

// TestRefundFeeRateSources checks that a refund goes out in the same tick at the
// server's maximum rate for an account asset, else the wallet's rate, else a
// synced book's, with no request to a server.
func TestRefundFeeRateSources(t *testing.T) {
	const walletRate, bookRate = 33, 44
	for _, tt := range []struct {
		name             string
		account          bool
		maxRate          uint64
		walletRate, want uint64
	}{
		{"account asset", true, tMaxFeeRate, walletRate, tMaxFeeRate},
		{"account asset, no maximum", true, 0, walletRate, walletRate},
		{"wallet", false, tMaxFeeRate, walletRate, walletRate},
		{"book", false, tMaxFeeRate, 0, bookRate},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			wallet, tWallet := newTWallet(tUTXOAssetA.ID)
			rig.core.wallets[tUTXOAssetA.ID] = wallet
			feeRater := &TFeeRater{tWallet, tt.walletRate}
			wallet.Wallet = feeRater
			if tt.account {
				wallet.Wallet = struct {
					*TAccountLocker
					asset.FeeRater
				}{&TAccountLocker{TXCWallet: tWallet}, feeRater}
			}
			book := newBookie(rig.dc, tUTXOAssetA.ID, tUTXOAssetB.ID, nil, tLogger)
			book.logEpochReport(&msgjson.EpochReportNote{BaseFeeRate: bookRate})
			rig.dc.books[tDcrBtcMktName] = book
			tracker, matches := tLockWaitTrade(rig, order.Maker, order.MakerSwapCast, 2)
			tracker.metaData.MaxFeeRate = tt.maxRate
			tWallet.contractExpired = true
			tWallet.refundCoin = encode.RandomBytes(36)
			reqs := queueFeeRateRequests(rig, 1)

			if _, err := rig.core.tick(tracker); err != nil {
				t.Fatalf("tick error: %v", err)
			}
			for i, m := range matches {
				if len(m.MetaData.Proof.RefundCoin) == 0 {
					t.Errorf("match %d not refunded in the tick", i)
				}
			}
			if tWallet.refundFeeSuggestion != tt.want || len(reqs) != 0 {
				t.Errorf("refund at rate %d with %d fee_rate requests, want %d and 0", tWallet.refundFeeSuggestion, len(reqs), tt.want)
			}
		})
	}
}
