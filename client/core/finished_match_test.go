//go:build !harness && !botlive

package core

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/client/db/bolt"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
)

// store puts the order and its match in a new match database.
func (a *tAudit) store(t *testing.T) db.DB {
	t.Helper()
	boltDB, err := bolt.NewDB(filepath.Join(t.TempDir(), "db"), tLogger)
	if err != nil {
		t.Fatal(err)
	}
	a.tracker.metaData.Proof.DEXSig = encode.RandomBytes(73)
	if err := boltDB.UpdateOrder(&db.MetaOrder{MetaData: a.tracker.metaData, Order: a.tracker.Order}); err != nil {
		t.Fatal(err)
	}
	if err := boltDB.UpdateMatch(&a.match.MetaMatch); err != nil {
		t.Fatal(err)
	}
	a.rig.core.db, a.tracker.db = boltDB, boltDB
	return boltDB
}

// restart loads the order from the database, with the wallets and the coins as
// resumeTrades sets them.
func (a *tAudit) restart(t *testing.T) *trackedTrade {
	t.Helper()
	trackers, err := a.rig.core.dbTrackers(a.rig.dc)
	if err != nil {
		t.Fatal(err)
	}
	tracker := trackers[a.tracker.ID()]
	if tracker == nil {
		t.Fatal("the order is not loaded")
	}
	tracker.wallets, tracker.coins, tracker.change = a.tracker.wallets, a.tracker.coins, a.tracker.change
	tracker.changeLocked, tracker.readyToTick = true, true
	for _, m := range tracker.matches {
		m.counterSwap = a.to.auditInfo
	}
	a.rig.dc.trades = trackers
	return tracker
}

// TestMatchOnRecordAfterRestart checks that a match whose swap was never
// acknowledged by the server is still known after a restart: when the server
// lists it, it is not made new, its record is kept and no second swap goes out.
func TestMatchOnRecordAfterRestart(t *testing.T) {
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		for _, status := range []order.MatchStatus{order.TakerSwapCast, order.MakerRedeemed, order.MatchComplete, order.MatchConfirmed} {
			t.Run(fmt.Sprintf("%v/%v", side, status), func(t *testing.T) {
				a := newTAudit(t, side, status)
				a.allowSwap()
				a.match.MetaData.Proof.Auth.InitSig = nil
				oid, mid := a.tracker.ID(), a.match.MatchID

				boltDB := a.store(t)
				records := func() (s []string) {
					matches, err := boltDB.MatchesForOrder(oid, false)
					if err != nil {
						t.Fatal(err)
					}
					for _, m := range matches {
						p := &m.MetaData.Proof
						s = append(s, fmt.Sprintf("%v, swaps %.4x %.4x, contract %.4x", m.Status, []byte(p.MakerSwap), []byte(p.TakerSwap), p.ContractData))
					}
					return s
				}
				before := records()

				tracker := a.restart(t)

				// The server's list on connect, handled as in authDEX.
				msgMatch := &msgjson.Match{OrderID: oid[:], MatchID: mid[:], Quantity: a.match.Quantity, Rate: a.match.Rate,
					Address: a.match.Address, Side: uint8(side), Status: uint8(status), ServerTime: a.match.MetaData.Stamp,
					FeeRateBase: tMaxFeeRate}
				exceptions, _ := a.rig.dc.compareServerMatches(map[order.OrderID]*serverMatches{
					oid: {tracker: tracker, msgMatches: []*msgjson.Match{msgMatch}}})
				if discreps := exceptions[oid]; discreps != nil {
					t.Errorf("%d matches unknown, %d missing", len(discreps.extra), len(discreps.missing))
					tracker.mtx.Lock()
					err := tracker.negotiate(discreps.extra)
					tracker.mtx.Unlock()
					if err != nil {
						t.Errorf("negotiate error: %v", err)
					}
				}
				if after := records(); !slices.Equal(after, before) {
					t.Errorf("the match's records changed\nfrom %q\nto   %q", before, after)
				}
				a.rig.core.tick(tracker)
				if a.from.swapCounter != 0 {
					t.Errorf("%d more swaps sent", a.from.swapCounter)
				}
			})
		}
	}
}

// TestCancelMatchRecords checks that the matches of a cancel order, which have
// no swap, are still not loaded with the order's trade matches.
func TestCancelMatchRecords(t *testing.T) {
	a := newTAudit(t, order.Maker, order.MakerSwapCast)
	boltDB, err := bolt.NewDB(filepath.Join(t.TempDir(), "db"), tLogger)
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"", ordertest.RandomAddress()} { // older records have the maker's address
		cancel := *a.match.UserMatch
		cancel.MatchID, cancel.Address, cancel.Status = ordertest.RandomMatchID(), addr, order.MatchComplete
		md := *a.match.MetaData
		md.Proof = db.MatchProof{Auth: db.MatchAuth{MatchSig: encode.RandomBytes(73), MatchStamp: md.Stamp}}
		if db.MatchIsActive(&cancel, &md.Proof) {
			t.Errorf("a cancel match with address %q is active", addr)
		}
		if err := boltDB.UpdateMatch(&db.MetaMatch{MetaData: &md, UserMatch: &cancel}); err != nil {
			t.Fatal(err)
		}
	}
	for _, exclude := range []bool{false, true} {
		matches, err := boltDB.MatchesForOrder(a.tracker.ID(), exclude)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{false: 2, true: 0}[exclude]; len(matches) != want {
			t.Errorf("exclude cancels %t: %d matches, want %d", exclude, len(matches), want)
		}
	}
}
