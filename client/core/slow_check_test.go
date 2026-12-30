//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/order"
)

// tSlowWallet uses up all the time of its first checks of a swap's confirmations.
type tSlowWallet struct {
	*TFeeRater
	checks, slow atomic.Int32
	onCheck      func()
	locked       dex.Bytes // a contract whose lock time has not passed
	left         time.Duration
	spent        bool                     // the later checks say so
	begun        map[string]time.Duration // what a contract's first check had
}

func (w *tSlowWallet) SwapConfirmations(ctx context.Context, _, contract dex.Bytes, _ time.Time) (uint32, bool, error) {
	if _, is := w.begun[string(contract)]; !is && w.begun != nil {
		end, _ := ctx.Deadline()
		w.begun[string(contract)] = time.Until(end)
	}
	if w.checks.Add(1) > w.slow.Load() {
		return 0, w.spent, nil
	}
	w.onCheck()
	<-ctx.Done()
	return 0, false, ctx.Err()
}

// ContractLockTimeExpired needs time, as with a wallet over RPC.
func (w *tSlowWallet) ContractLockTimeExpired(ctx context.Context, contract dex.Bytes) (bool, time.Time, error) {
	if ctx.Err() != nil {
		return false, time.Time{}, ctx.Err()
	}
	end, _ := ctx.Deadline()
	w.left = time.Until(end)
	expired, lockTime, err := w.TFeeRater.ContractLockTimeExpired(ctx, contract)
	return expired && !bytes.Equal(contract, w.locked), lockTime, err
}

// TestRefundAfterSlowCheck checks that both swaps of an order are refunded in the
// same tick when the check of one's confirmations has used up its time, as an SPV
// wallet's scan can after a long time off. One that cannot be refunded yet does not
// hold up the other, and nothing is sent when core stops during the check.
func TestRefundAfterSlowCheck(t *testing.T) {
	// A wallet over RPC needs a moment to answer. Other trades wait for the checks.
	if refundCheckTimeout < 2*time.Second || refundCheckTimeout > 20*time.Second ||
		matchCheckTimeout < 30*time.Second || matchCheckTimeout > time.Minute {
		t.Fatalf("a match's checks have %v, that for a refund %v", matchCheckTimeout, refundCheckTimeout)
	}
	defer func(d time.Duration) { matchCheckTimeout = d }(matchCheckTimeout)
	matchCheckTimeout = 50 * time.Millisecond
	for _, tt := range []struct {
		name   string
		side   order.MatchSide
		status order.MatchStatus
		slow   int32
		locked bool // the other one's lock time has not passed
		stops  bool
	}{
		{"taker", order.Taker, order.TakerSwapCast, 1, false, false},
		{"maker", order.Maker, order.MakerSwapCast, 1, false, false},
		{"taker, other locked", order.Taker, order.TakerSwapCast, 2, true, false},
		{"maker, other locked", order.Maker, order.MakerSwapCast, 2, true, false},
		{"taker, core stops", order.Taker, order.TakerSwapCast, 1, false, true},
		{"maker, core stops", order.Maker, order.MakerSwapCast, 1, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := newTAudit(t, tt.side, tt.status)
			other := newTAudit(t, tt.side, tt.status).match
			other.prefix, other.trade, other.OrderID = a.match.prefix, a.match.trade, a.match.OrderID
			a.tracker.matches[other.MatchID] = other
			w := &tSlowWallet{TFeeRater: a.tracker.wallets.fromWallet.Wallet.(*TFeeRater), onCheck: func() {}}
			w.slow.Store(tt.slow)
			w.begun = make(map[string]time.Duration)
			if tt.locked {
				w.locked = other.MetaData.Proof.ContractData
			}
			if tt.stops {
				var stop context.CancelFunc
				a.rig.core.ctx, stop = context.WithCancel(a.rig.core.ctx)
				w.onCheck = stop
			}
			a.tracker.wallets.fromWallet.Wallet = w
			a.from.contractExpired, a.from.refundCoin = true, encode.RandomBytes(36)
			_, err := a.rig.core.tick(a.tracker)
			if w.checks.Load() == 0 {
				t.Fatal("no check of our swap")
			}
			for _, left := range w.begun {
				if left <= 0 {
					t.Errorf("a match's checks begin with %v", left)
				}
			}
			for _, match := range a.tracker.matches {
				want := !tt.stops && !(tt.locked && match == other)
				if refunded := len(match.MetaData.Proof.RefundCoin) != 0; refunded != want || (err != nil) != tt.stops {
					t.Errorf("refunded %t, tick error: %v", refunded, err)
				}
			}
		})
	}
}

// TestRefundCheckTime checks that the question whether a swap can be refunded has
// all the time that the checks before it have left, for a slow wallet.
func TestRefundCheckTime(t *testing.T) {
	a := newTAudit(t, order.Taker, order.TakerSwapCast)
	w := &tSlowWallet{TFeeRater: a.tracker.wallets.fromWallet.Wallet.(*TFeeRater)}
	a.tracker.wallets.fromWallet.Wallet = w
	a.tick(t)
	if w.left < matchCheckTimeout/2 {
		t.Errorf("%v left of %v", w.left, matchCheckTimeout)
	}
}

// TestSlowCheckRevoked checks that a taker whose match is revoked looks for the
// maker's redemption in the same tick, when the check of our swap has used up its
// time and the wallet then says that the swap is spent.
func TestSlowCheckRevoked(t *testing.T) {
	defer func(d time.Duration) { matchCheckTimeout = d }(matchCheckTimeout)
	matchCheckTimeout = 50 * time.Millisecond
	a := newTAudit(t, order.Taker, order.TakerSwapCast)
	a.match.MetaData.Proof.ServerRevoked = true
	w := &tSlowWallet{TFeeRater: a.tracker.wallets.fromWallet.Wallet.(*TFeeRater), onCheck: func() {}, spent: true}
	w.slow.Store(1)
	a.tracker.wallets.fromWallet.Wallet = w
	a.tick(t)
	a.tracker.mtx.RLock()
	searched, refunded := !a.match.lastSearch.IsZero(), len(a.match.MetaData.Proof.RefundCoin) != 0
	a.tracker.mtx.RUnlock()
	if !searched || refunded {
		t.Errorf("searched %t, refunded %t, %s", searched, refunded, a.state())
	}
}

// TestSlowCheckTheirSwap checks that a check of the counterparty's swap which runs
// out of time revokes nothing, and that nothing is sent on it.
func TestSlowCheckTheirSwap(t *testing.T) {
	defer func(d time.Duration) { matchCheckTimeout = d }(matchCheckTimeout)
	matchCheckTimeout = 50 * time.Millisecond
	for _, tt := range []struct {
		side   order.MatchSide
		status order.MatchStatus
	}{
		{order.Taker, order.MakerSwapCast},
		{order.Maker, order.TakerSwapCast},
	} {
		a := newTAudit(t, tt.side, tt.status)
		w := &tSlowWallet{TFeeRater: &TFeeRater{a.to, tMaxFeeRate}, onCheck: func() {}}
		w.slow.Store(1)
		a.tracker.wallets.toWallet.Wallet = w
		a.tick(t)
		if w.checks.Load() == 0 {
			t.Errorf("%s: no check of their swap", tt.side)
		}
		if a.match.MetaData.Proof.SelfRevoked || a.from.swapCounter != 0 || a.to.redeemCounter != 0 {
			t.Errorf("%s: %d swaps, %d redeems, %s", tt.side, a.from.swapCounter, a.to.redeemCounter, a.state())
		}
	}
}
