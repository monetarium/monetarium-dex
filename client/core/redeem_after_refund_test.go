//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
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

// searchedAgo dates the last search for the maker's redemption back.
func (a *tAudit) searchedAgo(last time.Duration) {
	a.tracker.mtx.Lock()
	a.match.lastSearch = time.Now().Add(-last)
	a.tracker.mtx.Unlock()
}

// pastMakersLockTime dates the match back to the time since the maker's lock time.
func (a *tAudit) pastMakersLockTime(past time.Duration) {
	stamp := uint64(time.Now().Add(-a.tracker.lockTimeMaker - past).UnixMilli())
	a.match.MetaData.Proof.Auth.MatchStamp, a.match.MetaData.Stamp = stamp, stamp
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
				a.store(t)
				a.tracker = a.restart(t)
				a.match = a.tracker.matches[a.match.MatchID]
			case !tt.stays:
				a.searchedAgo(11 * time.Minute)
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
	notes := a.rig.core.NotificationFeed()
	defer notes.ReturnFeed()
	proof := &a.match.MetaData.Proof
	if a.tracker.changeLocked || len(a.from.returnedCoins) != 1 {
		t.Error("the order's change coin is still locked")
	}
	if weight := a.tracker.settlingWeight(); weight != 0 {
		t.Errorf("the refunded match counts against the trading limit: %d", weight)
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
	a.from.setConfs(a.from.refundCoin, math.MaxUint32, nil) // -1: in conflict with another transaction
	a.tick(t)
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
	for len(notes.C) > 0 {
		if note := <-notes.C; note.Topic() == TopicRefundNotConfirmed {
			t.Errorf("told of a confirmed refund: %s", note.Details())
		}
	}
}

// TestRedemptionAfterConfirmedRefund checks that a search which reports a
// redemption once our refund is confirmed changes nothing.
func TestRedemptionAfterConfirmedRefund(t *testing.T) {
	a, w := newTRefund(t, false)
	a.from.setConfs(a.from.refundCoin, 1, nil)
	if !a.tickUntil(t, func() bool { return !a.match.MetaData.Proof.RefundUnconfirmed }) {
		t.Fatal("the refund is not confirmed")
	}
	before := a.state()
	w.redeem()
	a.tracker.mtx.Lock()
	a.tracker.findMakersRedemption(a.rig.core.ctx, a.match)
	a.tracker.mtx.Unlock()
	if !a.tickUntil(t, func() bool { return a.match.cancelRedemptionSearch == nil }) {
		t.Fatal("the search does not end")
	}
	if after := a.state(); after != before || a.to.redeemCounter != 0 || len(a.match.MetaData.Proof.RefundCoin) == 0 {
		t.Errorf("%d redemptions, the match changed\nfrom %s\nto   %s", a.to.redeemCounter, before, after)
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
	spent := func(a *tAudit, w *tRefundedWallet) { w.spent = true }
	for _, tt := range []struct {
		name string
		past time.Duration // since the maker's lock time
		// how long the wallet has not said that our contract is unspent
		notUnspent time.Duration
		change     func(a *tAudit, w *tRefundedWallet)
		ends       bool
	}{
		{"spent by another refund of ours", day + time.Hour, 21 * time.Minute, spent, true},
		{"spent for a short time", day + time.Hour, 19 * time.Minute, spent, false},
		{"spent, first answer", day + time.Hour, 0, spent, false},
		{"spent, too early", day - time.Hour, 21 * time.Minute, spent, false},
		{"the wallet cannot tell", day + time.Hour, 21 * time.Minute, func(a *tAudit, w *tRefundedWallet) { w.confsErr = errors.New("test error") }, true},
		{"the wallet cannot tell once", day + time.Hour, 0, func(a *tAudit, w *tRefundedWallet) { w.confsErr = errors.New("test error") }, false},
		{"contract unspent", day + time.Hour, 21 * time.Minute, nil, false},
		{"wallet not synced", day + time.Hour, 21 * time.Minute, func(a *tAudit, w *tRefundedWallet) {
			w.spent = true
			a.tracker.wallets.fromWallet.syncStatus = &asset.SyncStatus{}
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, w := newTRefund(t, false)
			a.tickUntil(t, func() bool { return w.searches.Load() == 1 && a.match.cancelRedemptionSearch == nil })
			if tt.change != nil {
				tt.change(a, w)
			}
			a.pastMakersLockTime(tt.past)
			if tt.notUnspent != 0 {
				a.match.notUnspentSince = time.Now().Add(-tt.notUnspent)
			}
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
			if !tt.ends && tt.change == nil && !a.match.notUnspentSince.IsZero() {
				t.Error("the time does not start again after the contract was reported unspent")
			}
		})
	}
}

// TestLateRedemptionFound checks that a tick which sees our contract spent, long
// after the maker's lock time, leaves the search time to read the block.
func TestLateRedemptionFound(t *testing.T) {
	a, w := newTRefund(t, true)
	a.tickUntil(t, func() bool { return w.searches.Load() == 1 })
	a.pastMakersLockTime(48 * time.Hour)
	a.tick(t)
	w.spent = true // the search has not read the block yet
	a.tick(t)
	a.tick(t)
	w.redeem()
	if !a.tickUntil(t, func() bool { return a.to.redeemCounter == 1 }) {
		t.Errorf("not redeemed, watched %t, %s", a.match.MetaData.Proof.RefundUnconfirmed, a.state())
	}
}

// TestOldFailedLookup checks that a failed lookup of our contract, made while the
// wallet did not know the refund, does not count once it knows it again.
func TestOldFailedLookup(t *testing.T) {
	for _, connected := range []bool{true, false} {
		a, w := newTRefund(t, true)
		a.tickUntil(t, func() bool { return w.searches.Load() == 1 })
		a.from.setConfs(a.from.refundCoin, 0, asset.CoinNotFoundError)
		w.confsErr = errors.New("test error")
		a.tick(t)
		if a.match.notUnspentSince.IsZero() {
			t.Fatal("the failed lookup is not noted")
		}
		if connected {
			a.from.setConfs(a.from.refundCoin, 0, nil)
		} else {
			wallet := a.tracker.wallets.fromWallet
			wallet.mtx.Lock()
			wallet.hookedUp = false
			wallet.mtx.Unlock()
		}
		a.tick(t)
		if !a.match.notUnspentSince.IsZero() {
			t.Errorf("the failed lookup still counts, wallet connected: %t", connected)
		}
	}
}

// TestAuditAfterRestart checks that we redeem after our refund and a restart even
// if our wallet cannot find the maker's contract at first, that the user is told
// when that lasts, and that nothing is reported once our refund is confirmed.
func TestAuditAfterRestart(t *testing.T) {
	for _, tt := range []struct {
		name      string
		err       error
		tries     int32 // that fail
		confirmed bool  // our refund, instead of the maker's redemption
		warnings  int
	}{
		{"not found once", asset.CoinNotFoundError, 1, false, 0},
		{"not found for long", asset.CoinNotFoundError, 30, false, 1},
		{"other error for long", errors.New("test error"), 30, false, 1},
		{"refund confirmed", asset.CoinNotFoundError, 1 << 30, true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, w := newTRefund(t, true)
			a.tickUntil(t, func() bool { return w.searches.Load() == 1 })
			a.store(t)
			toWallet := &tLateAuditWallet{TXCWallet: a.to, err: tt.err}
			toWallet.left.Store(tt.tries + 1) // and the one before the search
			a.tracker.wallets.toWallet.Wallet = toWallet
			a.tracker = a.restart(t)
			a.match = a.tracker.matches[a.match.MatchID]
			a.match.counterSwap, a.tracker.readyToTick = nil, false
			if tt.confirmed {
				a.from.setConfs(a.from.refundCoin, 1, nil)
			}
			notes := a.rig.core.NotificationFeed()
			defer notes.ReturnFeed()
			if !a.rig.core.resumeTrade(a.tracker, a.rig.crypter, make(map[uint32]bool), make(assetMap)) {
				t.Fatal("not resumed")
			}
			if tt.confirmed {
				if !a.tickUntil(t, func() bool { return strings.HasPrefix(a.match.swapErr.Error(), "audit error") }) {
					t.Error("still searching")
				}
			} else {
				w.redeem()
				if !a.tickUntil(t, func() bool { return a.to.redeemCounter == 1 }) {
					t.Errorf("not redeemed, %d failures left, swapErr %v, %s", toWallet.left.Load(), a.match.swapErr, a.state())
				}
			}
			var warnings int
			for len(notes.C) > 0 {
				switch topic := (<-notes.C).Topic(); topic {
				case TopicAuditTrouble:
					warnings++
				case TopicMatchRecoveryError:
					t.Errorf("note %s", topic)
				}
			}
			if warnings != tt.warnings {
				t.Errorf("%d warnings, want %d", warnings, tt.warnings)
			}
		})
	}
}

// TestSearchEndsWithMatch checks that the search for the counterparty's contract
// ends when the match does, revoked or not.
func TestSearchEndsWithMatch(t *testing.T) {
	a := newTAudit(t, order.Taker, order.MatchComplete)
	a.match.counterSwap = nil
	a.to.auditErr = asset.CoinNotFoundError
	done := make(chan error, 1)
	go func() {
		_, err := a.tracker.searchAuditInfo(a.match, a.coinID, a.contract, nil)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the search ended before the match: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	a.tracker.mtx.Lock()
	a.match.Status = order.MatchConfirmed
	a.tracker.mtx.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("still searching")
		a.tracker.mtx.Lock()
		a.match.MetaData.Proof.SelfRevoked = true
		a.tracker.mtx.Unlock()
		<-done
	}
}

// TestAuditOfAuditedMatch checks that an audit message for a revoked match whose
// contract is audited already does not start a search that goes on for long.
func TestAuditOfAuditedMatch(t *testing.T) {
	for _, tt := range []struct {
		err   error
		tries int32 // at most
	}{{asset.CoinNotFoundError, 1}, {errors.New("test error"), 25}} {
		a, _ := newTRefund(t, true)
		toWallet := &tLateAuditWallet{TXCWallet: a.to, err: tt.err}
		toWallet.left.Store(1 << 30)
		a.tracker.wallets.toWallet.Wallet = toWallet
		done := make(chan error, 1)
		go func() { done <- a.tracker.auditContract(a.match, encode.RandomBytes(36), encode.RandomBytes(75), nil) }()
		select {
		case <-done:
			if tries := 1<<30 - toWallet.left.Load(); tries > tt.tries {
				t.Errorf("%v: %d tries, want %d", tt.err, tries, tt.tries)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%v: still searching", tt.err)
			toWallet.left.Store(0)
			<-done
		}
	}
}

// tLateAuditWallet fails a number of audits.
type tLateAuditWallet struct {
	*TXCWallet
	err     error
	left    atomic.Int32
	onAudit func(coinID, contract, txData dex.Bytes, rebroadcast bool)
}

func (w *tLateAuditWallet) AuditContract(coinID, contract, txData dex.Bytes, rebroadcast bool) (*asset.AuditInfo, error) {
	if w.onAudit != nil {
		w.onAudit(coinID, contract, txData, rebroadcast)
	}
	if w.left.Add(-1) >= 0 {
		return nil, w.err
	}
	return w.TXCWallet.AuditContract(coinID, contract, txData, rebroadcast)
}

// TestRetryRedeemSoon checks that a failed redeem is tried again soon if we have
// found the maker's redemption without a message of the server.
func TestRetryRedeemSoon(t *testing.T) {
	a := newTAudit(t, order.Taker, order.MakerRedeemed)
	a.to.redeemErr = errors.New("test error")
	a.rig.core.tick(a.tracker) // returns the redeem's error
	if a.match.redeemErrCount != 1 {
		t.Fatalf("%d failed redeems, want 1", a.match.redeemErrCount)
	}
	a.to.redeemErr = nil
	if !a.tickUntil(t, func() bool { return a.to.redeemCounter == 2 }) {
		t.Error("not tried again")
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

// TestRefundAgainFails checks that the first refund stays on record and watched
// when no other one can be made, since it may be mined after all.
func TestRefundAgainFails(t *testing.T) {
	for _, refundErr := range []error{asset.CoinNotFoundError, errors.New("test error")} {
		a, w := newTRefund(t, false)
		first := a.from.refundCoin
		a.tickUntil(t, func() bool { return w.searches.Load() == 1 && a.match.cancelRedemptionSearch == nil })
		a.from.contractExpired = true
		a.from.setConfs(first, 0, asset.CoinNotFoundError)
		a.from.refundErr = refundErr
		a.rig.core.tick(a.tracker) // returns the refund's error
		for i := 0; i < 3; i++ {
			a.tick(t)
			time.Sleep(10 * time.Millisecond)
		}
		proof := &a.match.MetaData.Proof
		if !bytes.Equal(proof.RefundCoin, first) || !proof.RefundUnconfirmed || w.searches.Load() > 2 {
			t.Errorf("%v: refund %x on record, watched %t, %d searches", refundErr, proof.RefundCoin, proof.RefundUnconfirmed, w.searches.Load())
		}
		a.from.setConfs(first, 1, nil)
		a.tick(t)
		if a.tracker.isActive() {
			t.Errorf("%v: still active once the first refund is confirmed", refundErr)
		}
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

// TestMakersRefundNotWatched checks that a maker's refund of a mined swap ends the
// match, since nobody else has the secret.
func TestMakersRefundNotWatched(t *testing.T) {
	a := newTAudit(t, order.Maker, order.MakerSwapCast)
	a.from.contractExpired = true
	a.from.refundCoin = encode.RandomBytes(36)
	a.from.setConfs(dex.Bytes(a.match.MetaData.Proof.MakerSwap), 1, nil)
	feed := a.rig.core.NotificationFeed()
	a.tick(t)
	if note := refundedNote(feed); note == nil || note.Subject() != originLocale[TopicMatchesRefunded].subject.T {
		t.Errorf("note %v", note)
	}
	if proof := &a.match.MetaData.Proof; len(proof.RefundCoin) == 0 || proof.RefundUnconfirmed || a.tracker.matchIsActive(a.match) {
		t.Errorf("refund %x, watched %t, active %t", proof.RefundCoin, proof.RefundUnconfirmed, a.tracker.matchIsActive(a.match))
	}
}
