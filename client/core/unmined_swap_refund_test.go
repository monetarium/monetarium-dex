//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/order"
)

// tUnminedWallet is a wallet whose swap is not mined, unless confs is set.
type tUnminedWallet struct {
	*TFeeRater
	refund    dex.Bytes
	refundErr error // for the refund, once it is sent
	swapErr   error // for the swap as a transaction of the wallet
	confs     uint32
	spent     bool
	confsErr  error
	asked     dex.Bytes // the last swap whose confirmations were asked for
	contract  dex.Bytes
	since     time.Time
	limit     time.Duration
	refunds   int
}

func (w *tUnminedWallet) RegFeeConfirmations(_ context.Context, coinID dex.Bytes) (uint32, error) {
	if bytes.Equal(coinID, w.refund) {
		return 0, w.refundErr
	}
	return w.confs, w.swapErr
}

func (w *tUnminedWallet) SwapConfirmations(ctx context.Context, coinID, contract dex.Bytes, since time.Time) (uint32, bool, error) {
	w.asked, w.contract, w.since, w.limit = coinID, contract, since, 0
	if end, is := ctx.Deadline(); is {
		w.limit = time.Until(end)
	}
	return w.confs, w.spent, w.confsErr
}

func (w *tUnminedWallet) Refund(coinID, contract dex.Bytes, feeRate uint64) (dex.Bytes, error) {
	w.refunds++
	return w.TFeeRater.Refund(coinID, contract, feeRate)
}

// askedFor is whether the last question was for the match's swap, since its time, and
// had a limit of its own.
func (w *tUnminedWallet) askedFor(m *matchTracker) bool {
	return bytes.Equal(w.asked, m.ourSwap()) && bytes.Equal(w.contract, m.MetaData.Proof.ContractData) &&
		w.since.UnixMilli() == int64(m.MetaData.Stamp) && w.limit > 30*time.Second && w.limit <= 40*time.Second
}

// refundedNote is the last note of a refund, or nil.
func refundedNote(feed *NoteFeed) (note Notification) {
	for len(feed.C) > 0 {
		if n := <-feed.C; n.Topic() == TopicMatchesRefunded {
			note = n
		}
	}
	return note
}

func newTUnmined(t *testing.T, side order.MatchSide) (*tAudit, *tUnminedWallet) {
	t.Helper()
	status := order.TakerSwapCast
	if side == order.Maker {
		status = order.MakerSwapCast
	}
	a := newTAudit(t, side, status)
	a.from.contractExpired, a.from.refundCoin = true, encode.RandomBytes(36)
	w := &tUnminedWallet{TFeeRater: a.tracker.wallets.fromWallet.Wallet.(*TFeeRater), refund: a.from.refundCoin}
	a.tracker.wallets.fromWallet.Wallet = w
	a.tracker.metaData.Status = order.OrderStatusExecuted
	return a, w
}

// TestRefundOnUnminedSwap checks a refund that was sent on top of a swap that is not
// mined: the user is told that it is sent, not that it is done, and it is watched
// for both roles until it is confirmed or for a day after the maker's lock time.
func TestRefundOnUnminedSwap(t *testing.T) {
	const day = 24 * time.Hour
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		sent := func(t *testing.T) (*tAudit, *tUnminedWallet) {
			a, w := newTUnmined(t, side)
			feed := a.rig.core.NotificationFeed()
			defer feed.ReturnFeed()
			boltDB := a.store(t)
			a.tick(t)
			note := refundedNote(feed)
			if !a.match.MetaData.Proof.RefundUnconfirmed || !a.tracker.isActive() || note == nil || note.Subject() != originLocale[TopicRefundSent].subject.T {
				t.Fatalf("watched %t, active %t, note %v", a.match.MetaData.Proof.RefundUnconfirmed, a.tracker.isActive(), note)
			}
			ui := a.tracker.wallets.fromWallet.Info().UnitInfo
			_, details := a.rig.core.formatDetails(TopicRefundSent, ui.ConventionalString(a.match.Quantity),
				ui.Conventional.Unit, makeOrderToken(a.tracker.token()))
			if note.Severity() != db.WarningLevel || note.Details() != details {
				t.Errorf("severity %v, details %q, want %q", note.Severity(), note.Details(), details)
			}
			if stored := a.stored(t, boltDB, a.match.MatchID).MetaData.Proof; !stored.RefundUnconfirmed || len(stored.RefundCoin) == 0 {
				t.Errorf("stored as refund %s, watched %t", stored.RefundCoin, stored.RefundUnconfirmed)
			}
			return a, w
		}
		t.Run(side.String()+", never mined", func(t *testing.T) {
			a, w := sent(t)
			for _, tt := range []struct {
				past, seen time.Duration
				ends       bool
			}{{day - time.Minute, 21 * time.Minute, false}, {day + time.Minute, 0, false}, {day + time.Minute, 21 * time.Minute, true}} {
				a.pastMakersLockTime(tt.past)
				a.match.notUnspentSince = time.Time{}
				if tt.seen != 0 {
					a.match.notUnspentSince = time.Now().Add(-tt.seen)
				}
				a.tick(t)
				if a.tracker.isActive() == tt.ends {
					t.Fatalf("%s after the maker's lock time, not unspent for %s: ended %t", tt.past, tt.seen, !tt.ends)
				}
			}
			if !bytes.Equal(w.asked, a.match.ourSwap()) || w.refunds != 1 {
				t.Errorf("asked for %s, not our swap %s; %d refunds", w.asked, a.match.ourSwap(), w.refunds)
			}
		})
		t.Run(side.String()+", refund lost, swap mined", func(t *testing.T) {
			a, w := sent(t)
			w.refundErr = asset.CoinNotFoundError
			a.tick(t)
			if w.refunds != 1 {
				t.Fatalf("%d refunds before the swap is mined", w.refunds)
			}
			w.confs = 1
			feed := a.rig.core.NotificationFeed()
			defer feed.ReturnFeed()
			a.tick(t)
			if note := refundedNote(feed); note == nil || note.Subject() != originLocale[TopicMatchesRefunded].subject.T {
				t.Errorf("note of the second refund: %v", note)
			}
			// A maker's refund of a mined swap has nothing to lose to.
			if w.refunds != 2 || a.tracker.isActive() != (side == order.Taker) {
				t.Fatalf("%d refunds, active %t, once the swap is mined", w.refunds, a.tracker.isActive())
			}
		})
	}
	for what, change := range map[string]func(w *tUnminedWallet){
		"cannot tell about": func(w *tUnminedWallet) { w.confsErr = tErr },
		"says conflicts":    func(w *tUnminedWallet) { w.confs = math.MaxUint32 },
	} {
		t.Run("a maker's swap that the wallet "+what, func(t *testing.T) {
			a, w := newTUnmined(t, order.Maker)
			change(w)
			a.tick(t)
			if !a.match.MetaData.Proof.RefundUnconfirmed || !w.askedFor(a.match) {
				t.Errorf("watched %t, asked for the swap %t", a.match.MetaData.Proof.RefundUnconfirmed, w.askedFor(a.match))
			}
		})
	}
	t.Run("a maker's second refund not found", func(t *testing.T) {
		a, w := newTUnmined(t, order.Maker)
		a.tick(t)
		w.refundErr, w.confs, a.from.refundErr = asset.CoinNotFoundError, 1, asset.CoinNotFoundError
		feed := a.rig.core.NotificationFeed()
		a.tick(t)
		if _, failed, _ := refundNotes(feed); w.refunds != 2 || failed != 0 || !a.match.MetaData.Proof.RefundUnconfirmed || a.match.tickGovernor == nil {
			t.Errorf("%d refunds, %d notes of a failed one, watched %t, waits %t", w.refunds, failed,
				a.match.MetaData.Proof.RefundUnconfirmed, a.match.tickGovernor != nil)
		}
	})
	t.Run("a maker does not look for a redemption", func(t *testing.T) {
		a, _ := newTUnmined(t, order.Maker)
		a.tick(t)
		a.tick(t)
		if !a.match.lastSearch.IsZero() {
			t.Error("searched")
		}
	})
}

// TestSwapNeverMined checks when a match ends whose swap the wallet does not have.
func TestSwapNeverMined(t *testing.T) {
	notInitiated := errors.Join(errors.New("test error"), asset.ErrSwapNotInitiated)
	for _, tt := range []struct {
		name   string
		early  bool
		change func(a *tAudit, w *tUnminedWallet)
		ends   bool
	}{
		{name: "not on chain", ends: true},
		{name: "not found on chain", change: func(_ *tAudit, w *tUnminedWallet) { w.confsErr = notInitiated }, ends: true},
		{name: "conflicts", change: func(_ *tAudit, w *tUnminedWallet) { w.confs = math.MaxUint32 }, ends: true},
		{name: "too early", early: true},
		{name: "not synced", change: func(a *tAudit, _ *tUnminedWallet) { a.tracker.wallets.fromWallet.syncStatus.Synced = false }},
		{name: "mined", change: func(_ *tAudit, w *tUnminedWallet) { w.confs = 1 }},
		{name: "spent", change: func(_ *tAudit, w *tUnminedWallet) { w.spent = true }},
		{name: "maybe spent, over RPC", change: func(_ *tAudit, w *tUnminedWallet) { w.confsErr = asset.CoinNotFoundError }},
		{name: "chain not read", change: func(_ *tAudit, w *tUnminedWallet) { w.confsErr = tErr }},
		{name: "the wallet has it", change: func(_ *tAudit, w *tUnminedWallet) { w.swapErr = nil }},
		{name: "wallet not read", change: func(_ *tAudit, w *tUnminedWallet) { w.swapErr = tErr }},
	} {
		for _, side := range []order.MatchSide{order.Maker, order.Taker} {
			t.Run(tt.name+", "+strings.ToLower(side.String()), func(t *testing.T) {
				a, w := newTUnmined(t, side)
				a.from.refundErr, w.swapErr = asset.CoinNotFoundError, asset.CoinNotFoundError
				if tt.change != nil {
					tt.change(a, w)
				}
				past := unsentSwapWait + time.Minute
				if tt.early {
					past = unsentSwapWait - time.Minute
				}
				lockTime := a.tracker.lockTimeTaker
				if side == order.Maker {
					lockTime = a.tracker.lockTimeMaker
				}
				a.matchedAgo(lockTime + past)
				var canceled bool
				a.match.cancelRedemptionSearch = func() { canceled = true }
				a.rig.core.tick(a.tracker) // returns the maker's refund error
				if w.refunds != 1 {
					t.Fatalf("%d attempts to refund", w.refunds)
				}
				if ended := a.match.Status == order.MatchConfirmed; ended != tt.ends || a.tracker.isActive() == tt.ends || canceled != tt.ends {
					t.Errorf("ended %t, active %t, search canceled %t, want %t", ended, a.tracker.isActive(), canceled, tt.ends)
				}
				if tt.ends && !w.askedFor(a.match) {
					t.Errorf("asked for swap %s, contract %s, since %s, in %s", w.asked, w.contract, w.since, w.limit)
				}
			})
		}
	}
}

// TestRefundNotFoundNote checks that the user is told once that a maker's swap is not
// found, not at each attempt to refund it.
func TestRefundNotFoundNote(t *testing.T) {
	a, w := newTUnmined(t, order.Maker)
	feed := a.rig.core.NotificationFeed()
	try := func(err error, want int) {
		t.Helper()
		a.from.refundErr = err
		a.tryAgain(t)
		if _, failed, _ := refundNotes(feed); failed != want {
			t.Errorf("attempt %d (%v): %d notes, want %d", w.refunds, err, failed, want)
		}
	}
	try(asset.CoinNotFoundError, 1)
	try(asset.CoinNotFoundError, 0)
	try(tErr, 1)
	try(asset.CoinNotFoundError, 1)
	if w.refunds != 4 {
		t.Errorf("%d attempts", w.refunds)
	}
}
