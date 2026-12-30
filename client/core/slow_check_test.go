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
}

func (w *tSlowWallet) SwapConfirmations(ctx context.Context, _, _ dex.Bytes, _ time.Time) (uint32, bool, error) {
	if w.checks.Add(1) > w.slow.Load() {
		return 0, false, nil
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
	expired, lockTime, err := w.TFeeRater.ContractLockTimeExpired(ctx, contract)
	return expired && !bytes.Equal(contract, w.locked), lockTime, err
}

// TestRefundAfterSlowCheck checks that both swaps of an order are refunded in the
// same tick when the check of one's confirmations has used up its time, as an SPV
// wallet's scan can after a long time off. One that cannot be refunded yet does not
// hold up the other, and nothing is sent when core stops during the check.
func TestRefundAfterSlowCheck(t *testing.T) {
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
			for _, match := range a.tracker.matches {
				want := !tt.stops && !(tt.locked && match == other)
				if refunded := len(match.MetaData.Proof.RefundCoin) != 0; refunded != want || (err != nil) != tt.stops {
					t.Errorf("refunded %t, tick error: %v", refunded, err)
				}
			}
		})
	}
}
