//go:build !harness && !botlive

package core

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
)

// TestBeatenRedeem checks that a maker whose redeem has lost to the taker's
// refund gets its own swap refunded after its lock time, and sends no second
// redeem meanwhile.
func TestBeatenRedeem(t *testing.T) {
	for _, status := range []order.MatchStatus{order.MakerRedeemed, order.MatchComplete} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart %t", status, restart), func(t *testing.T) {
				a := newTAudit(t, order.Maker, status)
				if status == order.MakerRedeemed { // the server has not acknowledged the redeem
					a.match.MetaData.Proof.Auth.RedeemSig = nil
				}
				a.to.confirmRedemptionResult, a.to.confirmRedemptionErr = nil, asset.ErrSwapRefunded
				a.from.refundCoin = encode.RandomBytes(36)
				redeemed := a.to.redeemCounter
				a.store(t)
				for i := 0; i < 3; i++ {
					a.tick(t)
				}
				if restart {
					a.tracker = a.restart(t)
					a.match = a.tracker.matches[a.match.MatchID]
					if a.match == nil {
						t.Fatal("the match is not loaded after a restart")
					}
				}
				if !a.tracker.matchIsActive(a.match) {
					t.Errorf("the match has ended before our refund: %s", a.state())
				}
				if len(a.match.MetaData.Proof.RefundCoin) != 0 {
					t.Error("refunded before the lock time")
				}

				a.from.contractExpired, a.from.contractLockTime = true, time.Now().Add(-time.Minute)
				if !a.tickUntil(t, func() bool { return len(a.match.MetaData.Proof.RefundCoin) != 0 }) {
					t.Errorf("our swap is not refunded after its lock time: %s", a.state())
				}
				if n := a.to.redeemCounter - redeemed; n != 0 {
					t.Errorf("%d more redeems sent", n)
				}
			})
		}
	}
}

// TestBeatenRedeemTaker checks that a taker has nothing left to do once the maker
// has refunded, as the maker has redeemed the taker's swap.
func TestBeatenRedeemTaker(t *testing.T) {
	a := newTAudit(t, order.Taker, order.MatchComplete)
	a.to.confirmRedemptionErr = asset.ErrSwapRefunded
	a.from.contractExpired, a.from.refundCoin = true, encode.RandomBytes(36)
	a.tick(t)
	if a.match.Status != order.MatchConfirmed || len(a.match.MetaData.Proof.RefundCoin) != 0 {
		t.Errorf("not ended: %s", a.state())
	}
}

// TestUnconfirmedRedeem checks that a redeem without confirmations is not taken
// for a beaten one, though our lock time has passed.
func TestUnconfirmedRedeem(t *testing.T) {
	a := newTAudit(t, order.Maker, order.MatchComplete)
	redeem := a.match.MetaData.Proof.MakerRedeem
	a.to.confirmRedemptionResult.CoinID = []byte(redeem)
	a.from.contractExpired, a.from.refundCoin = true, encode.RandomBytes(36)
	for i := 0; i < 3; i++ {
		a.tick(t)
	}
	proof := &a.match.MetaData.Proof
	if a.match.Status != order.MatchComplete || len(proof.RefundCoin) != 0 || proof.MakerRedeem.String() != redeem.String() {
		t.Errorf("the redeem is given up: %s", a.state())
	}
}

// TestBeatenRedeemReserves checks that the refund after a beaten redeem leaves
// the reserves of the order's other matches alone.
func TestBeatenRedeemReserves(t *testing.T) {
	const share = 1000 // of each match
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart %t", restart), func(t *testing.T) {
			a := newTAudit(t, order.Maker, order.MakerRedeemed)
			from, to := &TAccountLocker{TXCWallet: a.from}, &TAccountLocker{TXCWallet: a.to}
			a.tracker.wallets.fromWallet.Wallet, a.tracker.wallets.toWallet.Wallet = from, to
			a.to.contractLockTime = time.Now().Add(-time.Minute)
			a.to.confirmRedemptionErr = asset.ErrSwapRefunded
			a.from.refundCoin = encode.RandomBytes(36)

			other := *a.match.UserMatch
			other.MatchID, other.Status = ordertest.RandomMatchID(), order.NewlyMatched
			otherMatch := &matchTracker{prefix: a.match.prefix, trade: a.match.trade, MetaMatch: a.match.MetaMatch}
			otherMeta := *a.match.MetaData
			otherMeta.Proof.ContractData, otherMeta.Proof.CounterContract, otherMeta.Proof.MakerRedeem = nil, nil, nil
			otherMatch.UserMatch, otherMatch.MetaData = &other, &otherMeta
			otherMatch.swapErr = errors.New("not to be swapped")
			a.tracker.matches[other.MatchID] = otherMatch

			a.tracker.metaData.Status = order.OrderStatusExecuted
			a.tracker.metaData.RedemptionReserves, a.tracker.metaData.RefundReserves = 3*share, 3*share
			a.tracker.redemptionReserves, a.tracker.refundReserves = 3*share, 3*share
			a.tracker.redemptionLocked, a.tracker.refundLocked = share, share // the redeemed match has none
			locked := func(when string, want uint64) {
				t.Helper()
				if r, f := a.tracker.redemptionLocked, a.tracker.refundLocked; r != want || f != want {
					t.Errorf("%s: %d locked for redeems and %d for refunds, want %d", when, r, f, want)
				}
			}
			boltDB := a.store(t)
			if err := boltDB.UpdateMatch(&otherMatch.MetaMatch); err != nil {
				t.Fatal(err)
			}
			a.tick(t)
			locked("after the step back", 2*share)
			if restart {
				a.tracker = a.restart(t)
				a.match, a.tracker.readyToTick = a.tracker.matches[a.match.MatchID], false
				if !a.rig.core.resumeTrade(a.tracker, a.rig.crypter, make(map[uint32]bool), make(assetMap)) {
					t.Fatal("not resumed")
				}
				a.tracker.matches[other.MatchID].swapErr = errors.New("not to be swapped")
				locked("after a restart", 2*share)
			}
			a.tracker.wallets.fromWallet.Wallet = &tRateLocker{from}
			a.from.contractExpired = true
			if !a.tickUntil(t, func() bool { return len(a.match.MetaData.Proof.RefundCoin) != 0 }) {
				t.Fatalf("not refunded: %s", a.state())
			}
			locked("after the refund", share)
		})
	}
}

// tRateLocker has a fee rate, so that refunds go out in the tick.
type tRateLocker struct{ *TAccountLocker }

func (w *tRateLocker) FeeRate() uint64 { return tMaxFeeRate }

// TestBeatenRedeemAck checks that the server's answer to our redeem request does
// not finish the match if the redeem was beaten meanwhile, and that no other
// request goes out.
func TestBeatenRedeemAck(t *testing.T) {
	a := newTAudit(t, order.Maker, order.MakerRedeemed)
	a.rig.core.loggedIn = true
	proof := &a.match.MetaData.Proof
	proof.Auth.RedeemSig = nil
	asked, answer := make(chan struct{}, 2), make(chan struct{})
	for range 2 {
		a.rig.ws.queueResponse(msgjson.RedeemRoute, func(msg *msgjson.Message, f msgFunc) error {
			asked <- struct{}{}
			<-answer
			return redeemAcker(msg, f)
		})
	}
	a.rig.core.sendRedeemAsync(a.tracker, a.match, proof.MakerRedeem, proof.Secret)
	<-asked
	a.to.confirmRedemptionErr = asset.ErrSwapRefunded
	a.tick(t)
	close(answer)
	for end := time.Now().Add(5 * time.Second); atomic.LoadUint32(&a.match.sendingRedeemAsync) != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the ack is not handled")
		}
	}
	for i := 0; i < 3; i++ {
		a.tick(t)
	}
	time.Sleep(20 * time.Millisecond)
	if a.match.Status != order.TakerSwapCast || len(proof.Auth.RedeemSig) == 0 || len(asked) != 0 {
		t.Errorf("signature %x, %d more requests, %s", proof.Auth.RedeemSig, len(asked), a.state())
	}
}

// TestSpentSwapRefund checks what a maker does whose swap is spent when the
// refund is due: the user is told once, and the match ends when our wallet has
// said so for a day.
func TestSpentSwapRefund(t *testing.T) {
	const hour = time.Hour
	unsynced := func(a *tAudit) { a.tracker.wallets.fromWallet.syncStatus = &asset.SyncStatus{} }
	for _, tt := range []struct {
		name        string
		since       time.Duration // our wallet says so
		unspent     bool
		confs       int32 // of our swap
		change      func(a *tAudit)
		ends, noted bool
	}{
		{name: "first answer", confs: 1, noted: true},
		{name: "for less than a day", since: 23 * hour, confs: 1, noted: true},
		{name: "for a day", since: 25 * hour, confs: 1, noted: true, ends: true},
		{name: "wallet not synced", since: 25 * hour, confs: 1, change: unsynced, noted: true},
		{name: "wallet locked", since: 25 * hour, confs: 1, change: func(a *tAudit) { a.tracker.wallets.fromWallet.Lock(time.Second) }},
		{name: "contract not found", since: 25 * hour, confs: 1, unspent: true},
		{name: "swap never mined", since: 25 * hour},
		{name: "swap in conflict", since: 25 * hour, confs: -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := newTAudit(t, order.Maker, order.MatchComplete)
			a.tracker.metaData.Status = order.OrderStatusExecuted
			a.to.confirmRedemptionErr = asset.ErrSwapRefunded
			a.tick(t)
			a.from.contractExpired, a.from.refundErr = true, asset.CoinNotFoundError
			swap := []byte(a.match.MetaData.Proof.MakerSwap)
			a.from.setConfs(swap, uint32(tt.confs), nil)
			if !tt.unspent {
				a.tracker.wallets.fromWallet.Wallet = &tSpentRater{&tSpentWallet{TXCWallet: a.from, spent: swap}}
			}
			if tt.since != 0 {
				a.match.spentSince = time.Now().Add(-tt.since)
			}
			if tt.change != nil {
				tt.change(a)
			}
			notes := a.rig.core.NotificationFeed()
			defer notes.ReturnFeed()
			for i := 0; i < 3; i++ {
				a.rig.core.tick(a.tracker)
			}
			var noted, refunded int
			for len(notes.C) > 0 {
				switch (<-notes.C).Topic() {
				case TopicSwapSpent:
					noted++
				case TopicMatchesRefunded:
					refunded++
				}
			}
			if noted > 1 || (noted == 1) != tt.noted || refunded != 0 {
				t.Errorf("noted as spent %d times and as refunded %d times", noted, refunded)
			}
			if a.tracker.isActive() == tt.ends {
				t.Errorf("active %t, want the end: %t, %s", a.tracker.isActive(), tt.ends, a.state())
			}
			if tt.ends {
				return
			}
			if time.Since(a.match.spentSince) > hour && !a.match.spentSince.IsZero() && tt.since > 24*hour {
				t.Error("the day has not started again")
			}
			if tt.name != "first answer" {
				return
			}
			// The spending transaction is gone after a reorganization.
			a.from.refundErr, a.from.refundCoin = nil, encode.RandomBytes(36)
			a.match.nextRefund = time.Time{}
			if !a.tickUntil(t, func() bool { return len(a.match.MetaData.Proof.RefundCoin) != 0 }) {
				t.Error("not refunded once the swap is unspent again")
			}
		})
	}
}

// tSpentRater has a fee rate, so that refunds go out in the tick.
type tSpentRater struct{ *tSpentWallet }

func (w *tSpentRater) FeeRate() uint64 { return tMaxFeeRate }

// TestRefundOfUnminedSwap checks that a wallet that does not find our swap, for
// example because it has left the mempool unmined, does not end the attempts to
// refund it. They are five minutes apart, and a taker looks for the maker's
// redemption meanwhile.
func TestRefundOfUnminedSwap(t *testing.T) {
	for _, tt := range []struct {
		side  order.MatchSide
		spent bool
		confs int32
		err   error
		again bool
	}{
		{side: order.Taker, spent: true, again: true},             // over RPC
		{side: order.Taker, again: true},                          // over SPV
		{side: order.Taker, err: errors.New("test"), again: true}, // it cannot tell
		{side: order.Taker, spent: true, confs: 1},
		{side: order.Maker, spent: true, again: true},
	} {
		status := order.TakerSwapCast
		if tt.side == order.Maker {
			status = order.MakerSwapCast
		}
		a := newTAudit(t, tt.side, status)
		proof := &a.match.MetaData.Proof
		swap := []byte(proof.TakerSwap)
		if tt.side == order.Maker {
			swap = proof.MakerSwap
		}
		a.from.contractExpired, a.from.refundErr = true, asset.CoinNotFoundError
		a.from.setConfs(swap, uint32(tt.confs), tt.err)
		w := &tRefundCounter{tSpentRater: &tSpentRater{&tSpentWallet{TXCWallet: a.from}}}
		if tt.spent {
			w.spent = swap
		}
		a.tracker.wallets.fromWallet.Wallet = w
		for i := 0; i < 3; i++ {
			a.rig.core.tick(a.tracker) // returns the maker's refund error
		}
		searched := a.tickUntil(t, func() bool { return tt.side == order.Maker || w.searches.Load() != 0 })
		if w.refunds != 1 || !searched {
			t.Errorf("%+v: %d attempts to refund, %d searches in three ticks", tt, w.refunds, w.searches.Load())
		}
		a.from.refundErr, a.from.refundCoin = nil, encode.RandomBytes(36) // mined
		a.match.nextRefund = time.Now()
		a.rig.core.tick(a.tracker)
		if (len(proof.RefundCoin) != 0) != tt.again {
			t.Errorf("%+v: refund %x once the swap is mined", tt, proof.RefundCoin)
		}
	}
}

// tRefundCounter counts the attempts to refund and the searches for a redemption.
type tRefundCounter struct {
	*tSpentRater
	refunds  int
	searches atomic.Int32
}

func (w *tRefundCounter) Refund(coinID, contract dex.Bytes, feeRate uint64) (dex.Bytes, error) {
	w.refunds++
	return w.tSpentRater.Refund(coinID, contract, feeRate)
}

func (w *tRefundCounter) FindRedemption(context.Context, dex.Bytes, dex.Bytes) (coin, secret dex.Bytes, err error) {
	w.searches.Add(1)
	return nil, nil, errors.New("not found")
}
