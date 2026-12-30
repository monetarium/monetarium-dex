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

// TestRevokedMatchAccount checks that a new account wallet is not asked to return what
// the old one had reserved for an order without more swaps: it would take that from
// what another order has.
func TestRevokedMatchAccount(t *testing.T) {
	for _, account := range []bool{true, false} {
		a := newTAudit(t, order.Maker, order.NewlyMatched)
		a.addOurMatch(t, order.Maker, a.store(t)).Status = order.MakerSwapCast // so that the order is not left out
		a.tracker.metaData.Status, a.match.MetaData.Proof.ServerRevoked = order.OrderStatusExecuted, true
		a.tracker.change, a.tracker.changeLocked = nil, false
		a.tracker.coins, a.tracker.coinsLocked = map[string]asset.Coin{"": &tCoin{id: encode.RandomBytes(36)}}, true
		wallet := a.tracker.wallets.fromWallet
		if account {
			wallet.traits |= asset.WalletTraitAccountLocker
		}
		a.from.returnedCoins = nil
		a.rig.core.reReserveFunding(wallet)
		if returned := len(a.from.returnedCoins) != 0; returned == account || a.tracker.hasFundingCoins() {
			t.Errorf("account %t: returned %t, the order has coins: %t", account, returned, a.tracker.hasFundingCoins())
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
		feed := a.rig.core.NotificationFeed()
		a.tryAgain(t)
		if refunded, failed, _ := refundNotes(feed); refunded != 0 || failed != tt.want {
			t.Errorf("%s: %d notes of a refund, %d of a failed one, want 0 and %d", tt.name, refunded, failed, tt.want)
		}
		if tt.err == nil && a.match.nextRefund.IsZero() {
			t.Errorf("%s: no refund was tried", tt.name)
		}
		feed.ReturnFeed()
	}
}
