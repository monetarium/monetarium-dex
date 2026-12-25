//go:build !harness && !botlive

package core

import (
	"bytes"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/order"
)

// tLostRedeemWallet does not have our redeem any more. It sends another one if it
// is given the contract, once the network takes it.
type tLostRedeemWallet struct {
	*tLateAuditWallet
	refused atomic.Bool
	resends atomic.Int32
	coinID  dex.Bytes
}

func (w *tLostRedeemWallet) ConfirmRedemption(_ dex.Bytes, r *asset.Redemption, _ uint64) (*asset.ConfirmRedemptionStatus, error) {
	if r.Spends == nil {
		return nil, errors.New("the contract is not audited")
	}
	w.resends.Add(1)
	if w.refused.Load() {
		return nil, errors.New("refused by the network")
	}
	return &asset.ConfirmRedemptionStatus{Req: 1, CoinID: w.coinID}, nil
}

// newTLostRedeem creates a match whose redeem we have sent and lost.
func newTLostRedeem(t *testing.T, side order.MatchSide) (*tAudit, *tLostRedeemWallet, func() order.CoinID) {
	t.Helper()
	status := order.MatchComplete
	if side == order.Maker {
		status = order.MakerRedeemed
	}
	a := newTAudit(t, side, status)
	redeem := func() order.CoinID {
		if side == order.Maker {
			return a.match.MetaData.Proof.MakerRedeem
		}
		return a.match.MetaData.Proof.TakerRedeem
	}
	a.match.MetaData.Proof.MakerRedeem = encode.RandomBytes(36)
	if side == order.Taker {
		a.match.MetaData.Proof.TakerRedeem = encode.RandomBytes(36)
	}
	w := &tLostRedeemWallet{tLateAuditWallet: &tLateAuditWallet{TXCWallet: a.to}, coinID: encode.RandomBytes(36)}
	a.tracker.wallets.toWallet.Wallet = w
	return a, w, redeem
}

// TestLostRedeemAfterRestart checks that a lost redeem is sent again after a
// restart even if the counterparty's contract cannot be audited for long.
func TestLostRedeemAfterRestart(t *testing.T) {
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		for _, revoked := range []bool{false, true} {
			for _, auditErr := range []error{asset.CoinNotFoundError, errors.New("test error")} {
				t.Run(fmt.Sprintf("%s, revoked %t, %v", side, revoked, auditErr), func(t *testing.T) {
					a, w, redeem := newTLostRedeem(t, side)
					a.match.MetaData.Proof.ServerRevoked = revoked
					a.store(t)
					w.err = auditErr
					w.left.Store(31)
					a.tracker = a.restart(t)
					a.match = a.tracker.matches[a.match.MatchID]
					a.match.counterSwap, a.tracker.readyToTick = nil, false
					if !a.rig.core.resumeTrade(a.tracker, a.rig.crypter, make(map[uint32]bool), make(assetMap)) {
						t.Fatal("not resumed")
					}
					if !a.tickUntil(t, func() bool { return bytes.Equal(redeem(), w.coinID) }) {
						t.Errorf("not sent again, %d audit failures left, swapErr %v, %s", w.left.Load(), a.match.swapErr, a.state())
					}
				})
			}
		}
	}
}

// TestLostRedeemRefused checks that a redeem which the network refuses is not
// sent again on every tick, but once the wait is over.
func TestLostRedeemRefused(t *testing.T) {
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		a, w, redeem := newTLostRedeem(t, side)
		w.refused.Store(true)
		for i := 0; i < 5; i++ {
			a.tick(t)
		}
		if n := w.resends.Load(); n != 1 {
			t.Errorf("%s: sent %d times in five ticks, want once", side, n)
		}
		w.refused.Store(false)
		a.match.delayTicks(0)
		if !a.tickUntil(t, func() bool { return bytes.Equal(redeem(), w.coinID) }) {
			t.Errorf("%s: not sent again after the delay", side)
		}
	}
}
