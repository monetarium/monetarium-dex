//go:build !harness && !botlive

package core

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/comms"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
)

// answerConnect has the server answer the next login with an error, or with a
// list that has the match or not. The trade ticks before the answer gets here,
// and what else is to happen before it happens then.
func (a *tAudit) answerConnect(t *testing.T, refused, listed bool, before ...func()) {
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
			for _, f := range before {
				f()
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
// server is away, or before that.
func TestNoSwapBeforeLogin(t *testing.T) {
	for _, name := range []string{"Maker", "Taker", "Taker audited before"} {
		side, auditedBefore := order.Taker, name == "Taker audited before"
		if name == "Maker" {
			side = order.Maker
		}
		for _, restart := range []bool{false, true} {
			for _, listed := range []bool{true, false} {
				for _, refused := range []bool{false, true} { // the first login
					t.Run(fmt.Sprintf("%s/restart=%t/listed=%t/refused=%t", name, restart, listed, refused), func(t *testing.T) {
						a := newTAudit(t, side, order.NewlyMatched)
						a.allowSwap()
						if auditedBefore {
							a.audit(t, false)
						}
						login := func(refused bool) { a.reconnect(t, refused, listed) }
						if restart {
							a.store(t)
							a.tracker = a.restart(t)
							a.match = a.tracker.matches[a.match.MatchID]
							if !auditedBefore {
								a.match.counterSwap = nil
							}
							login = func(refused bool) {
								a.answerConnect(t, refused, listed)
								a.rig.core.initializeDEXConnection(a.rig.dc, a.rig.crypter)
							}
						} else {
							a.rig.core.handleConnectEvent(a.rig.dc, comms.Disconnected)
						}
						if side == order.Taker {
							if !auditedBefore {
								a.audit(t, false)
							}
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

// tLoginFailsConn is a server connection whose first login times out and whose
// second one meets an internal error of the server, or the other way round.
type tLoginFailsConn struct {
	*TWebsocket
	errorFirst bool
	logins     atomic.Int32
}

func (conn *tLoginFailsConn) RequestWithTimeout(msg *msgjson.Message, f func(*msgjson.Message), timeout time.Duration, expire func()) error {
	if msg.Route == msgjson.ConnectRoute {
		if n := conn.logins.Add(1); n <= 2 {
			if (n == 1) != conn.errorFirst {
				expire()
				return nil
			}
			resp, _ := msgjson.NewResponse(msg.ID, nil, msgjson.NewError(msgjson.RPCInternalError, "DB error"))
			f(resp)
			return nil
		}
	}
	return conn.TWebsocket.RequestWithTimeout(msg, f, timeout, expire)
}

// TestSwapAfterFailedLogin checks that a login that times out or meets an
// internal error of the server is made again while the connection stays up: the
// server may count us as logged in and wait for the swap, which waits for the
// answer.
func TestSwapAfterFailedLogin(t *testing.T) {
	defer func(d time.Duration) { configRetryDelay = d }(configRetryDelay)
	configRetryDelay = 10 * time.Millisecond
	for _, atLogin := range []bool{false, true} {
		for _, errorFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("at login=%t/error first=%t", atLogin, errorFirst), func(t *testing.T) {
				a := newTAudit(t, order.Maker, order.NewlyMatched)
				a.allowSwap()
				conn := &tLoginFailsConn{TWebsocket: a.rig.ws, errorFirst: errorFirst}
				a.rig.dc.WsConn = conn
				a.rig.core.handleConnectEvent(a.rig.dc, comms.Disconnected)
				a.rig.queueConfig() // for the second and the third login
				a.rig.queueConfig()
				if atLogin {
					a.answerConnect(t, false, true)
					a.rig.core.handleConnectEvent(a.rig.dc, comms.Connected)
					a.rig.core.initializeDEXConnection(a.rig.dc, a.rig.crypter)
				} else {
					a.reconnect(t, false, true)
				}
				if !a.tickUntil(t, func() bool { return a.from.swapCounter == 1 }) {
					t.Fatalf("no swap after %d logins: %s", conn.logins.Load(), a.state())
				}
			})
		}
	}
}

// TestNoSwapAfterOldAnswer checks that the answer to a login does not confirm a
// match, known or new to us, if the connection was lost before the answer was
// handled, whether it is up again or not.
func TestNoSwapAfterOldAnswer(t *testing.T) {
	for _, name := range []string{"Maker", "Taker", "new match"} {
		side, known := order.Maker, name != "new match"
		if name == "Taker" {
			side = order.Taker
		}
		for _, upAgain := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/up again=%t", name, upAgain), func(t *testing.T) {
				a := newTAudit(t, side, order.NewlyMatched)
				a.allowSwap()
				if side == order.Taker {
					a.audit(t, false)
				}
				if !known {
					delete(a.tracker.matches, a.match.MatchID)
				}
				a.rig.core.handleConnectEvent(a.rig.dc, comms.Disconnected)
				a.rig.queueConfig()
				a.answerConnect(t, false, true, func() {
					a.rig.core.handleConnectEvent(a.rig.dc, comms.Disconnected)
					if upAgain {
						a.rig.core.handleConnectEvent(a.rig.dc, comms.Connected)
					}
				})
				a.rig.core.handleConnectEvent(a.rig.dc, comms.Connected)
				a.rig.core.handleReconnect(tDexHost)
				a.checkSwap(t, "after the old answer", 0, false)
				a.reconnect(t, false, false)
				a.checkSwap(t, "not listed", 0, known)
			})
		}
	}
}

// TestSwapAfterLogout checks that a Login after a Logout logs in to the server
// again, so that a match which this Login loads is confirmed and swapped. The
// first Login has not loaded it, for want of a wallet.
func TestSwapAfterLogout(t *testing.T) {
	a := newTAudit(t, order.Maker, order.NewlyMatched)
	a.allowSwap()
	a.store(t)
	c, dc := a.rig.core, a.rig.dc
	auth(dc.acct)
	dc.trades = make(map[order.OrderID]*trackedTrade)
	xPriv, err := deriveBondXPriv(encode.RandomBytes(64))
	if err != nil {
		t.Fatal(err)
	}
	c.loginMtx.Lock()
	c.loggedIn, c.bondXPriv = true, xPriv
	c.loginMtx.Unlock()
	c.cfg.NoAutoWalletLock = true
	if err := c.Logout(); err != nil {
		t.Fatal(err)
	}
	auth(dc.acct) // the answer to a login from before the Logout
	a.tracker = a.restart(t)
	a.match = a.tracker.matches[a.match.MatchID]
	a.answerConnect(t, false, true)
	c.initializeDEXConnection(dc, a.rig.crypter)
	a.checkSwap(t, "listed", 1, false)
}

// TestNoSwapForMatchMadeWhileAway checks that a match whose message is handled
// after the connection is lost waits for the login too.
func TestNoSwapForMatchMadeWhileAway(t *testing.T) {
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		for _, listed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%v/listed=%t", side, listed), func(t *testing.T) {
				a := newTAudit(t, side, order.NewlyMatched)
				a.allowSwap()
				m, oid := a.match, a.tracker.ID()
				delete(a.tracker.matches, m.MatchID)
				a.rig.core.handleConnectEvent(a.rig.dc, comms.Disconnected)
				if err := takeMatches(a, true, &msgjson.Match{OrderID: oid[:], MatchID: m.MatchID[:], Quantity: m.Quantity,
					Rate: m.Rate, Address: m.Address, Side: uint8(m.Side), ServerTime: m.MetaData.Stamp, FeeRateBase: tMaxFeeRate}); err != nil {
					t.Fatal(err)
				}
				a.match = a.tracker.matches[m.MatchID]
				a.match.activeAsked = time.Now()
				if side == order.Taker {
					a.audit(t, false)
				}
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
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		t.Run(side.String(), func(t *testing.T) {
			a := newTAudit(t, side, order.NewlyMatched)
			a.allowSwap()
			if side == order.Taker {
				a.audit(t, false)
			}
			a.rig.core.handleConnectEvent(a.rig.dc, comms.Disconnected)
			a.rig.core.handleConnectEvent(a.rig.dc, comms.Connected)
			a.tracker.mtx.Lock()
			err := a.rig.core.swapMatches(a.tracker, []*matchTracker{a.match})
			a.tracker.mtx.Unlock()
			if err == nil || a.from.swapCounter != 0 {
				t.Fatalf("%d swaps, error %v", a.from.swapCounter, err)
			}
		})
	}
}
