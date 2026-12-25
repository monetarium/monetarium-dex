//go:build !harness && !botlive

package core

import (
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/calc"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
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

// TestLateRedemptionMsg checks that the server's redemption message does not set
// a match back that we have redeemed already, and is still acknowledged.
func TestLateRedemptionMsg(t *testing.T) {
	for _, status := range []order.MatchStatus{order.TakerSwapCast, order.MakerRedeemed, order.MatchComplete, order.MatchConfirmed} {
		t.Run(status.String(), func(t *testing.T) {
			a := newTAudit(t, order.Taker, status)
			a.match.MetaData.Proof.Auth.RedemptionSig = nil // we found the redemption on our own
			before := a.state()
			oid := a.tracker.ID()
			redemption := &msgjson.Redemption{Redeem: msgjson.Redeem{OrderID: oid[:], MatchID: a.match.MatchID[:],
				CoinID: encode.RandomBytes(36), Secret: encode.RandomBytes(32)}, Time: uint64(time.Now().UnixMilli())}
			sign(tDexPriv, redemption)
			if err := a.tracker.processRedemption(1, redemption); err != nil {
				t.Fatalf("redemption error: %v", err)
			}
			if len(a.match.MetaData.Proof.Auth.RedemptionSig) == 0 {
				t.Error("the server's signature is not stored")
			}
			wantRedeems := 0
			if status == order.TakerSwapCast {
				if a.match.Status != order.MakerRedeemed {
					t.Fatalf("status %v after the maker's redemption", a.match.Status)
				}
			} else if after := a.state(); after != before {
				t.Errorf("the match changed\nfrom %s\nto   %s", before, after)
			}
			if status < order.MatchComplete {
				wantRedeems = 1
			}
			a.rig.core.tick(a.tracker)
			if a.to.redeemCounter != wantRedeems {
				t.Errorf("%d redemptions sent, want %d", a.to.redeemCounter, wantRedeems)
			}
		})
	}
}

// TestRefuseMatch checks that a match at a rate worse than the order's limit, or
// dated too far ahead of our clock, is refused with a note to the user before
// anything is sent, whether it comes in a match message or on connect.
func TestRefuseMatch(t *testing.T) {
	limit := dcrBtcRateStep * 10
	stamp := func(ahead time.Duration) uint64 { return uint64(time.Now().Add(ahead).UnixMilli()) }
	for _, tt := range []struct {
		name    string
		sell    bool
		rate    uint64
		time    uint64
		refused bool
	}{
		{"sell at the limit", true, limit, stamp(0), false},
		{"sell above", true, limit + dcrBtcRateStep, stamp(0), false},
		{"sell below", true, limit - dcrBtcRateStep, stamp(0), true},
		{"sell at a rate that counts as negative", true, math.MaxUint64, stamp(0), true},
		{"buy at the limit", false, limit, stamp(0), false},
		{"buy below", false, limit - dcrBtcRateStep, stamp(0), false},
		{"buy above", false, limit + dcrBtcRateStep, stamp(0), true},
		{"dated back", true, limit, stamp(-30 * time.Hour), false},
		{"59 minutes ahead", true, limit, stamp(59 * time.Minute), false},
		{"61 minutes ahead", true, limit, stamp(61 * time.Minute), true},
		{"years ahead", true, limit, stamp(100 * 365 * 24 * time.Hour), true},
		{"negative as a signed number", true, limit, math.MaxUint64, true},
		{"smallest negative", true, limit, 1 << 63, true},
	} {
		for _, onConnect := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/on connect=%t", tt.name, onConnect), func(t *testing.T) {
				a := newTAudit(t, order.Maker, order.MakerSwapCast)
				lo := a.tracker.Order.(*order.LimitOrder)
				lo.Rate, lo.Sell = limit, tt.sell
				oid, mid := lo.ID(), ordertest.RandomMatchID()
				a.rig.dc.trades = map[order.OrderID]*trackedTrade{oid: a.tracker}
				m := &msgjson.Match{OrderID: oid[:], MatchID: mid[:], Quantity: dcrBtcLotSize, Rate: tt.rate,
					Address: ordertest.RandomAddress(), Side: uint8(order.Maker), ServerTime: tt.time}
				sign(tDexPriv, m)
				notes := a.rig.core.NotificationFeed()
				defer notes.ReturnFeed()
				acks := &tAckCounter{TWebsocket: a.rig.ws}
				a.rig.dc.WsConn = acks

				err := takeMatches(a, onConnect, m)
				if refused := err != nil; refused != tt.refused {
					t.Errorf("error %v, want one: %t", err, tt.refused)
				}
				if taken := a.tracker.matches[mid] != nil; taken == tt.refused {
					t.Errorf("match taken: %t", taken)
				}
				if !onConnect && (acks.n == 0) != tt.refused {
					t.Errorf("%d messages sent to the server", acks.n)
				}
				noted := false
				for len(notes.C) > 0 {
					noted = noted || (<-notes.C).Topic() == TopicMatchRefused
				}
				if noted != tt.refused {
					t.Errorf("the user is told: %t", noted)
				}
			})
		}
	}
}

// TestRefuseOverflowingMatch checks that a sell order's match is refused if its
// value is too large for the audit, which would ask for the rest only.
func TestRefuseOverflowingMatch(t *testing.T) {
	a := newTAudit(t, order.Maker, order.MakerSwapCast)
	const qty = 100e8
	a.tracker.Trade().Quantity = 2 * qty
	const rate = math.MaxUint64/100 + 1 // 100 coins at this rate are 2^64 and a bit
	if value := calc.BaseToQuote(rate, qty); value > 100 {
		t.Fatalf("value %d does not overflow", value)
	}
	mid := ordertest.RandomMatchID()
	if err := a.tracker.checkNewMatch(&msgjson.Match{MatchID: mid[:], Quantity: qty, Rate: rate}, nil); err == nil {
		t.Error("the match is not refused")
	}
}

// takeMatches handles matches as from a match message, or as the new ones in the
// connect answer. It returns the error of refused ones.
func takeMatches(a *tAudit, onConnect bool, msgMatches ...*msgjson.Match) error {
	if !onConnect {
		msg, _ := msgjson.NewRequest(1, msgjson.MatchRoute, msgMatches)
		return handleMatchRoute(a.rig.core, a.rig.dc, msg)
	}
	matches, _, err := a.rig.dc.parseMatches(msgMatches, false)
	a.tracker.mtx.Lock()
	defer a.tracker.mtx.Unlock()
	if sm := matches[a.tracker.ID()]; sm != nil {
		if err := a.tracker.negotiate(sm.msgMatches); err != nil {
			return err
		}
	}
	return err
}

// TestRefuseOneOfTwoMatches checks that a refused match takes the others of a
// match message with it, whose answer must cover them all, but not the others of
// the connect answer.
func TestRefuseOneOfTwoMatches(t *testing.T) {
	for _, onConnect := range []bool{false, true} {
		for _, badFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("on connect=%t/bad first=%t", onConnect, badFirst), func(t *testing.T) {
				a := newTAudit(t, order.Maker, order.MakerSwapCast)
				oid := a.tracker.ID()
				newMatch := func(rate uint64) (*msgjson.Match, order.MatchID) {
					mid := ordertest.RandomMatchID()
					m := &msgjson.Match{OrderID: oid[:], MatchID: mid[:], Quantity: dcrBtcLotSize, Rate: rate,
						Address: ordertest.RandomAddress(), Side: uint8(order.Maker), ServerTime: uint64(time.Now().UnixMilli())}
					sign(tDexPriv, m)
					return m, mid
				}
				good, goodID := newMatch(dcrBtcRateStep * 10)
				bad, badID := newMatch(dcrBtcRateStep * 9)
				msgMatches := []*msgjson.Match{good, bad}
				if badFirst {
					msgMatches = []*msgjson.Match{bad, good}
				}
				acks := &tAckCounter{TWebsocket: a.rig.ws}
				a.rig.dc.WsConn = acks
				if err := takeMatches(a, onConnect, msgMatches...); err == nil {
					t.Error("no error")
				}
				if a.tracker.matches[badID] != nil {
					t.Error("the bad match is taken")
				}
				if taken := a.tracker.matches[goodID] != nil; taken != onConnect {
					t.Errorf("the good match is taken: %t", taken)
				}
				if acks.n != 0 {
					t.Errorf("%d messages sent to the server", acks.n)
				}
			})
		}
	}
}

// TestRefuseExcessMatch checks that the matches of an order never exceed its
// quantity together, as the server counts them, and that all of it can be matched.
func TestRefuseExcessMatch(t *testing.T) {
	const lot, buyRate = uint64(1e7), uint64(12345678) // a value that is rounded down
	limitRate := dcrBtcRateStep * 10
	lotValue := calc.BaseToQuote(buyRate, lot)
	type m struct{ qty, rate uint64 }
	for _, tt := range []struct {
		name      string
		marketBuy bool   // the quantity is in the quote asset
		qty       uint64 // one lot of it is matched already
		msgs      [][]m
		refused   bool // the last message
	}{
		{"the last lot", false, 2 * lot, [][]m{{{lot, limitRate}}}, false},
		{"the rest in one match", false, 3 * lot, [][]m{{{2 * lot, limitRate}}}, false},
		{"the rest in one message", false, 3 * lot, [][]m{{{lot, limitRate}, {lot, limitRate}}}, false},
		{"the rest in two messages", false, 3 * lot, [][]m{{{lot, limitRate}}, {{lot, limitRate}}}, false},
		{"a lot too much", false, 3 * lot, [][]m{{{3 * lot, limitRate}}}, true},
		{"a lot too much in one message", false, 3 * lot, [][]m{{{lot, limitRate}, {2 * lot, limitRate}}}, true},
		{"a lot too much in two messages", false, 3 * lot, [][]m{{{2 * lot, limitRate}}, {{lot, limitRate}}}, true},
		{"a sum that overflows to nothing", false, 3 * lot, [][]m{{{math.MaxUint64 - lot + 1, limitRate}}}, true},
		{"market buy, the last lot", true, 2 * lotValue, [][]m{{{lot, buyRate}}}, false},
		{"market buy, two in one message", true, 3 * lotValue, [][]m{{{lot, buyRate}, {lot, buyRate}}}, false},
		{"market buy, an atom too much", true, 3*lotValue - 1, [][]m{{{lot, buyRate}, {lot, buyRate}}}, true},
		{"market buy, a value of more than 64 bits", true, 3 * lotValue, [][]m{{{100 * lot, math.MaxUint64}}}, true},
	} {
		for _, onConnect := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/on connect=%t", tt.name, onConnect), func(t *testing.T) {
				// The match that the order has is revoked and refunded: it counts.
				a := newTAudit(t, order.Maker, order.MakerSwapCast)
				a.match.MetaData.Proof.ServerRevoked = true
				a.match.MetaData.Proof.RefundCoin = encode.RandomBytes(36)
				lo := a.tracker.Order.(*order.LimitOrder)
				lo.Quantity = tt.qty
				if tt.marketBuy {
					lo.Sell = false
					a.match.Rate = buyRate
					lo.OrderType = order.MarketOrderType
					a.tracker.Order = &order.MarketOrder{P: lo.P, T: *lo.T.Copy()}
				}
				oid := a.tracker.ID()
				a.rig.dc.trades = map[order.OrderID]*trackedTrade{oid: a.tracker}
				var err error
				var last []*msgjson.Match
				for i, ms := range tt.msgs {
					if err != nil {
						t.Fatalf("message %d refused: %v", i-1, err)
					}
					last = nil
					for _, m := range ms {
						mid := ordertest.RandomMatchID()
						msgMatch := &msgjson.Match{OrderID: oid[:], MatchID: mid[:], Quantity: m.qty, Rate: m.rate,
							Address: ordertest.RandomAddress(), Side: uint8(order.Taker), ServerTime: uint64(time.Now().UnixMilli())}
						sign(tDexPriv, msgMatch)
						last = append(last, msgMatch)
					}
					err = takeMatches(a, onConnect, last...)
				}
				if refused := err != nil; refused != tt.refused {
					t.Fatalf("error %v, want one: %t", err, tt.refused)
				}
				if tt.refused {
					return
				}
				taken := len(a.tracker.matches)
				for _, match := range a.tracker.matches {
					if match != a.match && match.MetaData.Proof.IsRevoked() {
						t.Error("a match is revoked")
					}
				}
				if err := takeMatches(a, onConnect, last...); err != nil {
					t.Errorf("the message is refused when it is repeated: %v", err)
				}
				if len(a.tracker.matches) != taken {
					t.Error("a match is taken twice")
				}
			})
		}
	}
}

// TestRefuseExcessCancelMatch checks the quantity of a cancel match, which is
// what is left of the order.
func TestRefuseExcessCancelMatch(t *testing.T) {
	for _, tt := range []struct {
		qty     uint64
		refused bool
	}{{2 * dcrBtcLotSize, false}, {3 * dcrBtcLotSize, true}, {math.MaxUint64, true}} {
		a := newTAudit(t, order.Maker, order.MakerSwapCast) // one lot of three
		a.tracker.cancel = &trackedCancel{}
		oid, mid := a.tracker.ID(), ordertest.RandomMatchID()
		m := &msgjson.Match{OrderID: oid[:], MatchID: mid[:], Quantity: tt.qty}
		matches, _, err := a.rig.dc.parseMatches([]*msgjson.Match{m}, false)
		if refused := err != nil; refused != tt.refused || refused == (matches[oid] != nil) {
			t.Errorf("quantity %d: error %v, want one: %t", tt.qty, err, tt.refused)
		}
	}
}

// TestRefusePartialLotMatch checks that a match must be for whole lots, of the
// size when the order was made, and for more than nothing.
func TestRefusePartialLotMatch(t *testing.T) {
	const lot = uint64(1e7) / 2 // the market's current lot size is twice that
	for _, tt := range []struct {
		lotSize, qty uint64
		refused      bool
	}{
		{lot, lot, false}, {lot, 4 * lot, false}, {lot, 0, true}, {lot, 1, true}, {lot, lot - 1, true}, {lot, lot + 1, true},
		{0, lot, false}, {0, 1, false}, {0, 0, true}, // an older order
	} {
		for _, onConnect := range []bool{false, true} {
			a := newTAudit(t, order.Maker, order.MakerSwapCast)
			a.tracker.metaData.LotSize = tt.lotSize
			oid, mid := a.tracker.ID(), ordertest.RandomMatchID()
			m := &msgjson.Match{OrderID: oid[:], MatchID: mid[:], Quantity: tt.qty, Rate: dcrBtcRateStep * 10,
				Address: ordertest.RandomAddress(), Side: uint8(order.Taker), ServerTime: uint64(time.Now().UnixMilli())}
			sign(tDexPriv, m)
			err := takeMatches(a, onConnect, m)
			if refused := err != nil; refused != tt.refused || refused == (a.tracker.matches[mid] != nil) {
				t.Errorf("quantity %d with lot size %d, on connect %t: error %v, want one: %t", tt.qty, tt.lotSize, onConnect, err, tt.refused)
			}
		}
	}

	// A cancel match is for what is left of the order.
	a := newTAudit(t, order.Maker, order.MakerSwapCast)
	a.tracker.metaData.LotSize = lot
	a.tracker.cancel = &trackedCancel{}
	oid, mid := a.tracker.ID(), ordertest.RandomMatchID()
	if err := a.tracker.checkNewMatch(&msgjson.Match{OrderID: oid[:], MatchID: mid[:], Quantity: lot + 1}, nil); err != nil {
		t.Errorf("cancel match refused: %v", err)
	}
}

// TestMarketOrderMatch checks that a market order's matches are taken as the taker
// only, and that the lots of a market buy are counted in the base asset.
func TestMarketOrderMatch(t *testing.T) {
	lot, rate := dcrBtcLotSize, dcrBtcRateStep*10
	for _, sell := range []bool{false, true} {
		for _, tt := range []struct {
			side    order.MatchSide
			qty     uint64
			refused bool
		}{{order.Taker, 2 * lot, false}, {order.Taker, 2*lot - 1, true}, {order.Maker, 2 * lot, true}} {
			a := newTAudit(t, order.Taker, order.MakerSwapCast)
			lo := a.tracker.Order.(*order.LimitOrder)
			lo.OrderType, lo.Sell = order.MarketOrderType, sell
			if !sell {
				lo.Quantity = calc.BaseToQuote(rate, 3*lot) + 7
			}
			a.tracker.Order = &order.MarketOrder{P: lo.P, T: *lo.T.Copy()}
			a.tracker.metaData.LotSize = lot
			oid, mid := a.tracker.ID(), ordertest.RandomMatchID()
			err := a.tracker.checkNewMatch(&msgjson.Match{OrderID: oid[:], MatchID: mid[:], Quantity: tt.qty, Rate: rate,
				Address: ordertest.RandomAddress(), Side: uint8(tt.side), ServerTime: uint64(time.Now().UnixMilli())}, nil)
			if refused := err != nil; refused != tt.refused {
				t.Errorf("sell %t, %d as the %v: error %v, want one: %t", sell, tt.qty, tt.side, err, tt.refused)
			}
		}
	}
}

// TestOrderLotSize checks that an order is stored with the market's lot size.
func TestOrderLotSize(t *testing.T) {
	r := newStopRig(t, false, false)
	close(r.finish)
	if _, err := r.core.Trade(tPW, tStopTradeForm); err != nil {
		t.Fatal(err)
	}
	for _, trade := range r.dc.trackedTrades() {
		if trade.metaData.LotSize != dcrBtcLotSize {
			t.Errorf("lot size %d, want %d", trade.metaData.LotSize, dcrBtcLotSize)
		}
	}
	if len(r.dc.trackedTrades()) != 1 {
		t.Error("no order")
	}
}

// TestRefuseMatchAfterCancel checks that nothing more is matched once a cancel
// match has taken what was left of the order, but that a match made before it
// may still arrive.
func TestRefuseMatchAfterCancel(t *testing.T) {
	for _, tt := range []struct {
		canceled, qty uint64
		refused       bool
	}{{2 * dcrBtcLotSize, dcrBtcLotSize, true}, {dcrBtcLotSize, dcrBtcLotSize, false}} {
		a := newTAudit(t, order.Maker, order.MakerSwapCast) // one lot of three
		oid := a.tracker.ID()
		a.tracker.cancel = &trackedCancel{CancelOrder: order.CancelOrder{P: order.Prefix{ServerTime: time.Now()}}}
		newMatch := func(qty uint64, addr string) *msgjson.Match {
			mid := ordertest.RandomMatchID()
			return &msgjson.Match{OrderID: oid[:], MatchID: mid[:], Quantity: qty, Rate: dcrBtcRateStep * 10,
				Address: addr, Side: uint8(order.Maker), ServerTime: uint64(time.Now().UnixMilli())}
		}
		cancelMatch := newMatch(tt.canceled, "")
		if err := takeMatches(a, true, cancelMatch); err != nil {
			t.Fatalf("cancel match refused: %v", err)
		}
		if err := takeMatches(a, true, cancelMatch); err != nil {
			t.Errorf("cancel match refused when it is repeated: %v", err)
		}
		if err := takeMatches(a, true, newMatch(tt.qty, ordertest.RandomAddress())); (err != nil) != tt.refused {
			t.Errorf("%d after a cancel match for %d: error %v, want one: %t", tt.qty, tt.canceled, err, tt.refused)
		}
	}
}

// TestExcessMatchTwoMessages checks that of two matches that fit the order only
// one at a time, the second is revoked, if both were checked before either was
// taken, as when one comes on connect and one in a match message.
func TestExcessMatchTwoMessages(t *testing.T) {
	a := newTAudit(t, order.Maker, order.MakerSwapCast) // one lot of three
	oid := a.tracker.ID()
	var ids []order.MatchID
	var parsed [][]*msgjson.Match
	for range 2 {
		mid := ordertest.RandomMatchID()
		matches, _, err := a.rig.dc.parseMatches([]*msgjson.Match{{OrderID: oid[:], MatchID: mid[:], Quantity: 2 * dcrBtcLotSize,
			Rate: dcrBtcRateStep * 10, Address: ordertest.RandomAddress(), Side: uint8(order.Maker),
			ServerTime: uint64(time.Now().UnixMilli())}}, false)
		if err != nil {
			t.Fatal(err)
		}
		ids, parsed = append(ids, mid), append(parsed, matches[oid].msgMatches)
	}
	a.tracker.mtx.Lock()
	defer a.tracker.mtx.Unlock()
	for i, msgMatches := range parsed {
		if err := a.tracker.negotiate(msgMatches); err != nil {
			t.Fatal(err)
		}
		if revoked := a.tracker.matches[ids[i]].MetaData.Proof.SelfRevoked; revoked != (i == 1) {
			t.Errorf("match %d revoked: %t", i, revoked)
		}
	}
}

// TestExpiredMakerSwap checks that a maker sends no swap when it is too late
// to redeem the taker's, as when the server dates a match back.
func TestExpiredMakerSwap(t *testing.T) {
	// We do not redeem in the last eighth of the taker's lock time.
	margin := dex.LockTimeTaker(dex.Testnet) / 8
	for _, tt := range []struct {
		left  time.Duration // of the taker's lock time
		swaps int
	}{{margin + time.Minute, 1}, {margin - time.Minute, 0}, {-time.Minute, 0}} {
		a := newTAudit(t, order.Maker, order.NewlyMatched)
		stamp := uint64(time.Now().Add(tt.left - a.tracker.lockTimeTaker).UnixMilli())
		a.match.MetaData.Proof.Auth.MatchStamp, a.match.MetaData.Stamp = stamp, stamp
		a.allowSwap()
		if _, err := a.rig.core.tick(a.tracker); err != nil {
			t.Errorf("tick error: %v", err)
		}
		if a.from.swapCounter != tt.swaps {
			t.Errorf("%d swaps with %v left, want %d", a.from.swapCounter, tt.left, tt.swaps)
		}
		if revoked := a.match.MetaData.Proof.SelfRevoked; revoked != (tt.swaps == 0) {
			t.Errorf("revoked with %v left: %t", tt.left, revoked)
		}
	}
}

// tAckCounter counts the messages sent that are no requests.
type tAckCounter struct {
	*TWebsocket
	n int
}

func (c *tAckCounter) Send(msg *msgjson.Message) error {
	c.n++
	return c.TWebsocket.Send(msg)
}

// TestKnownMatchNotRefused checks that a match we have taken is not refused when
// the server lists it on connect while our clock is wrong.
func TestKnownMatchNotRefused(t *testing.T) {
	a := newTAudit(t, order.Taker, order.TakerSwapCast)
	oid := a.tracker.ID()
	m := &msgjson.Match{OrderID: oid[:], MatchID: a.match.MatchID[:], Quantity: a.match.Quantity, Rate: a.match.Rate,
		Address: a.match.Address, Side: uint8(order.Taker), Status: uint8(order.TakerSwapCast),
		ServerTime: uint64(time.Now().Add(20 * time.Hour).UnixMilli())}
	matches, _, err := a.rig.dc.parseMatches([]*msgjson.Match{m}, false)
	if err != nil {
		t.Fatal(err)
	}
	if exceptions, _ := a.rig.dc.compareServerMatches(matches, 0); len(exceptions) != 0 {
		t.Error("the match is taken for a missing one")
	}
	a.tracker.mtx.Lock()
	defer a.tracker.mtx.Unlock()
	if err := a.tracker.negotiate([]*msgjson.Match{m}); err != nil {
		t.Errorf("negotiate error: %v", err)
	}
}

// TestRedeemAckAfterLostTx checks that the server's ack of a redemption that the
// wallet has reported lost meanwhile does not finish the match: it is redeemed
// again.
func TestRedeemAckAfterLostTx(t *testing.T) {
	a := newTAudit(t, order.Maker, order.MakerRedeemed)
	a.tracker.wallets.toWallet.Wallet = a.to // their contract is not spent
	asked, answer := make(chan struct{}, 2), make(chan struct{})
	for range 2 {
		a.rig.ws.queueResponse(msgjson.RedeemRoute, func(msg *msgjson.Message, f msgFunc) error {
			asked <- struct{}{}
			<-answer
			redeem := new(msgjson.Redeem)
			msg.Unmarshal(redeem)
			resp, _ := msgjson.NewResponse(msg.ID, &msgjson.Acknowledgement{MatchID: redeem.MatchID,
				Sig: signMsg(tDexPriv, redeem.Serialize())}, nil)
			f(resp)
			return nil
		})
	}
	proof := &a.match.MetaData.Proof
	proof.Auth.RedeemSig = nil
	a.rig.core.sendRedeemAsync(a.tracker, a.match, proof.MakerRedeem, proof.Secret)
	<-asked
	a.to.confirmRedemptionErr = asset.ErrTxLost
	a.tracker.mtx.Lock()
	_, err := a.rig.core.confirmRedemption(a.tracker, a.match)
	a.tracker.mtx.Unlock()
	if err != nil || a.match.Status != order.TakerSwapCast {
		t.Fatalf("status %v, error %v after the redemption is lost", a.match.Status, err)
	}
	a.to.confirmRedemptionErr = nil
	answer <- struct{}{}
	for end := time.Now().Add(5 * time.Second); atomic.LoadUint32(&a.match.sendingRedeemAsync) != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the ack is not handled")
		}
	}
	a.rig.core.tick(a.tracker)
	if a.to.redeemCounter != 1 {
		t.Fatalf("%d more redemptions in %v, want 1", a.to.redeemCounter, a.match.Status)
	}
	<-asked
	answer <- struct{}{}
}
