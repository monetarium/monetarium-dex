//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
)

// tRefundedWallet is the wallet of our contract, which our refund was sent for.
// The counterparty's redemption of it gets on chain once redeem is called.
type tRefundedWallet struct {
	*TFeeRater
	secret   dex.Bytes
	searches atomic.Int32
	redeemed chan struct{}
	stays    bool  // a search waits for the redemption, as over SPV
	spent    bool  // by a transaction of ours
	confsErr error // for our contract
	unseen   bool  // our contract, as an SPV wallet reports it
}

func (w *tRefundedWallet) redeem() { close(w.redeemed) }

func (w *tRefundedWallet) isRedeemed() bool {
	select {
	case <-w.redeemed:
		return true
	default:
		return false
	}
}

func (w *tRefundedWallet) SwapConfirmations(ctx context.Context, coinID, contract dex.Bytes, matchTime time.Time) (uint32, bool, error) {
	if w.unseen {
		return 0, false, nil
	}
	return 10, w.spent || w.isRedeemed(), w.confsErr
}

func (w *tRefundedWallet) FindRedemption(ctx context.Context, _, _ dex.Bytes) (coin, secret dex.Bytes, err error) {
	w.searches.Add(1)
	if !w.stays && !w.isRedeemed() {
		return nil, nil, errors.New("spent by the refund")
	}
	select {
	case <-w.redeemed:
		return encode.RandomBytes(36), w.secret, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

// newTRefund creates a match whose refund we have sent as the taker. The order
// is executed and holds a change coin.
func newTRefund(t *testing.T, stays bool) (*tAudit, *tRefundedWallet) {
	t.Helper()
	a := newTAudit(t, order.Taker, order.TakerSwapCast)
	w := &tRefundedWallet{TFeeRater: a.tracker.wallets.fromWallet.Wallet.(*TFeeRater), secret: encode.RandomBytes(32),
		redeemed: make(chan struct{}), stays: stays}
	a.tracker.wallets.fromWallet.Wallet = w
	a.tracker.metaData.Status = order.OrderStatusExecuted
	a.from.contractExpired = true
	a.from.refundCoin = encode.RandomBytes(36)
	a.from.setConfs(a.from.refundCoin, 0, nil)
	a.tick(t)
	a.from.contractExpired = false
	if len(a.match.MetaData.Proof.RefundCoin) == 0 {
		t.Fatal("no refund sent")
	}
	return a, w
}

func (a *tAudit) tick(t *testing.T) {
	t.Helper()
	if _, err := a.rig.core.tick(a.tracker); err != nil {
		t.Errorf("tick error: %v", err)
	}
}

// tickUntil ticks until the condition holds, for a second at most.
func (a *tAudit) tickUntil(t *testing.T, cond func() bool) bool {
	t.Helper()
	for i := 0; i < 50; i++ {
		a.tick(t)
		a.tracker.mtx.RLock()
		ok := cond()
		a.tracker.mtx.RUnlock()
		if ok {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// searchedAgo dates the searches for the maker's redemption back.
func (a *tAudit) searchedAgo(first, last time.Duration) {
	a.tracker.mtx.Lock()
	a.match.firstSearch, a.match.lastSearch = time.Now().Add(-first), time.Now().Add(-last)
	a.tracker.mtx.Unlock()
}

// serverRedemption hands us the server's message on the maker's redemption.
func (a *tAudit) serverRedemption(t *testing.T, secret dex.Bytes) {
	t.Helper()
	oid := a.tracker.ID()
	m := &msgjson.Redemption{Redeem: msgjson.Redeem{OrderID: oid[:], MatchID: a.match.MatchID[:],
		CoinID: encode.RandomBytes(36), Secret: secret}, Time: uint64(time.Now().UnixMilli())}
	sign(tDexPriv, m)
	if err := a.tracker.processRedemption(1, m); err != nil {
		t.Errorf("redemption error: %v", err)
	}
}

// TestRedeemAfterRefund checks that a taker redeems when the maker's redemption
// of our contract gets on chain although our refund was sent.
func TestRedeemAfterRefund(t *testing.T) {
	for _, tt := range []struct {
		name          string
		stays         bool // over SPV
		walletDropsIt bool // our wallet does not know the refund any more
		server        bool // the server tells us of the redemption
		restart       bool
	}{
		{name: "search still running", stays: true},
		{name: "search still running, refund gone from the wallet", stays: true, walletDropsIt: true},
		{name: "new search after ten minutes"},
		{name: "new search after ten minutes, refund gone from the wallet", walletDropsIt: true},
		{name: "new search on the server's message", server: true},
		{name: "new search after a restart", restart: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, w := newTRefund(t, tt.stays)
			if !a.tickUntil(t, func() bool { return w.searches.Load() == 1 && (tt.stays || a.match.cancelRedemptionSearch == nil) }) {
				t.Fatalf("%d searches after the refund", w.searches.Load())
			}
			if tt.walletDropsIt {
				a.from.setConfs(a.from.refundCoin, 0, asset.CoinNotFoundError)
			}
			w.redeem()
			switch {
			case tt.server:
				a.serverRedemption(t, w.secret)
			case tt.restart:
				a.searchedAgo(0, 0)
				a.match.firstSearch, a.match.lastSearch = time.Time{}, time.Time{}
			case !tt.stays:
				a.searchedAgo(11*time.Minute, 11*time.Minute)
			}
			redeemed := func() bool { return a.to.redeemCounter != 0 }
			if !a.tickUntil(t, redeemed) {
				t.Fatalf("not redeemed after %d searches, %s", w.searches.Load(), a.state())
			}
			proof := &a.match.MetaData.Proof
			if len(proof.RefundCoin) != 0 || proof.RefundUnconfirmed {
				t.Errorf("refund still on record: %x, unconfirmed %t", proof.RefundCoin, proof.RefundUnconfirmed)
			}
			a.tick(t)
			if a.to.redeemCounter != 1 {
				t.Errorf("%d redemptions", a.to.redeemCounter)
			}
		})
	}
}

// TestRefundConfirmed checks that a refund is watched until our wallet has its
// first confirmation, that the order's coins are free meanwhile, and that
// nothing is redeemed.
func TestRefundConfirmed(t *testing.T) {
	a, w := newTRefund(t, true)
	proof := &a.match.MetaData.Proof
	if a.tracker.changeLocked || len(a.from.returnedCoins) != 1 {
		t.Error("the order's change coin is still locked")
	}
	if !a.tickUntil(t, func() bool { return w.searches.Load() == 1 }) {
		t.Fatal("no search")
	}
	// The secret of a maker whose redemption has lost to our refund.
	a.serverRedemption(t, w.secret)
	if len(proof.Auth.RedemptionSig) == 0 {
		t.Error("the server's message is not stored")
	}
	for i := 0; i < 3; i++ {
		a.tick(t)
	}
	if !proof.RefundUnconfirmed || !a.tracker.isActive() || a.to.redeemCounter != 0 || w.searches.Load() != 1 {
		t.Errorf("before the confirmation: watched %t, active %t, %d redemptions, %d searches",
			proof.RefundUnconfirmed, a.tracker.isActive(), a.to.redeemCounter, w.searches.Load())
	}
	a.from.setConfs(a.from.refundCoin, 1, nil)
	if !a.tickUntil(t, func() bool { return a.match.cancelRedemptionSearch == nil }) {
		t.Error("the search goes on")
	}
	if proof.RefundUnconfirmed || a.tracker.isActive() || a.to.redeemCounter != 0 || len(proof.RefundCoin) == 0 {
		t.Errorf("after the confirmation: watched %t, active %t, %d redemptions, refund %x",
			proof.RefundUnconfirmed, a.tracker.isActive(), a.to.redeemCounter, proof.RefundCoin)
	}
}

// TestRefundSearchInterval checks that ended searches are not repeated at every
// tick.
func TestRefundSearchInterval(t *testing.T) {
	a, w := newTRefund(t, false)
	for i := 0; i < 5; i++ {
		a.tick(t)
		time.Sleep(10 * time.Millisecond)
	}
	if n := w.searches.Load(); n != 1 {
		t.Errorf("%d searches, want 1", n)
	}
}

// TestRefundWatchEnds checks when we stop to watch a refund that never gets a
// confirmation, and that the user is told.
func TestRefundWatchEnds(t *testing.T) {
	const day = 24 * time.Hour
	for _, tt := range []struct {
		name     string
		past     time.Duration // since the maker's lock time
		searched time.Duration // since the first search
		change   func(a *tAudit, w *tRefundedWallet)
		ends     bool
	}{
		{"spent by another refund of ours", day + time.Hour, 2 * time.Hour, nil, true},
		{"the wallet cannot tell", day + time.Hour, 2 * time.Hour, func(a *tAudit, w *tRefundedWallet) { w.confsErr = errors.New("test error") }, true},
		{"too early", day - time.Hour, 2 * time.Hour, nil, false},
		{"not searched for long", day + time.Hour, 50 * time.Minute, nil, false},
		{"contract unspent", day + time.Hour, 2 * time.Hour, func(a *tAudit, w *tRefundedWallet) { w.spent = false }, false},
		{"wallet not synced", day + time.Hour, 2 * time.Hour, func(a *tAudit, w *tRefundedWallet) {
			a.tracker.wallets.fromWallet.syncStatus = &asset.SyncStatus{}
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, w := newTRefund(t, false)
			a.tickUntil(t, func() bool { return w.searches.Load() == 1 && a.match.cancelRedemptionSearch == nil })
			w.spent = true
			if tt.change != nil {
				tt.change(a, w)
			}
			stamp := uint64(time.Now().Add(-a.tracker.lockTimeMaker - tt.past).UnixMilli())
			a.match.MetaData.Proof.Auth.MatchStamp, a.match.MetaData.Stamp = stamp, stamp
			a.searchedAgo(tt.searched, 0)
			notes := a.rig.core.NotificationFeed()
			defer notes.ReturnFeed()
			a.tick(t)
			var noted bool
			for len(notes.C) > 0 {
				noted = noted || (<-notes.C).Topic() == TopicRefundNotConfirmed
			}
			if ended := !a.match.MetaData.Proof.RefundUnconfirmed; ended != tt.ends || noted != tt.ends || a.tracker.isActive() == tt.ends {
				t.Errorf("ended %t, noted %t, active %t, want the end: %t", ended, noted, a.tracker.isActive(), tt.ends)
			}
		})
	}
}

// TestRefundAgain checks that a refund is made again if our wallet does not have
// it any more and says that our contract is unspent, and only then.
func TestRefundAgain(t *testing.T) {
	for _, tt := range []struct {
		name   string
		err    error // for the refund's confirmations
		change func(a *tAudit, w *tRefundedWallet)
		again  bool
	}{
		{"lost", asset.CoinNotFoundError, nil, true},
		{"not mined yet", nil, nil, false},
		{"another error", errors.New("test error"), nil, false},
		{"contract spent", asset.CoinNotFoundError, func(a *tAudit, w *tRefundedWallet) { w.spent = true }, false},
		{"error for the contract", asset.CoinNotFoundError, func(a *tAudit, w *tRefundedWallet) { w.confsErr = errors.New("test error") }, false},
		{"contract not found", asset.CoinNotFoundError, func(a *tAudit, w *tRefundedWallet) { w.unseen = true }, false},
		{"wallet not synced", asset.CoinNotFoundError, func(a *tAudit, w *tRefundedWallet) {
			a.tracker.wallets.fromWallet.syncStatus = &asset.SyncStatus{}
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, w := newTRefund(t, true)
			first := a.from.refundCoin
			a.tickUntil(t, func() bool { return w.searches.Load() == 1 })
			a.from.contractExpired = true
			a.from.setConfs(first, 0, tt.err)
			if tt.change != nil {
				tt.change(a, w)
			}
			second := encode.RandomBytes(36)
			a.from.refundCoin = second
			a.from.setConfs(second, 0, nil)
			for i := 0; i < 3; i++ {
				a.tick(t)
			}
			proof, want := &a.match.MetaData.Proof, first
			if tt.again {
				want = second
			}
			if !bytes.Equal(proof.RefundCoin, want) || !proof.RefundUnconfirmed {
				t.Errorf("refund %x on record, watched %t, want %x", proof.RefundCoin, proof.RefundUnconfirmed, want)
			}
			if tt.again {
				a.from.setConfs(second, 1, nil)
				a.tick(t)
				if a.tracker.isActive() || !bytes.Equal(proof.RefundCoin, second) {
					t.Errorf("second refund confirmed: active %t, refund %x", a.tracker.isActive(), proof.RefundCoin)
				}
			}
		})
	}
}

// TestSearchWalletNotConnected checks that a search tried while the wallet is not
// connected does not prevent the next one.
func TestSearchWalletNotConnected(t *testing.T) {
	a := newTAudit(t, order.Taker, order.TakerSwapCast)
	w := &tRefundedWallet{TFeeRater: a.tracker.wallets.fromWallet.Wallet.(*TFeeRater), secret: encode.RandomBytes(32), redeemed: make(chan struct{})}
	w.redeem()
	wallet := a.tracker.wallets.fromWallet
	wallet.Wallet = w
	for _, connected := range []bool{false, true} {
		wallet.mtx.Lock()
		wallet.hookedUp = connected
		wallet.mtx.Unlock()
		a.tracker.mtx.Lock()
		a.tracker.findMakersRedemption(a.rig.core.ctx, a.match)
		a.tracker.mtx.Unlock()
	}
	if !a.tickUntil(t, func() bool { return a.to.redeemCounter == 1 }) {
		t.Errorf("not redeemed, %d searches", w.searches.Load())
	}
}

// TestMakersRefundNotWatched checks that a maker's refund ends the match, since
// nobody else has the secret.
func TestMakersRefundNotWatched(t *testing.T) {
	a := newTAudit(t, order.Maker, order.MakerSwapCast)
	a.from.contractExpired = true
	a.from.refundCoin = encode.RandomBytes(36)
	a.tick(t)
	if proof := &a.match.MetaData.Proof; len(proof.RefundCoin) == 0 || proof.RefundUnconfirmed || a.tracker.matchIsActive(a.match) {
		t.Errorf("refund %x, watched %t, active %t", proof.RefundCoin, proof.RefundUnconfirmed, a.tracker.matchIsActive(a.match))
	}
}
