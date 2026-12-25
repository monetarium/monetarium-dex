//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/calc"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
)

// tTxCoin is a coin ID in a transaction, as the test's driver decodes it.
func tTxCoin(tx byte, vin byte) dex.Bytes { return append(bytes.Repeat([]byte{tx}, 32), 0, 0, 0, vin) }

// tSharedRedeemWallet has a transaction that redeems the contracts of matches a
// and b, and a's refund has won. Until it has told of that, it refuses another
// redeem. From then on it does not know the transaction, and asked about b it
// redeems it again on its own, as VAR's does. If it keepsDead, it goes on to say
// that the transaction has no confirmations, and does not find a spent contract,
// as BTC's over RPC does.
type tSharedRedeemWallet struct {
	*TXCWallet
	keepsDead        bool
	coinA, coinB     dex.Bytes // contracts
	secret           dex.Bytes
	redeemA          dex.Bytes
	spentB           bool // refunded too
	inMempool        int  // looks that find an unmined refund of b, which then goes
	told             bool
	failures         int  // of Redeem
	unconfirmed      int  // looks that find core's own redeem of b without confirmations
	byCore, byItself int  // redeems of b
	unmined          bool // the contract was just seen as spent
	newRedeem        dex.Bytes
}

func (w *tSharedRedeemWallet) SwapConfirmations(ctx context.Context, coinID, _ dex.Bytes, _ time.Time) (uint32, bool, error) {
	if w.told && w.inMempool > 0 {
		w.inMempool--
		w.unmined = true
	} else if !bytes.Equal(coinID, w.coinA) && !w.spentB && (w.newRedeem == nil || w.unconfirmed > 0) {
		return 1, false, nil
	}
	if w.keepsDead {
		return 0, false, asset.CoinNotFoundError
	}
	return 1, true, nil
}

func (w *tSharedRedeemWallet) Redeem(form *asset.RedeemForm) ([]dex.Bytes, asset.Coin, uint64, error) {
	w.unmined = false
	if !w.told || len(form.Redemptions) != 1 || !bytes.Equal(form.Redemptions[0].Spends.Coin.ID(), w.coinB) || w.spentB || w.newRedeem != nil {
		return nil, nil, 0, errors.New("double spend")
	}
	if !bytes.Equal(form.Redemptions[0].Secret, w.secret) {
		return nil, nil, 0, errors.New("wrong secret")
	}
	if w.failures > 0 {
		w.failures--
		return nil, nil, 0, errors.New("not sent")
	}
	w.byCore++
	w.newRedeem = tTxCoin(3, 0)
	return []dex.Bytes{w.newRedeem}, &tCoin{id: w.newRedeem}, tRedemptionFeesPaid, nil
}

func (w *tSharedRedeemWallet) ConfirmRedemption(coinID dex.Bytes, r *asset.Redemption, _ uint64) (*asset.ConfirmRedemptionStatus, error) {
	var contract dex.Bytes
	if r.Spends != nil {
		contract = r.Spends.Coin.ID()
	}
	switch {
	case bytes.Equal(contract, w.coinA):
		w.told = true
		return nil, asset.ErrSwapRefunded
	case w.newRedeem != nil && bytes.Equal(coinID, w.newRedeem) && w.unconfirmed > 0:
		w.unconfirmed--
	case w.newRedeem != nil && bytes.Equal(coinID, w.newRedeem):
		return &asset.ConfirmRedemptionStatus{Confs: 1, Req: 1, CoinID: coinID}, nil
	case contract == nil:
		return nil, errors.New("the contract is not audited")
	case w.told && w.spentB:
		return nil, asset.ErrSwapRefunded
	case w.told && w.keepsDead:
	case w.told && w.unmined:
		w.unmined = false
	case w.told:
		w.byItself++
		w.newRedeem = tTxCoin(4, 0)
		return &asset.ConfirmRedemptionStatus{Req: 1, CoinID: w.newRedeem}, nil
	}
	return &asset.ConfirmRedemptionStatus{Req: 1, CoinID: coinID}, nil
}

// TestSharedRedeem checks that when one redemption of a transaction has lost to a
// refund, the other match in it is redeemed again, alone and once.
func TestSharedRedeem(t *testing.T) {
	decode := func(coinID []byte) (string, error) {
		if len(coinID) != 36 {
			return "", errors.New("bad coin")
		}
		return fmt.Sprintf("%x:%d", coinID[:32], coinID[35]), nil
	}
	tDecodeCoinID.Store(&decode)
	defer tDecodeCoinID.Store(nil)

	for _, tt := range []struct {
		name                string
		otherTx, spentB     bool
		failures, inMempool int
		unconfirmed         int
		late                bool // within the maker's margin of the taker's lock time
	}{
		{name: "same transaction"},
		{name: "close to the lock time", late: true},
		{name: "another transaction", otherTx: true},
		{name: "spent too", spentB: true},
		{name: "not sent at first", failures: 1},
		{name: "refund never mined", inMempool: 1},
		{name: "slowly confirmed", unconfirmed: 2},
	} {
		for _, side := range []order.MatchSide{order.Maker, order.Taker} {
			for i := range 4 {
				restart, keepsDead := i&1 != 0, i&2 != 0
				t.Run(fmt.Sprintf("%s/%v/restart %t/keeps dead %t", tt.name, side, restart, keepsDead), func(t *testing.T) {
					a := newTAudit(t, side, order.MatchComplete)
					if tt.late {
						a.to.contractLockTime = time.Now().Add(time.Second)
					}
					w := &tSharedRedeemWallet{TXCWallet: a.to, keepsDead: keepsDead, coinA: a.coinID, coinB: encode.RandomBytes(36),
						secret: a.match.MetaData.Proof.Secret, failures: tt.failures, inMempool: tt.inMempool, unconfirmed: tt.unconfirmed, spentB: tt.spentB}
					if len(w.secret) == 0 {
						t.Fatal("no secret to redeem with")
					}
					a.tracker.wallets.toWallet.Wallet = w

					b := &matchTracker{prefix: a.match.prefix, trade: a.match.trade}
					user, md, info := *a.match.UserMatch, *a.match.MetaData, *a.to.auditInfo
					user.MatchID = ordertest.RandomMatchID()
					info.Coin = &tCoin{id: w.coinB, val: calc.BaseToQuote(user.Rate, user.Quantity)}
					b.MetaMatch, b.counterSwap = db.MetaMatch{UserMatch: &user, MetaData: &md}, &info
					redeemB := tTxCoin(1, 1)
					if tt.otherTx {
						redeemB = tTxCoin(2, 1)
					}
					coin := func(m *matchTracker) *order.CoinID {
						if side == order.Maker {
							return &m.MetaData.Proof.MakerRedeem
						}
						return &m.MetaData.Proof.TakerRedeem
					}
					*coin(a.match), *coin(b) = order.CoinID(tTxCoin(1, 0)), order.CoinID(redeemB)
					a.tracker.matches[b.MatchID] = b
					boltDB := a.store(t)
					if err := boltDB.UpdateMatch(&b.MetaMatch); err != nil {
						t.Fatal(err)
					}
					feesPaid := a.tracker.metaData.RedemptionFeesPaid

					// Both orders of the two in one pass.
					a.tracker.mtx.Lock()
					a.rig.core.confirmRedemptions(a.tracker, []*matchTracker{b, a.match, b})
					a.tracker.mtx.Unlock()
					waited := false
					clearWait := func() { // five minutes, not here
						b.exceptionMtx.Lock()
						defer b.exceptionMtx.Unlock()
						if b.tickGovernor != nil {
							waited = true
							b.tickGovernor.Stop()
							b.tickGovernor = nil
						}
					}
					clearWait()
					if restart {
						a.tracker = a.restart(t)
						if b = a.tracker.matches[b.MatchID]; b == nil {
							t.Fatal("the other match is not loaded after a restart")
						}
						b.counterSwap = nil // not audited yet
						a.tick(t)
						b.counterSwap = &info
					}
					for range 4 {
						a.tick(t)
						clearWait()
					}
					if want := tt.failures+tt.inMempool > 0; waited != want {
						t.Errorf("waited %t, want %t", waited, want)
					}

					want := 1
					if tt.spentB || tt.otherTx {
						want = 0
					}
					if w.byCore != want || !tt.otherTx && w.byItself != 0 {
						t.Errorf("redeemed %d times by core, want %d, and %d times by the wallet", w.byCore, want, w.byItself)
					}
					if want == 1 && (b.Status != order.MatchConfirmed || !bytes.Equal(*coin(b), w.newRedeem)) {
						t.Errorf("%v with redemption %x, want %x", b.Status, []byte(*coin(b)), w.newRedeem)
					}
					if tt.spentB && side == order.Maker && b.Status != order.TakerSwapCast {
						t.Errorf("%v, though the other redemption is beaten too", b.Status)
					}
					if fees := a.tracker.metaData.RedemptionFeesPaid - feesPaid; fees != uint64(want)*tRedemptionFeesPaid {
						t.Errorf("fees of %d counted", fees)
					}
				})
			}
		}
	}
}

// TestLostMarkedRedeem checks that a match marked for another redemption is
// redeemed once if the wallet reports the one on record as lost.
func TestLostMarkedRedeem(t *testing.T) {
	a := newTAudit(t, order.Taker, order.MatchComplete)
	a.match.MetaData.Proof.RedeemBeaten = true
	a.tracker.wallets.toWallet.Wallet = &tSpentWallet{TXCWallet: a.to, spent: a.coinID}
	a.to.confirmRedemptionErr = asset.ErrTxLost
	a.rig.core.tick(a.tracker)
	if a.match.Status != order.MakerRedeemed {
		t.Fatalf("%v after the redemption is lost", a.match.Status)
	}
	a.tracker.wallets.toWallet.Wallet = a.to // their contract is not spent
	a.to.confirmRedemptionErr = nil
	a.to.confirmRedemptionResult = &asset.ConfirmRedemptionStatus{Req: 1, CoinID: encode.RandomBytes(36)}
	for range 3 {
		a.rig.core.tick(a.tracker)
	}
	if a.to.redeemCounter != 1 {
		t.Errorf("redeemed %d times in %v, want 1", a.to.redeemCounter, a.match.Status)
	}
}
