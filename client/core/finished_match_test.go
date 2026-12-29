//go:build !harness && !botlive

package core

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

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
	boltDB.(*bolt.BoltDB).NoSync = true // most of a test's time otherwise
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
		m.activeAsked = time.Now()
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
					oid: {tracker: tracker, msgMatches: []*msgjson.Match{msgMatch}}}, 0)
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

// tCrashDB stores only the first writes, as if the client crashed after them.
type tCrashDB struct {
	db.DB
	writes int
}

func (d *tCrashDB) write(f func() error) error {
	if d.writes == 0 {
		return nil
	}
	d.writes--
	return f()
}

func (d *tCrashDB) UpdateOrderMetaData(oid order.OrderID, md *db.OrderMetaData) error {
	return d.write(func() error { return d.DB.UpdateOrderMetaData(oid, md) })
}

func (d *tCrashDB) UpdateMatch(m *db.MetaMatch) error {
	return d.write(func() error { return d.DB.UpdateMatch(m) })
}

func (d *tCrashDB) UpdateOrderAndMatches(oid order.OrderID, md *db.OrderMetaData, matches []*db.MetaMatch) error {
	return d.write(func() error { return d.DB.UpdateOrderAndMatches(oid, md, matches) })
}

// TestCrashAfterSwap checks that when the client crashes after the first write
// that follows a swap, the swap is on record and no second one goes out.
func TestCrashAfterSwap(t *testing.T) {
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		t.Run(side.String(), func(t *testing.T) {
			status := order.NewlyMatched
			if side == order.Taker {
				status = order.MakerSwapCast
			}
			a := newTAudit(t, side, status)
			a.store(t)
			coinID, _ := a.allowSwap()
			a.from.changeCoin = &tCoin{id: encode.RandomBytes(36), val: dcrBtcLotSize}
			a.tracker.db = &tCrashDB{a.rig.core.db, 1}
			a.rig.core.tick(a.tracker)
			if a.from.swapCounter != 1 {
				t.Fatalf("%d swaps before the crash, want 1", a.from.swapCounter)
			}

			tracker := a.restart(t)
			match := tracker.matches[a.match.MatchID]
			match.checkServerRevoke = false // the server still has it
			if !bytes.Equal(tracker.metaData.ChangeCoin, a.from.changeCoin.ID()) {
				t.Error("the change coin is not on record")
			}
			if proof := &match.MetaData.Proof; !bytes.Equal(proof.MakerSwap, coinID) && !bytes.Equal(proof.TakerSwap, coinID) {
				t.Errorf("the swap is not on record: status %v", match.Status)
			}
			a.rig.core.tick(tracker)
			if a.from.swapCounter != 1 {
				t.Errorf("%d swaps, want 1", a.from.swapCounter)
			}
		})
	}
}

// TestSwapStoredWithoutOrder checks that a swap is on record after a restart
// when the order itself could not be stored: the server's order status, which is
// copied to the order, may be one the database refuses.
func TestSwapStoredWithoutOrder(t *testing.T) {
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		t.Run(side.String(), func(t *testing.T) {
			status := order.NewlyMatched
			if side == order.Taker {
				status = order.MakerSwapCast
			}
			a := newTAudit(t, side, status)
			a.store(t)
			_, contract := a.allowSwap()
			a.from.changeCoin = &tCoin{id: encode.RandomBytes(36), val: dcrBtcLotSize}
			a.tracker.metaData.Status = order.OrderStatusUnknown
			if _, err := a.rig.core.tick(a.tracker); err != nil {
				t.Errorf("the user is told that the swap failed: %v", err)
			}
			if a.from.swapCounter != 1 {
				t.Fatalf("%d swaps, want 1", a.from.swapCounter)
			}
			tracker := a.restart(t)
			if bytes.Equal(tracker.metaData.ChangeCoin, a.from.changeCoin.ID()) {
				t.Error("the order is stored, so the test shows nothing")
			}
			match := tracker.matches[a.match.MatchID]
			if !bytes.Equal(match.MetaData.Proof.ContractData, contract) {
				t.Fatalf("the swap is not on record: status %v", match.Status)
			}
		})
	}
}
