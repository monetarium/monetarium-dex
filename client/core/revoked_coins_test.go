//go:build !harness && !botlive

package core

import (
	"errors"
	"fmt"
	"testing"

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
