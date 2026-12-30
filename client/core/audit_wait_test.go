//go:build !harness && !botlive

package core

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
)

// manyTries is time for more tries of the test queue than an audit makes with
// errors other than a coin not found.
const manyTries = 300 * time.Millisecond

// connectForTest connects the wallet or takes it out, as a repair does.
func (w *xcWallet) connectForTest(connected bool) {
	w.mtx.Lock()
	w.hookedUp = connected
	w.mtx.Unlock()
}

// repairWallet gives the trade a new wallet that can audit.
func (a *tAudit) repairWallet() {
	wallet, w := newTWallet(tUTXOAssetB.ID)
	w.auditInfo, w.redeemCoins, w.confs = a.to.auditInfo, a.to.redeemCoins, a.to.confs
	w.contractLockTime, w.confirmRedemptionResult = a.to.contractLockTime, a.to.confirmRedemptionResult
	a.to = w
	a.rig.core.updateAssetWalletRefs(wallet)
}

// acted is whether we have done our next step after the audit: the taker's swap
// or the maker's redemption.
func (a *tAudit) acted() bool {
	if a.match.Side == order.Taker {
		return a.from.swapCounter == 1
	}
	return a.to.redeemCounter == 1
}

// stillAuditing checks that the audits go on and have changed nothing.
func (a *tAudit) stillAuditing(t *testing.T, audits, before int, state string) {
	t.Helper()
	time.Sleep(manyTries)
	if n := auditsRunning() - before; n != audits {
		t.Fatalf("%d audits are waiting, want %d", n, audits)
	}
	if now := a.state(); now != state {
		t.Fatalf("the match changed\nfrom %s\nto   %s", state, now)
	}
}

// TestAuditWaitsForWallet checks that an audit of the counterparty's contract
// waits for a wallet that is not connected, or is taken out while it runs, and
// passes with the wallet that the trade then has, so that the swap goes on.
func TestAuditWaitsForWallet(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		for _, byStatus := range []bool{false, true} {
			for _, during := range []bool{false, true} { // the wallet goes during the search
				for _, repaired := range []bool{false, true} { // another wallet replaces it
					t.Run(fmt.Sprintf("by status=%t/during=%t/repaired=%t", byStatus, during, repaired), func(t *testing.T) {
						a, w := newTFirstAudit(t, side, asset.CoinNotFoundError, 1<<30)
						status, wallet := a.match.Status, a.tracker.wallets.toWallet
						notes := a.rig.core.NotificationFeed()
						defer notes.ReturnFeed()
						running, state := auditsRunning(), a.state()
						w.onAudit = func(coinID, contract, txData dex.Bytes, rebroadcast bool) {
							if !bytes.Equal(coinID, a.coinID) || !bytes.Equal(contract, a.contract) || !bytes.Equal(txData, tAuditTxData) || !rebroadcast {
								t.Errorf("asked for coin %x, contract %x, tx data %x, rebroadcast %t", coinID, contract, txData, rebroadcast)
							}
						}

						wallet.connectForTest(during)
						a.startAudit(t, byStatus)
						if during {
							waitUntil(t, "search", func() bool { return w.left.Load() < 1<<30-2 })
							wallet.connectForTest(false)
							time.Sleep(20 * time.Millisecond) // for a try that has begun
						}
						asked := w.left.Load()
						a.stillAuditing(t, 1, running, state)
						if w.left.Load() != asked {
							t.Error("a wallet that is not connected was asked")
						}
						if repaired {
							a.repairWallet() // the old one never comes back
						} else {
							w.left.Store(0)
							wallet.connectForTest(true)
						}
						waitForAudits(t, running)
						if !a.tickUntil(t, a.acted) {
							t.Errorf("the swap does not go on: %s", a.state())
						}
						a.tracker.mtx.RLock()
						proof := a.match.MetaData.Proof
						done := a.match.Status == status+2 && !proof.IsRevoked()
						a.tracker.mtx.RUnlock()
						if !done {
							t.Errorf("wrong status: %s", a.state())
						}
						theirs := proof.MakerSwap
						if side == order.Maker {
							theirs = proof.TakerSwap
						}
						if !bytes.Equal(theirs, a.coinID) || !bytes.Equal(proof.CounterContract, a.contract) || !bytes.Equal(proof.CounterTxData, tAuditTxData) {
							t.Errorf("wrong record: %s, tx data %x", a.state(), proof.CounterTxData)
						}
						if details := refusals(t, notes); len(details) != 0 {
							t.Errorf("notes %q", details)
						}
					})
				}
			}
		}
	})
}

// TestAuditsWaitTogether checks that when audits of one contract wait for the
// wallet, from announcements and from later logins, there is only one for all the
// logins, and the match is audited and goes on once.
func TestAuditsWaitTogether(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		a, _ := newTFirstAudit(t, side, nil, 0)
		status := a.match.Status
		running, state := auditsRunning(), a.state()
		a.tracker.wallets.toWallet.connectForTest(false)
		for i := range 6 {
			a.startAudit(t, i%2 == 0)
		}
		a.stillAuditing(t, 4, running, state) // 3 announcements, and one for the logins
		a.repairWallet()
		waitForAudits(t, running)
		a.tracker.mtx.RLock()
		audited := a.match.Status == status+1 && !a.match.MetaData.Proof.IsRevoked()
		a.tracker.mtx.RUnlock()
		if !audited {
			t.Fatalf("not audited: %s", a.state())
		}
		if !a.tickUntil(t, a.acted) {
			t.Errorf("the swap does not go on: %s", a.state())
		}
		for range 3 {
			a.tick(t)
		}
		if !a.acted() {
			t.Errorf("%d swaps, %d redemptions", a.from.swapCounter, a.to.redeemCounter)
		}
	})
}

// TestStatusAuditAgain checks that once a login's audit has ended without a result
// the next login starts another, and that one of another contract, coin or
// transaction does not wait for the first to end.
func TestStatusAuditAgain(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		a, w := newTFirstAudit(t, side, errors.New("test error"), 25)
		status := a.match.Status
		a.audit(t, true)
		if a.match.Status != status || w.left.Load() != 0 {
			t.Fatalf("%d failures left, %s", w.left.Load(), a.state())
		}
		running := auditsRunning()
		a.tracker.wallets.toWallet.connectForTest(false)
		a.startAudit(t, true)
		coinID, contract, txData := a.coinID, a.contract, tAuditTxData
		// Each differs from the one before in one field.
		a.contract = append(dex.Bytes{1}, contract...)
		a.startAudit(t, true)
		a.coinID = append(dex.Bytes{1}, coinID...)
		a.startAudit(t, true)
		tAuditTxData = append(dex.Bytes{1}, txData...)
		a.startAudit(t, true)
		tAuditTxData = txData
		a.stillAuditing(t, 4, running, a.state())
		a.tracker.wallets.toWallet.connectForTest(true)
		waitForAudits(t, running)
		a.tracker.mtx.RLock()
		defer a.tracker.mtx.RUnlock()
		if a.match.Status != status+1 {
			t.Error("not audited")
		}
	})
}

// tSwapFuncWallet calls a function before each swap.
type tSwapFuncWallet struct {
	*TXCWallet
	onSwap func()
}

func (w *tSwapFuncWallet) Swap(swaps *asset.Swaps) ([]asset.Receipt, asset.Coin, uint64, error) {
	w.onSwap()
	return w.TXCWallet.Swap(swaps)
}

// TestSwapWaitsForWallet checks that a swap that falls due while the wallet that
// pays it is not connected goes out once it is, though the time in which a failed
// swap is tried again has passed. A swap that fails while the wallet is not
// connected, not synced or has no peers is not the last either, does not count
// toward the tries there are without an audit stamp, and is told once.
func TestSwapWaitsForWallet(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		status := order.NewlyMatched
		if side == order.Taker {
			status = order.MakerSwapCast
		}
		a := newTAudit(t, side, status)
		a.allowSwap()
		stamp := uint64(time.Now().Add(-a.tracker.broadcastTimeout() - time.Minute).UnixMilli())
		auth := &a.match.MetaData.Proof.Auth
		auth.MatchStamp, auth.AuditStamp = stamp, stamp
		wallet := a.tracker.wallets.fromWallet
		set := func(connected, synced bool, peers int32) {
			wallet.mtx.Lock()
			wallet.hookedUp, wallet.syncStatus, wallet.peerCount = connected, &asset.SyncStatus{Synced: synced}, peers
			wallet.mtx.Unlock()
		}
		w := &tSwapFuncWallet{TXCWallet: a.from, onSwap: func() {}}
		wallet.Wallet = w
		notes := a.rig.core.NotificationFeed()
		defer notes.ReturnFeed()
		told := func() (n int) {
			for len(notes.C) > 0 {
				if (<-notes.C).Topic() == TopicSwapSendError {
					n++
				}
			}
			return n
		}
		check := func(name string, awayErrs, errCount int) {
			t.Helper()
			if a.match.swapAwayErrs != awayErrs || a.match.swapErrCount != errCount || a.match.swapErr != nil {
				t.Fatalf("%s: %d and %d swaps failed, error %v", name, a.match.swapAwayErrs, a.match.swapErrCount, a.match.swapErr)
			}
		}
		again := func() {
			a.match.exceptionMtx.Lock()
			if a.match.tickGovernor != nil {
				a.match.tickGovernor.Stop()
				a.match.tickGovernor = nil
			}
			a.match.exceptionMtx.Unlock()
			a.rig.core.tick(a.tracker)
		}

		a.from.swapErr = errors.New("test error")
		set(false, true, 1)
		again()
		again()
		check("not connected", 0, 0)
		if n := told(); n != 0 {
			t.Errorf("told %d times of a swap that was not tried", n)
		}
		set(true, false, 1)
		w.onSwap = func() { set(true, true, 1) } // synced by the time it has failed
		again()
		check("synced meanwhile", 1, 0)
		w.onSwap = func() { set(false, true, 1) }
		again()
		check("disconnected meanwhile", 2, 0)
		w.onSwap = func() {}
		set(true, true, 0)
		again()
		check("no peers", 3, 0)
		auth.AuditStamp = 0
		set(true, false, 1)
		for range tickCheckDivisions {
			again()
		}
		check("not synced", 3+tickCheckDivisions, 0)
		if n := told(); n != 1 {
			t.Errorf("told %d times, want once", n)
		}

		set(true, true, 1)
		if side == order.Taker { // the maker's time is counted from the match
			again()
			check("another error", 0, 1)
			if n := told(); n != 1 {
				t.Errorf("told %d times of another error, want once", n)
			}
		}
		a.from.swapErr = nil
		again()
		if a.match.Status != status+1 || a.match.swapAwayErrs != 0 {
			t.Errorf("%d and %d swaps failed, error %v, %s", a.match.swapAwayErrs, a.match.swapErrCount, a.match.swapErr, a.state())
		}
	})
}

// TestSwapWaitsForLateSwap checks that a swap whose coins hang on a late swap goes
// out with them once a block has the late one, though the time in which a failed
// swap is tried again has passed, and that the user is told once.
func TestSwapWaitsForLateSwap(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		status := order.NewlyMatched
		if side == order.Taker {
			status = order.MakerSwapCast
		}
		a := newTAudit(t, side, status)
		a.allowSwap()
		auth := &a.match.MetaData.Proof.Auth
		auth.MatchStamp = uint64(time.Now().Add(-a.tracker.broadcastTimeout() - time.Minute).UnixMilli())
		notes := a.rig.core.NotificationFeed()
		defer notes.ReturnFeed()
		a.from.swapErr = fmt.Errorf("test error: %w", asset.ErrLateSwap)
		tries := 0
		again := func() {
			a.match.exceptionMtx.Lock()
			if a.match.tickGovernor != nil {
				a.match.tickGovernor.Stop()
				a.match.tickGovernor = nil
			}
			a.match.exceptionMtx.Unlock()
			a.rig.core.tick(a.tracker)
			tries++
		}
		for _, auth.AuditStamp = range []uint64{auth.MatchStamp, 0} {
			for range tickCheckDivisions + 1 {
				again()
			}
		}
		if n := len(a.from.lastSwaps); n != tries || a.match.swapAwayErrs != tries || a.match.swapErrCount != 0 || a.match.swapErr != nil {
			t.Fatalf("%d swaps in %d tries, %d and %d failed, error %v", n, tries, a.match.swapAwayErrs, a.match.swapErrCount, a.match.swapErr)
		}
		told := 0
		for len(notes.C) > 0 {
			if (<-notes.C).Topic() == TopicSwapSendError {
				told++
			}
		}
		if told != 1 {
			t.Errorf("told %d times, want once", told)
		}
		a.from.swapErr = nil
		again()
		first, last := a.from.lastSwaps[0].Inputs, a.from.lastSwaps[tries-1].Inputs
		if a.match.Status != status+1 || a.match.swapAwayErrs != 0 || len(first) == 0 || !slices.EqualFunc(first, last, func(a, b asset.Coin) bool { return bytes.Equal(a.ID(), b.ID()) }) {
			t.Errorf("%s, %d swaps failed, paid with %v, want %v", a.state(), a.match.swapAwayErrs, last, first)
		}
	})
}

// TestFailedSwapIsLast checks that a swap that fails with a wallet that is ready,
// after the time in which it is tried again, is the last.
func TestFailedSwapIsLast(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		status := order.NewlyMatched
		if side == order.Taker {
			status = order.MakerSwapCast
		}
		a := newTAudit(t, side, status)
		a.allowSwap()
		stamp := uint64(time.Now().Add(-a.tracker.broadcastTimeout() - time.Minute).UnixMilli())
		auth := &a.match.MetaData.Proof.Auth
		auth.MatchStamp, auth.AuditStamp = stamp, stamp
		a.from.swapErr = errors.New("test error")
		a.rig.core.tick(a.tracker)
		if a.match.swapErr == nil || a.match.swapErrCount != 1 || a.match.swapAwayErrs != 0 {
			t.Errorf("%d and %d swaps failed, error %v", a.match.swapAwayErrs, a.match.swapErrCount, a.match.swapErr)
		}
	})
}

// TestLateSwapChecks checks that a swap that waited for the wallet goes out only if
// the server says, once the wallet is back, that the match is still active, and if
// it is not too late for it.
func TestLateSwapChecks(t *testing.T) {
	for _, tt := range []struct {
		name                                    string
		revoked, told, late, expired, takerOnly bool
	}{
		{name: "active"},
		{name: "revoked, not told", revoked: true},
		{name: "revoked, told", revoked: true, told: true},
		{name: "too late for our lock time", late: true},
		{name: "the maker's swap expired", expired: true, takerOnly: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bothSides(t, func(t *testing.T, side order.MatchSide) {
				if tt.takerOnly && side == order.Maker {
					t.Skip("the maker swaps first")
				}
				a, questions := newTAsk(t, side)
				status, wallet := a.match.Status, a.tracker.wallets.fromWallet
				// The last answer is from before the wallet went.
				a.match.activeAsked = time.Now().Round(0).Add(-activeMatchAge)
				wallet.connectForTest(false)
				a.tick(t)
				if a.swaps() != 0 || a.asking() || a.match.MetaData.Proof.IsRevoked() {
					t.Fatalf("%d swaps, asking %t, %s", a.swaps(), a.asking(), a.state())
				}
				a.tracker.mtx.Lock()
				if tt.told {
					if err := a.tracker.revokeMatch(a.match.MatchID, true); err != nil {
						t.Error(err)
					}
				}
				if tt.late {
					stamp := uint64(time.Now().Add(-a.tracker.lockTimeTaker).UnixMilli())
					a.match.MetaData.Proof.Auth.MatchStamp, a.match.MetaData.Stamp = stamp, stamp
				}
				if tt.expired {
					a.to.contractLockTime = time.Now().Add(-time.Minute)
				}
				a.tracker.mtx.Unlock()
				a.tick(t)
				if tt.late || tt.expired { // the wallet is not needed to tell
					if !a.match.MetaData.Proof.SelfRevoked {
						t.Errorf("not revoked while the wallet is away: %s", a.state())
					}
				}

				wallet.connectForTest(true)
				a.tick(t)
				if n := a.swaps(); n != 0 {
					t.Fatalf("%d swaps without a question", n)
				}
				if tt.told || tt.late || tt.expired {
					if a.asking() || !a.match.MetaData.Proof.IsRevoked() {
						t.Errorf("asking %t, %s", a.asking(), a.state())
					}
					return
				}
				nextQuestion(t, questions).answer([]*msgjson.MatchStatusResult{
					{MatchID: a.match.MatchID[:], Status: uint8(status), Active: !tt.revoked}}, nil)
				waitUntil(t, "end of the question", func() bool { return !a.asking() })
				if !tt.revoked {
					waitUntil(t, "swap", func() bool { return a.swaps() == 1 })
					return
				}
				a.tick(t)
				a.tracker.mtx.RLock()
				defer a.tracker.mtx.RUnlock()
				if a.from.swapCounter != 0 || !a.match.MetaData.Proof.ServerRevoked {
					t.Errorf("%d swaps, revoked by the server %t", a.from.swapCounter, a.match.MetaData.Proof.ServerRevoked)
				}
			})
		})
	}
}

// TestAuditWaitEnds checks that an audit that waits for the wallet ends when the
// match is revoked and when the client stops, and that nothing is sent for it
// when the wallet comes back after that.
func TestAuditWaitEnds(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		for _, byStatus := range []bool{false, true} {
			for _, stop := range []bool{false, true} {
				t.Run(fmt.Sprintf("by status=%t/stop=%t", byStatus, stop), func(t *testing.T) {
					a, _ := newTFirstAudit(t, side, nil, 0)
					status, wallet := a.match.Status, a.tracker.wallets.toWallet
					running, state := auditsRunning(), a.state()
					wallet.connectForTest(false)
					a.startAudit(t, byStatus)
					a.stillAuditing(t, 1, running, state)

					if stop {
						a.rig.shutdown()
					} else {
						a.tracker.mtx.Lock()
						err := a.tracker.revokeMatch(a.match.MatchID, true)
						a.tracker.mtx.Unlock()
						if err != nil {
							t.Fatal(err)
						}
					}
					waitForAudits(t, running)
					wallet.connectForTest(true)
					time.Sleep(50 * time.Millisecond)
					if !stop {
						a.rig.core.tick(a.tracker)
					}
					a.tracker.mtx.RLock()
					defer a.tracker.mtx.RUnlock()
					if a.from.swapCounter != 0 || a.to.redeemCounter != 0 {
						t.Errorf("%d swaps, %d redemptions", a.from.swapCounter, a.to.redeemCounter)
					}
					if a.match.Status != status || a.match.MetaData.Proof.SelfRevoked || a.match.MetaData.Proof.ServerRevoked == stop {
						t.Errorf("wrong status or revocation: %v, %+v", a.match.Status, a.match.MetaData.Proof)
					}
				})
			}
		}
	})
}

// TestNoWalletIsNoAuditError checks that the time without a wallet does not count
// toward the tries that an audit has with other errors.
func TestNoWalletIsNoAuditError(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		const failures = 20 // of the 24 there are
		a, w := newTFirstAudit(t, side, errors.New("test error"), failures)
		status, wallet := a.match.Status, a.tracker.wallets.toWallet
		w.onAudit = func(_, _, _ dex.Bytes, _ bool) {
			if w.left.Load() == failures/2 {
				wallet.connectForTest(false)
			}
		}
		running := auditsRunning()
		a.startAudit(t, false)
		waitUntil(t, "failed try", func() bool { return !wallet.connected() })
		a.stillAuditing(t, 1, running, a.state())
		wallet.connectForTest(true)
		waitForAudits(t, running)
		a.tracker.mtx.RLock()
		defer a.tracker.mtx.RUnlock()
		if a.match.Status != status+1 {
			t.Errorf("not audited, %d failures left", w.left.Load())
		}
	})
}

// TestResumedAuditWaitsForWallet checks that the search for a contract that was
// audited before a restart also waits for the wallet, does not leave an error that
// blocks the match, and takes a repaired wallet, and that the user is warned once.
func TestResumedAuditWaitsForWallet(t *testing.T) {
	for _, tt := range []struct {
		side     order.MatchSide
		status   order.MatchStatus
		warnings int
		revoked  bool // while the wallet is away
	}{
		{order.Taker, order.MakerSwapCast, 0, false},
		{order.Maker, order.TakerSwapCast, 1, false}, // we have to redeem
		{order.Maker, order.TakerSwapCast, 1, true},
	} {
		t.Run(fmt.Sprintf("%v/revoked=%t", tt.side, tt.revoked), func(t *testing.T) {
			a := newTAudit(t, tt.side, tt.status)
			a.allowSwap()
			a.from.fundingCoins = asset.Coins{a.tracker.change}
			a.store(t)
			w := &tLateAuditWallet{TXCWallet: a.to, err: errors.New("test error")}
			w.left.Store(1 << 30)
			wallet := a.tracker.wallets.toWallet
			wallet.Wallet = w
			a.tracker = a.restart(t)
			a.match = a.tracker.matches[a.match.MatchID]
			a.match.counterSwap, a.tracker.readyToTick = nil, false
			a.match.checkServerRevoke = false // the server listed it at the login
			notes := a.rig.core.NotificationFeed()
			defer notes.ReturnFeed()
			tries := int32(3)
			if tt.warnings != 0 {
				tries = 25 // one before the search, and 24 of it: the next one warns
			}
			w.onAudit = func(_, _, _ dex.Bytes, _ bool) {
				if w.left.Load() == 1<<30-tries+1 {
					wallet.connectForTest(false)
				}
			}
			running := auditsRunning()
			if !a.rig.core.resumeTrade(a.tracker, a.rig.crypter, make(map[uint32]bool), make(assetMap)) {
				t.Fatal("not resumed")
			}
			waitUntil(t, "failed try", func() bool { return !wallet.connected() })
			if tt.revoked {
				a.tracker.mtx.Lock()
				if err := a.tracker.revokeMatch(a.match.MatchID, true); err != nil {
					t.Error(err)
				}
				a.tracker.mtx.Unlock()
			}
			a.stillAuditing(t, 1, running, a.state())
			if tt.warnings != 0 { // it comes with the next error of a wallet
				wallet.connectForTest(true)
				waitUntil(t, "another try", func() bool { return w.left.Load() < 1<<30-tries-1 })
			}
			a.repairWallet()
			waitForAudits(t, running)
			a.tracker.mtx.RLock()
			swapErr := a.match.swapErr
			a.tracker.mtx.RUnlock()
			if swapErr != nil {
				t.Errorf("the match is blocked: %v", swapErr)
			}
			if !a.tickUntil(t, a.acted) {
				t.Errorf("the swap does not go on: %s", a.state())
			}
			var warnings int
			for len(notes.C) > 0 {
				switch topic := (<-notes.C).Topic(); topic {
				case TopicAuditTrouble:
					warnings++
				case TopicMatchRecoveryError:
					t.Errorf("note %s", topic)
				}
			}
			if warnings != tt.warnings {
				t.Errorf("%d warnings, want %d", warnings, tt.warnings)
			}
		})
	}
}

// TestResumeAfterAudit checks that a trade which is resumed after its contract was
// audited, as when the wallet comes back during a search, is not blocked if the
// wallet cannot audit the contract again.
func TestResumeAfterAudit(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		a, w := newTFirstAudit(t, side, errors.New("test error"), 0)
		a.from.fundingCoins = asset.Coins{a.tracker.change}
		a.tracker.readyToTick = false
		a.audit(t, false)
		w.left.Store(1 << 30)
		running := auditsRunning()
		if !a.rig.core.resumeTrade(a.tracker, a.rig.crypter, make(map[uint32]bool), make(assetMap)) {
			t.Fatal("not resumed")
		}
		if n := auditsRunning(); n != running {
			t.Error("searching for an audited contract")
			w.left.Store(0)
			waitForAudits(t, running)
		}
		a.tracker.mtx.RLock()
		swapErr := a.match.swapErr
		a.tracker.mtx.RUnlock()
		if swapErr != nil {
			t.Errorf("the match is blocked: %v", swapErr)
		}
		if !a.tickUntil(t, a.acted) {
			t.Errorf("the swap does not go on: %s", a.state())
		}
	})
}
