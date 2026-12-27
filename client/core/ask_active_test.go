//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/comms"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
)

// queueActive has the server answer one question about matches: they are active,
// in this status.
func (rig *testRig) queueActive(status order.MatchStatus) {
	rig.ws.queueResponse(msgjson.MatchStatusRoute, func(msg *msgjson.Message, f msgFunc) error {
		var reqs []*msgjson.MatchRequest
		if err := msg.Unmarshal(&reqs); err != nil {
			return err
		}
		var statuses []*msgjson.MatchStatusResult
		for _, req := range reqs {
			statuses = append(statuses, &msgjson.MatchStatusResult{MatchID: req.MatchID, Status: uint8(status), Active: true})
		}
		resp, err := msgjson.NewResponse(msg.ID, statuses, nil)
		if err != nil {
			return err
		}
		f(resp)
		return nil
	})
}

func waitForMatchStatus(t *testing.T, tracker *trackedTrade, mid order.MatchID, status order.MatchStatus) {
	t.Helper()
	waitUntil(t, "status "+status.String(), func() bool {
		tracker.mtx.RLock()
		defer tracker.mtx.RUnlock()
		return tracker.matches[mid].Status == status
	})
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 500 {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s in 5 s", what)
}

// tQuestion is a match_status request and the way to answer it.
type tQuestion struct {
	reqs   []*msgjson.MatchRequest
	at     time.Time
	answer func(statuses []*msgjson.MatchStatusResult, err *msgjson.Error)
	reply  func(result any)
}

// newTAsk is a match that is ready for our swap once the server says that it is
// active, and the questions that the server gets.
func newTAsk(t *testing.T, side order.MatchSide) (*tAudit, chan *tQuestion) {
	status := order.NewlyMatched
	if side == order.Taker {
		status = order.MakerSwapCast
	}
	a := newTAudit(t, side, status)
	a.match.activeAsked = time.Time{}
	a.allowSwap()
	return a, a.questions()
}

func (a *tAudit) questions() chan *tQuestion {
	questions := make(chan *tQuestion, 10)
	for range cap(questions) {
		a.rig.ws.queueResponse(msgjson.MatchStatusRoute, func(msg *msgjson.Message, f msgFunc) error {
			q := &tQuestion{at: time.Now()}
			if err := msg.Unmarshal(&q.reqs); err != nil {
				return err
			}
			send := func(result any, rpcErr *msgjson.Error) {
				resp, err := msgjson.NewResponse(msg.ID, result, rpcErr)
				if err != nil {
					panic(err)
				}
				f(resp)
			}
			q.answer = func(statuses []*msgjson.MatchStatusResult, rpcErr *msgjson.Error) { send(statuses, rpcErr) }
			q.reply = func(result any) { send(result, nil) }
			questions <- q
			return nil
		})
	}
	return questions
}

func (a *tAudit) asking() bool {
	a.tracker.activeAskMtx.Lock()
	defer a.tracker.activeAskMtx.Unlock()
	return a.tracker.endActiveAsk != nil
}

func (a *tAudit) swaps() int {
	a.tracker.mtx.RLock()
	defer a.tracker.mtx.RUnlock()
	return a.from.swapCounter
}

func nextQuestion(t *testing.T, questions chan *tQuestion) *tQuestion {
	t.Helper()
	select {
	case q := <-questions:
		return q
	case <-time.After(5 * time.Second):
		t.Fatal("the server is not asked")
		return nil
	}
}

func bothSides(t *testing.T, f func(t *testing.T, side order.MatchSide)) {
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		t.Run(side.String(), func(t *testing.T) { f(t, side) })
	}
}

// TestAskBeforeSwap checks that the server is asked about a match right before
// our swap, and what each answer does to the match.
func TestAskBeforeSwap(t *testing.T) {
	const (
		swapped = iota
		revokedByServer
		selfRevoked
		askedAgain
	)
	type status struct {
		status order.MatchStatus
		active bool
	}
	for _, tt := range []struct {
		name         string
		maker, taker *status // nil if not listed
		rpcErr       bool
		want         int
	}{
		{"active", &status{order.NewlyMatched, true}, &status{order.MakerSwapCast, true}, false, swapped},
		{"revoked", &status{order.NewlyMatched, false}, &status{order.MakerSwapCast, false}, false, revokedByServer},
		{"revoked in an earlier status", &status{order.NewlyMatched, false}, &status{order.NewlyMatched, false}, false, revokedByServer},
		{"not listed", nil, nil, false, selfRevoked},
		{"in an earlier status" /* the maker's is the first */, nil, &status{order.NewlyMatched, true}, false, selfRevoked},
		{"in the next status", &status{order.MakerSwapCast, true}, &status{order.TakerSwapCast, true}, false, selfRevoked},
		{"two statuses on", &status{order.TakerSwapCast, true}, &status{order.MakerRedeemed, true}, false, selfRevoked},
		{"complete", &status{order.MatchComplete, false}, &status{order.MatchComplete, false}, false, selfRevoked},
		{"error", nil, nil, true, askedAgain},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bothSides(t, func(t *testing.T, side order.MatchSide) {
				a, questions := newTAsk(t, side)
				a.tracker.metaData.Status = order.OrderStatusExecuted // no more matches to keep coins for
				stored := make(chan order.MatchStatus, 10)
				a.rig.db.updateMatchChan = stored
				a.tick(t)
				if n := a.swaps(); n != 0 {
					t.Fatalf("%d swaps before the answer", n)
				}
				q := nextQuestion(t, questions)
				if len(q.reqs) != 1 || !bytes.Equal(q.reqs[0].MatchID, a.match.MatchID[:]) ||
					q.reqs[0].Base != a.tracker.Base() || q.reqs[0].Quote != a.tracker.Quote() {
					t.Fatalf("asked for %+v", q.reqs)
				}
				srv := tt.maker
				if side == order.Taker {
					srv = tt.taker
				}
				other := ordertest.RandomMatchID()
				statuses := []*msgjson.MatchStatusResult{{MatchID: other[:], Status: uint8(a.match.Status), Active: true}}
				if srv != nil {
					statuses = []*msgjson.MatchStatusResult{{MatchID: a.match.MatchID[:], Status: uint8(srv.status), Active: srv.active}}
				}
				var rpcErr *msgjson.Error
				if tt.rpcErr {
					statuses, rpcErr = nil, msgjson.NewError(msgjson.RPCInternalError, "blockchain retrieval error")
				}
				q.answer(statuses, rpcErr)
				waitUntil(t, "end of the question", func() bool { return !a.asking() })
				if tt.want == swapped {
					waitUntil(t, "swap", func() bool { return a.swaps() == 1 })
				} else if a.tick(t); a.swaps() != 0 {
					t.Fatalf("%d swaps", a.swaps())
				}

				a.tracker.mtx.RLock()
				defer a.tracker.mtx.RUnlock()
				proof := &a.match.MetaData.Proof
				if proof.ServerRevoked != (tt.want == revokedByServer) || proof.SelfRevoked != (tt.want == selfRevoked) {
					t.Errorf("revoked by the server %t, by us %t", proof.ServerRevoked, proof.SelfRevoked)
				}
				if proof.IsRevoked() && len(stored) == 0 {
					t.Error("the revocation is not stored")
				}
				if (tt.want == revokedByServer || tt.want == selfRevoked) && len(a.from.returnedCoins) != 1 {
					t.Errorf("%d coins unlocked, want 1", len(a.from.returnedCoins))
				}
				if tt.want == askedAgain {
					nextQuestion(t, questions)
				} else if len(questions) != 0 {
					t.Error("asked again")
				}
			})
		})
	}
}

// TestActiveAnswerAge checks that an answer lets our swap go out for two
// minutes, counted from the question by the wall clock, and that an answer from
// the future does not.
func TestActiveAnswerAge(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		for _, tt := range []struct {
			name string
			age  time.Duration
			swap bool
		}{
			{"after a slow answer and a slow wallet check", 100 * time.Second, true},
			{"old", 2 * time.Minute, false},
			{"from the future", -5 * time.Second, false},
		} {
			t.Run(tt.name, func(t *testing.T) {
				a, questions := newTAsk(t, side)
				a.match.activeAsked = time.Now().Round(0).Add(-tt.age)
				if !tt.swap { // nor if it grows old after the tick has looked
					a.tracker.mtx.Lock()
					err := a.rig.core.swapMatches(a.tracker, []*matchTracker{a.match})
					a.tracker.mtx.Unlock()
					if err == nil || a.swaps() != 0 {
						t.Errorf("%d swaps, error %v", a.swaps(), err)
					}
				}
				a.tick(t)
				if tt.swap {
					if a.swaps() != 1 || a.asking() {
						t.Fatalf("%d swaps, asking %t", a.swaps(), a.asking())
					}
					return
				}
				nextQuestion(t, questions)
				if a.swaps() != 0 {
					t.Fatalf("%d swaps", a.swaps())
				}
			})
		}

		t.Run("counted from the question", func(t *testing.T) {
			a, questions := newTAsk(t, side)
			a.tick(t)
			q := nextQuestion(t, questions)
			time.Sleep(20 * time.Millisecond)
			q.answer([]*msgjson.MatchStatusResult{{MatchID: a.match.MatchID[:], Status: uint8(a.match.Status), Active: true}}, nil)
			waitUntil(t, "swap", func() bool { return a.swaps() == 1 })
			a.match.exceptionMtx.RLock()
			defer a.match.exceptionMtx.RUnlock()
			if asked := a.match.activeAsked; asked.After(q.at) || asked != asked.Round(0) {
				t.Errorf("counted from %v, asked at %v", asked, q.at)
			}
		})
	})
}

// TestOneQuestionAtATime checks that a slow server is not asked again by later
// ticks.
func TestOneQuestionAtATime(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		a, questions := newTAsk(t, side)
		a.tick(t)
		q := nextQuestion(t, questions)
		for range 3 {
			a.tick(t)
		}
		status := uint8(a.match.Status)
		q.answer([]*msgjson.MatchStatusResult{{MatchID: a.match.MatchID[:], Status: status, Active: true}}, nil)
		waitUntil(t, "swap", func() bool { return a.swaps() == 1 })
		if len(questions) != 0 {
			t.Errorf("%d more questions", len(questions))
		}
	})
}

// TestQuestionEnds checks that a lost connection and a stop of Core end a
// question at once, that a stop does not wait for it, and that the match is not
// given up.
func TestQuestionEnds(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "connection lost"
		if stop {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			bothSides(t, func(t *testing.T, side order.MatchSide) {
				a, questions := newTAsk(t, side)
				c := a.rig.core
				ctx, cancel := context.WithCancel(c.ctx)
				defer cancel()
				c.ctx = ctx
				a.tick(t)
				q := nextQuestion(t, questions)
				if stop {
					held := make(chan struct{})
					go func() {
						c.wg.Wait() // as Run does, see holdStop
						close(held)
					}()
					select {
					case <-held:
					case <-time.After(5 * time.Second):
						t.Fatal("the question holds the stop")
					}
					cancel()
				} else {
					c.handleConnectEvent(a.rig.dc, comms.Disconnected)
				}
				waitUntil(t, "end of the question", func() bool { return !a.asking() })
				q.answer([]*msgjson.MatchStatusResult{{MatchID: a.match.MatchID[:], Status: uint8(a.match.Status), Active: true}}, nil)
				time.Sleep(20 * time.Millisecond)
				if a.swaps() != 0 || a.match.knownActive() {
					t.Errorf("%d swaps, a late answer counts: %t", a.swaps(), a.match.knownActive())
				}
				a.tracker.mtx.RLock()
				defer a.tracker.mtx.RUnlock()
				if a.match.MetaData.Proof.IsRevoked() {
					t.Error("the match is revoked")
				}
			})
		})
	}
}

// TestMatchMovesOnDuringQuestion checks that an answer changes nothing for a
// match that is no longer as it was when the question was asked.
func TestMatchMovesOnDuringQuestion(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		for _, revoked := range []bool{false, true} {
			a, questions := newTAsk(t, side)
			a.tick(t)
			q := nextQuestion(t, questions)
			status := a.match.Status
			a.tracker.mtx.Lock()
			if revoked {
				a.match.MetaData.Proof.ServerRevoked = true
			} else {
				a.match.Status++
			}
			a.tracker.mtx.Unlock()
			// Not listed, so it would be revoked by us.
			q.answer([]*msgjson.MatchStatusResult{}, nil)
			waitUntil(t, "end of the question", func() bool { return !a.asking() })
			a.tracker.mtx.RLock()
			if a.match.MetaData.Proof.SelfRevoked || a.from.swapCounter != 0 {
				t.Errorf("status %v, now %v: %d swaps, %s", status, a.match.Status, a.from.swapCounter, a.match)
			}
			a.tracker.mtx.RUnlock()
		}
	})
}

// addMatch adds another match that is ready for our swap.
func (a *tAudit) addMatch(t *testing.T) *matchTracker {
	other := newTAudit(t, order.Maker, order.NewlyMatched).match
	other.activeAsked = time.Time{}
	other.prefix, other.trade, other.OrderID = a.match.prefix, a.match.trade, a.match.OrderID
	a.tracker.mtx.Lock()
	a.tracker.matches[other.MatchID] = other
	a.tracker.mtx.Unlock()
	return other
}

func active(id []byte) []*msgjson.MatchStatusResult {
	return []*msgjson.MatchStatusResult{{MatchID: id, Status: uint8(order.NewlyMatched), Active: true}}
}

// TestAskForSeveralMatches checks that each match of an order has a question of
// its own, that an answer counts for its match from that question, and that a
// match which gets another answer or none does not hold back the other's swap.
func TestAskForSeveralMatches(t *testing.T) {
	fail := func(q *tQuestion) {
		q.answer(nil, msgjson.NewError(msgjson.RPCInternalError, "blockchain retrieval error"))
	}
	for _, tt := range []struct {
		name       string
		otherFirst bool
		other      func(q *tQuestion)
		revoked    bool
	}{
		{"revoked, then active", true, func(q *tQuestion) { q.answer([]*msgjson.MatchStatusResult{}, nil) }, true},
		{"error, then active", true, fail, false},
		{"active, then error", false, fail, false},
		{"active, then no usable reply", false, func(q *tQuestion) { q.reply(1) }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, questions := newTAsk(t, order.Maker)
			a.addMatch(t)
			a.tick(t)
			var swapped, other order.MatchID
			var asked time.Time
			for i := range 2 {
				q := nextQuestion(t, questions)
				if len(q.reqs) != 1 {
					t.Fatalf("asked for %d matches, want 1", len(q.reqs))
				}
				if a.swaps() != 0 {
					t.Fatal("a swap before both answers, so in a transaction of its own")
				}
				time.Sleep(20 * time.Millisecond)
				if (i == 0) == tt.otherFirst {
					copy(other[:], q.reqs[0].MatchID)
					asked = time.Now() // the next question comes after this
					tt.other(q)
				} else {
					copy(swapped[:], q.reqs[0].MatchID)
					q.answer(active(q.reqs[0].MatchID), nil)
				}
			}
			waitUntil(t, "swap", func() bool { return a.swaps() == 1 })
			if !tt.revoked { // the tick that swapped has asked for the other one again
				q := nextQuestion(t, questions)
				if len(q.reqs) != 1 || !bytes.Equal(q.reqs[0].MatchID, other[:]) {
					t.Fatalf("asked for %+v", q.reqs)
				}
				fail(q)
			}
			waitUntil(t, "end of the question", func() bool { return !a.asking() })
			a.tracker.mtx.RLock()
			defer a.tracker.mtx.RUnlock()
			if n, c := len(questions), len(a.from.lastSwaps[0].Contracts); n != 0 || c != 1 {
				t.Errorf("%d more questions, %d contracts, want 0 and 1", n, c)
			}
			m, o := a.tracker.matches[swapped], a.tracker.matches[other]
			if m.Status != order.MakerSwapCast || o.Status != order.NewlyMatched || o.MetaData.Proof.IsRevoked() != tt.revoked {
				t.Errorf("status %v and %v, revoked %t", m.Status, o.Status, o.MetaData.Proof.IsRevoked())
			}
			if tt.otherFirst && m.activeAsked.Before(asked.Round(0)) {
				t.Errorf("counted from %v, before its own question", m.activeAsked)
			}
		})
	}
}

// TestSwapSeveralMatches checks that matches found active one after another are
// swapped in one transaction.
func TestSwapSeveralMatches(t *testing.T) {
	a, questions := newTAsk(t, order.Maker)
	a.addMatch(t)
	a.from.swapReceipts = append(a.from.swapReceipts, a.from.swapReceipts[0])
	a.tick(t)
	for range 2 {
		q := nextQuestion(t, questions)
		q.answer(active(q.reqs[0].MatchID), nil)
	}
	waitUntil(t, "swap", func() bool { return a.swaps() == 1 })
	a.tracker.mtx.RLock()
	defer a.tracker.mtx.RUnlock()
	if n := len(a.from.lastSwaps[0].Contracts); n != 2 {
		t.Errorf("%d contracts, want 2", n)
	}
}

// TestMatchDuringQuestion checks that a match that gets ready while a question
// runs is asked about once that question is answered, whatever the answer.
func TestMatchDuringQuestion(t *testing.T) {
	a, questions := newTAsk(t, order.Maker)
	a.tick(t)
	q := nextQuestion(t, questions)
	other := a.addMatch(t)
	a.tick(t)
	q.answer([]*msgjson.MatchStatusResult{{MatchID: a.match.MatchID[:], Status: uint8(order.NewlyMatched)}}, nil)
	q = nextQuestion(t, questions)
	if len(q.reqs) != 1 || !bytes.Equal(q.reqs[0].MatchID, other.MatchID[:]) {
		t.Fatalf("asked for %+v", q.reqs)
	}
	q.answer(active(other.MatchID[:]), nil)
	waitUntil(t, "swap", func() bool { return a.swaps() == 1 })
}

// TestRevokedByAnswerAndMessage checks that the server's message about a match
// that its answer has already revoked does not unlock reserves again, which
// would be another match's, nor tell the user again.
func TestRevokedByAnswerAndMessage(t *testing.T) {
	a, questions := newTAsk(t, order.Maker)
	const share = 1000
	a.tracker.wallets.toWallet.Wallet = &TAccountLocker{TXCWallet: a.to}
	a.tracker.wallets.fromWallet.Wallet = &TAccountLocker{TXCWallet: a.from}
	a.tracker.redemptionReserves, a.tracker.refundReserves = 3*share, 3*share
	a.tracker.redemptionLocked, a.tracker.refundLocked = 3*share, 3*share
	notes := 0
	notify := a.tracker.notify
	a.tracker.notify = func(n Notification) { // called with the trade's mtx
		if n.Topic() == TopicMatchRevoked {
			notes++
		}
		notify(n)
	}
	a.tick(t)
	nextQuestion(t, questions).answer([]*msgjson.MatchStatusResult{
		{MatchID: a.match.MatchID[:], Status: uint8(order.NewlyMatched)}}, nil)
	waitUntil(t, "end of the question", func() bool { return !a.asking() })
	oid := a.tracker.ID()
	msg, err := msgjson.NewRequest(1, msgjson.RevokeMatchRoute, &msgjson.RevokeMatch{OrderID: oid[:], MatchID: a.match.MatchID[:]})
	if err != nil {
		t.Fatal(err)
	}
	if err := handleRevokeMatchMsg(a.rig.core, a.rig.dc, msg); err != nil {
		t.Fatal(err)
	}
	a.tracker.mtx.RLock()
	defer a.tracker.mtx.RUnlock()
	if r, f := a.tracker.redemptionLocked, a.tracker.refundLocked; r != 2*share || f != 2*share || notes != 1 {
		t.Errorf("%d locked for redeems and %d for refunds, want %d; %d notes, want 1", r, f, 2*share, notes)
	}
}

// TestNoReplyEndsQuestions checks that a question without a usable reply is the
// last one until the next tick, so that earlier answers do not grow old.
func TestNoReplyEndsQuestions(t *testing.T) {
	a, questions := newTAsk(t, order.Maker)
	a.addMatch(t)
	a.tick(t)
	nextQuestion(t, questions).reply(1)
	waitUntil(t, "end of the questions", func() bool { return !a.asking() })
	if len(questions) != 0 {
		t.Error("asked about the other match")
	}
	a.tick(t)
	nextQuestion(t, questions)
}

// TestAnswerWaitsForLock checks that an answer changes nothing while the trade is
// locked, such as by a tick.
func TestAnswerWaitsForLock(t *testing.T) {
	a, questions := newTAsk(t, order.Maker)
	a.tick(t)
	q := nextQuestion(t, questions)
	a.tracker.mtx.Lock()
	q.answer([]*msgjson.MatchStatusResult{}, nil)
	time.Sleep(50 * time.Millisecond)
	if a.match.MetaData.Proof.IsRevoked() {
		t.Error("revoked while the trade is locked")
	}
	a.tracker.mtx.Unlock()
	waitUntil(t, "end of the question", func() bool { return !a.asking() })
}

// TestSecondRevokeUnlocksCoins checks that the server's message about a revoked
// match unlocks coins that the wallet could not unlock at the answer.
func TestSecondRevokeUnlocksCoins(t *testing.T) {
	a, _ := newTAsk(t, order.Maker)
	a.tracker.metaData.Status = order.OrderStatusExecuted
	wallet := a.tracker.wallets.fromWallet
	for i, connected := range []bool{false, true} {
		wallet.mtx.Lock()
		wallet.hookedUp = connected
		wallet.mtx.Unlock()
		a.tracker.mtx.Lock()
		err := a.tracker.revokeMatch(a.match.MatchID, true)
		a.tracker.mtx.Unlock()
		if err != nil || len(a.from.returnedCoins) != i {
			t.Errorf("connected %t: %d coins unlocked, want %d, error %v", connected, len(a.from.returnedCoins), i, err)
		}
	}
}

// TestLoginStatusError checks that an error from the server at a login does not
// give a match up.
func TestLoginStatusError(t *testing.T) {
	a, _ := newTAsk(t, order.Maker)
	a.rig.ws.reqErr = errors.New("test error")
	a.rig.core.resolveMatchConflicts(a.rig.dc, map[order.OrderID]*matchStatusConflict{
		a.tracker.ID(): {trade: a.tracker, matches: []*matchTracker{a.match}}})
	if a.match.MetaData.Proof.IsRevoked() {
		t.Error("the match is revoked")
	}
}

// TestNoQuestionForRedeemOrRefund checks that only our swap waits for the server.
func TestNoQuestionForRedeemOrRefund(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		redeemable := order.TakerSwapCast
		if side == order.Taker {
			redeemable = order.MakerRedeemed
		}
		a := newTAudit(t, side, redeemable)
		a.match.activeAsked = time.Time{}
		questions := a.questions()
		a.tick(t)
		if a.to.redeemCounter != 1 || a.asking() || len(questions) != 0 {
			t.Errorf("%d redemptions, asked %t", a.to.redeemCounter, a.asking() || len(questions) != 0)
		}

		swapped := order.MakerSwapCast
		if side == order.Taker {
			swapped = order.TakerSwapCast
		}
		a = newTAudit(t, side, swapped)
		a.match.activeAsked = time.Time{}
		questions = a.questions()
		a.from.contractExpired = true
		a.from.refundCoin = encode.RandomBytes(36)
		a.tick(t)
		if len(a.match.MetaData.Proof.RefundCoin) == 0 || a.asking() || len(questions) != 0 {
			t.Errorf("refund %x, asked %t", a.match.MetaData.Proof.RefundCoin, a.asking() || len(questions) != 0)
		}
	})
}
