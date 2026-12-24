//go:build !harness && !botlive

package core

import (
	"fmt"
	"testing"

	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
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

// TestRedeemAfterStatusConflict checks that a match status from the server that
// makes no sense does not keep us from redeeming.
func TestRedeemAfterStatusConflict(t *testing.T) {
	for _, side := range []order.MatchSide{order.Taker, order.Maker} {
		t.Run(side.String(), func(t *testing.T) {
			a := newTAudit(t, side, order.TakerSwapCast)
			a.tracker.mtx.Lock()
			a.rig.core.resolveConflictWithServerData(a.rig.dc, a.tracker, a.match, &msgjson.MatchStatusResult{
				MatchID: a.match.MatchID[:], Status: uint8(order.NewlyMatched), Active: true})
			if side == order.Taker {
				a.tracker.processMakersRedemption(a.match, encode.RandomBytes(36), encode.RandomBytes(32))
			}
			a.tracker.mtx.Unlock()
			if !a.match.MetaData.Proof.SelfRevoked {
				t.Error("the match is not revoked")
			}
			a.rig.core.tick(a.tracker)
			if a.to.redeemCounter != 1 {
				t.Errorf("%d redemptions in %v, want 1", a.to.redeemCounter, a.match.Status)
			}
		})
	}
}
