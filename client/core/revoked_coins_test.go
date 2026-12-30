//go:build !harness && !botlive

package core

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/order"
)

// TestRevokedMatchCoins checks that a revoked match without a swap of ours does not
// ask for the order's coins again after a restart, or when the wallet is configured
// again. The coin was returned at the revocation, and may pay for another order by
// then, whose coin it would unlock at this order's end.
func TestRevokedMatchCoins(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		for _, restart := range []bool{true, false} {
			for _, revoked := range []bool{true, false} {
				for _, away := range []bool{false, true} { // the wallet, at the revocation
					if away && (restart || !revoked) {
						continue
					}
					t.Run(fmt.Sprintf("restart=%t/revoked=%t/away=%t", restart, revoked, away), func(t *testing.T) {
						a, w, boltDB := newTNetAudit(t, side)
						a.inits()
						other := a.addOurMatch(t, side, boltDB)
						other.swapErr = errors.New("test error") // it does not swap with the first
						a.rig.core.tick(a.tracker)
						if len(w.txs) != 1 || len(w.txs[0].coinIDs) != 1 {
							t.Fatal("not one swap sent")
						}
						other.swapErr = nil
						a.tracker.metaData.Status = order.OrderStatusExecuted
						if err := boltDB.UpdateOrder(a.tracker.metaOrder()); err != nil {
							t.Fatal(err)
						}
						change := w.txs[0].change.ID().String()
						if !w.locked[change] {
							t.Fatal("the change is not kept for the other match")
						}
						wallet := a.tracker.wallets.fromWallet
						wallet.hookedUp = !away
						if revoked {
							if err := a.revokeMatch(other.MatchID, false); err != nil {
								t.Fatal(err)
							}
						}
						wallet.hookedUp = true
						if w.locked[change] == (revoked && !away) {
							t.Fatalf("change locked after the revocation: %t", w.locked[change])
						}
						if !away {
							w.locked[change] = true // by another order
						}
						if restart {
							a.restartOrder(t)
						} else {
							a.rig.core.reReserveFunding(wallet)
						}
						if a.tracker.hasFundingCoins() == revoked {
							t.Fatalf("the order has coins: %t", revoked)
						}
						if away {
							if w.locked[change] {
								t.Fatal("the change stays locked")
							}
							return
						}
						a.tracker.returnCoins() // as at the order's end
						if w.locked[change] != revoked {
							t.Fatalf("the other order's coin is locked: %t", w.locked[change])
						}
					})
				}
			}
		}
	})
}

// TestRevokedMatchAccount checks what a wallet that is configured again is asked for
// an order without more swaps. A new account wallet is not asked to return what the
// old one had reserved: it would take that from what another order has. The order's
// other wallet has nothing to do with its coins, and sendUnsentSwaps gets a change
// that is looked for. An order that may still swap keeps its coins when the wallet
// does not find them.
func TestRevokedMatchAccount(t *testing.T) {
	for _, tt := range []struct {
		name                           string
		account, change, other, sought bool
		live                           bool // booked, and the wallet does not find the coins
		returned, held                 bool
	}{
		{name: "coins", returned: true},
		{name: "change", change: true, returned: true},
		{name: "account", account: true},
		{name: "account, change", account: true, change: true},
		{name: "the other wallet", other: true, held: true},
		{name: "change looked for", sought: true, held: true},
		{name: "a live order", live: true, held: true},
	} {
		a := newTAudit(t, order.Maker, order.NewlyMatched)
		a.addOurMatch(t, order.Maker, a.store(t)).Status = order.MakerSwapCast // so that the order is not left out
		tr, coin := a.tracker, &tCoin{id: encode.RandomBytes(36)}
		tr.metaData.Status, a.match.MetaData.Proof.ServerRevoked = order.OrderStatusExecuted, true
		tr.change, tr.changeLocked = nil, false
		tr.coins, tr.coinsLocked, tr.changeSought = map[string]asset.Coin{"": coin}, !tt.change, tt.sought
		if tt.change {
			tr.change, tr.changeLocked = coin, true
		}
		if tt.live {
			tr.metaData.Status, a.from.fundingCoinErr = order.OrderStatusBooked, tErr
		}
		wallet := tr.wallets.fromWallet
		if tt.other {
			wallet = tr.wallets.toWallet
		}
		if tt.account {
			wallet.traits |= asset.WalletTraitAccountLocker
		}
		a.from.returnedCoins = nil
		a.rig.core.reReserveFunding(wallet)
		if returned := len(a.from.returnedCoins) != 0; returned != tt.returned || (tr.coinsLocked || tr.changeLocked) != tt.held {
			t.Errorf("%s: returned %t, coins held %t, change held %t", tt.name, returned, tr.coinsLocked, tr.changeLocked)
		}
	}
}

// TestUnsentSwapNoRefundNote checks that a maker's swap that never got out gives no
// note of a failed refund. A wallet that is not synced cannot tell, and for a swap
// that was sent, or after another error, the note is right.
func TestUnsentSwapNoRefundNote(t *testing.T) {
	for _, tt := range []struct {
		name           string
		sent, unsynced bool
		err            error // of the refund, instead of not found
		want           int
	}{
		{name: "never got out"},
		{name: "wallet not synced", unsynced: true, want: 1},
		{name: "sent", sent: true, want: 1},
		{name: "another error", err: tErr, want: 1},
	} {
		a, w, _ := newTNetAudit(t, order.Maker)
		w.set(false, false, errors.New("test error"))
		a.rig.core.tick(a.tracker)
		if !a.match.swapUnsent() {
			t.Fatalf("%s: the swap is not on record as unsent", tt.name)
		}
		a.matchedAgo(a.tracker.lockTimeMaker + time.Minute)
		w.contractExpired, w.refundErr = true, tt.err
		if tt.sent {
			a.match.MetaData.Proof.UnsentSwap = nil
		}
		a.tracker.wallets.fromWallet.syncStatus.Synced = !tt.unsynced
		a.match.spentSince = time.Now() // as if it was seen spent before
		feed := a.rig.core.NotificationFeed()
		a.tryAgain(t)
		if refunded, failed, _ := refundNotes(feed); refunded != 0 || failed != tt.want {
			t.Errorf("%s: %d notes of a refund, %d of a failed one, want 0 and %d", tt.name, refunded, failed, tt.want)
		}
		if tt.err == nil && a.match.nextRefund.IsZero() {
			t.Errorf("%s: no refund was tried", tt.name)
		}
		if waits := a.match.tickGovernor != nil; !waits || !a.match.spentSince.IsZero() {
			t.Errorf("%s: waits for the next try %t, spent since %v", tt.name, waits, a.match.spentSince)
		}
		feed.ReturnFeed()
	}
}
