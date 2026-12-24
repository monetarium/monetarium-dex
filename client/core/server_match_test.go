//go:build !harness && !botlive

package core

import (
	"fmt"
	"testing"

	"decred.org/dcrdex/dex/order"
)

// TestMinConfirmations checks that the counterparty's contract needs at least
// one confirmation, whatever the server's asset config said when ordering.
func TestMinConfirmations(t *testing.T) {
	for _, side := range []order.MatchSide{order.Taker, order.Maker} {
		for confs := range uint32(2) {
			t.Run(fmt.Sprintf("%v/confirmations=%d", side, confs), func(t *testing.T) {
				status := order.MakerSwapCast
				if side == order.Maker {
					status = order.TakerSwapCast
				}
				a := newTAudit(t, side, status)
				a.allowSwap()
				a.tracker.metaData.ToSwapConf = 0
				a.to.setConfs(a.coinID, confs, nil)
				a.rig.core.tick(a.tracker)
				if acted := a.from.swapCounter + a.to.redeemCounter; acted != int(confs) {
					t.Errorf("%d swaps, %d redemptions with %d confirmations", a.from.swapCounter, a.to.redeemCounter, confs)
				}
			})
		}
	}
}
