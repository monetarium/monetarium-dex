//go:build !harness && !botlive

package core

import (
	"fmt"
	"testing"
	"time"

	"decred.org/dcrdex/client/comms"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
)

// answerConnect has the server answer the next login with an error, or with a
// list that has the match or not. The trade ticks before the answer gets here.
func (a *tAudit) answerConnect(t *testing.T, refused, listed bool) {
	var rpcErr *msgjson.Error
	if refused {
		rpcErr = msgjson.NewError(1, "test error")
	}
	var matches []*msgjson.Match
	oid := a.tracker.ID()
	if listed {
		m := a.match
		matches = []*msgjson.Match{{OrderID: oid[:], MatchID: m.MatchID[:], Quantity: m.Quantity, Rate: m.Rate,
			Address: m.Address, Side: uint8(m.Side), Status: uint8(m.Status), ServerTime: m.MetaData.Stamp,
			FeeRateBase: tMaxFeeRate}}
	}
	ws := a.rig.ws
	a.rig.queueConnect(rpcErr, matches, []*msgjson.OrderStatus{{ID: oid[:], Status: uint16(order.OrderStatusBooked)}})
	ws.mtx.Lock()
	defer ws.mtx.Unlock()
	handlers := ws.handlers[msgjson.ConnectRoute]
	answer := handlers[len(handlers)-1]
	handlers[len(handlers)-1] = func(msg *msgjson.Message, f msgFunc) error {
		go func() {
			swaps := a.from.swapCounter
			a.tick(t)
			if a.from.swapCounter != swaps {
				t.Error("swapped before the server's answer")
			}
			answer(msg, f)
		}()
		return nil
	}
}

// reconnect brings the lost connection back, up to the end of the login.
func (a *tAudit) reconnect(t *testing.T, refused, listed bool) {
	t.Helper()
	a.rig.queueConfig()
	a.answerConnect(t, refused, listed)
	a.rig.core.handleConnectEvent(a.rig.dc, comms.Connected)
	a.rig.core.handleReconnect(tDexHost)
}

func (a *tAudit) checkSwap(t *testing.T, when string, swaps int, revoked bool) {
	t.Helper()
	a.tick(t)
	if a.from.swapCounter != swaps || a.match.MetaData.Proof.IsRevoked() != revoked {
		t.Fatalf("%s: %d swaps, want %d; want revoked %t: %s", when, a.from.swapCounter, swaps, revoked, a.state())
	}
}

// TestNoSwapBeforeLogin checks that after a lost connection or a restart no swap
// goes out until a login has shown that the server still has the match: it may
// have been revoked meanwhile. The match is swapped if the server lists it, and
// revoked if not. The taker's audit of the maker's contract passes while the
// server is away.
func TestNoSwapBeforeLogin(t *testing.T) {
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		for _, restart := range []bool{false, true} {
			for _, listed := range []bool{true, false} {
				for _, refused := range []bool{false, true} { // the first login
					t.Run(fmt.Sprintf("%v/restart=%t/listed=%t/refused=%t", side, restart, listed, refused), func(t *testing.T) {
						a := newTAudit(t, side, order.NewlyMatched)
						a.allowSwap()
						login := func(refused bool) { a.reconnect(t, refused, listed) }
						if restart {
							a.store(t)
							a.tracker = a.restart(t)
							a.match = a.tracker.matches[a.match.MatchID]
							a.match.counterSwap = nil
							login = func(refused bool) {
								a.answerConnect(t, refused, listed)
								a.rig.core.initializeDEXConnection(a.rig.dc, a.rig.crypter)
							}
						} else {
							a.rig.core.handleConnectEvent(a.rig.dc, comms.Disconnected)
						}
						if side == order.Taker {
							a.audit(t, false)
							if a.match.Status != order.MakerSwapCast {
								t.Fatalf("the audit does not pass: %s", a.state())
							}
						}
						a.checkSwap(t, "before the login", 0, false)
						if refused {
							login(true)
							a.checkSwap(t, "after a refused login", 0, false)
						}
						login(false)
						if listed {
							a.checkSwap(t, "listed", 1, false)
						} else {
							a.checkSwap(t, "not listed", 0, true)
						}
					})
				}
			}
		}
	}
}

// TestNoSwapForMatchMadeWhileAway checks that a match whose message is handled
// after the connection is lost waits for the login too.
func TestNoSwapForMatchMadeWhileAway(t *testing.T) {
	for _, listed := range []bool{true, false} {
		t.Run(fmt.Sprintf("listed=%t", listed), func(t *testing.T) {
			a := newTAudit(t, order.Maker, order.NewlyMatched)
			a.allowSwap()
			m, oid := a.match, a.tracker.ID()
			delete(a.tracker.matches, m.MatchID)
			a.rig.core.handleConnectEvent(a.rig.dc, comms.Disconnected)
			if err := takeMatches(a, true, &msgjson.Match{OrderID: oid[:], MatchID: m.MatchID[:], Quantity: m.Quantity,
				Rate: m.Rate, Address: m.Address, Side: uint8(m.Side), ServerTime: m.MetaData.Stamp, FeeRateBase: tMaxFeeRate}); err != nil {
				t.Fatal(err)
			}
			a.match = a.tracker.matches[m.MatchID]
			a.reconnect(t, true, false)
			a.checkSwap(t, "after a refused login", 0, false)
			a.reconnect(t, false, listed)
			if listed {
				a.checkSwap(t, "listed", 1, false)
			} else {
				a.checkSwap(t, "not listed", 0, true)
			}
		})
	}
}

// TestGiveUpMatchBeforeLogin checks that a match which waits for a login is
// still given up once it is too late for its swap.
func TestGiveUpMatchBeforeLogin(t *testing.T) {
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		t.Run(side.String(), func(t *testing.T) {
			a := newTAudit(t, side, order.NewlyMatched)
			if side == order.Taker {
				a.audit(t, false)
			}
			a.rig.core.handleConnectEvent(a.rig.dc, comms.Disconnected)
			a.reconnect(t, true, false)
			a.checkSwap(t, "in time", 0, false)
			stamp := uint64(time.Now().Add(-a.tracker.lockTimeTaker).UnixMilli())
			a.match.MetaData.Proof.Auth.MatchStamp = stamp
			a.checkSwap(t, "too late", 0, true)
		})
	}
}

// TestNoSwapWhenConnectionLostMeanwhile checks that a swap which the tick has
// found ready does not go out if the connection was lost before it is sent.
func TestNoSwapWhenConnectionLostMeanwhile(t *testing.T) {
	a := newTAudit(t, order.Maker, order.NewlyMatched)
	a.allowSwap()
	a.rig.core.handleConnectEvent(a.rig.dc, comms.Disconnected)
	a.rig.core.handleConnectEvent(a.rig.dc, comms.Connected)
	a.tracker.mtx.Lock()
	err := a.rig.core.swapMatches(a.tracker, []*matchTracker{a.match})
	a.tracker.mtx.Unlock()
	if err == nil || a.from.swapCounter != 0 {
		t.Fatalf("%d swaps, error %v", a.from.swapCounter, err)
	}
}
