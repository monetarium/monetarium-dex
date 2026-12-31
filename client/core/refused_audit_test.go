//go:build !harness && !botlive

package core

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
)

// newTFirstAudit creates a match that waits for the audit of the counterparty's
// contract, with a wallet that fails a number of audits with err.
func newTFirstAudit(t *testing.T, side order.MatchSide, err error, failures int32) (*tAudit, *tLateAuditWallet) {
	status := order.NewlyMatched
	if side == order.Maker {
		status = order.MakerSwapCast
	}
	a := newTAudit(t, side, status)
	a.allowSwap()
	w := &tLateAuditWallet{TXCWallet: a.to, err: err}
	w.left.Store(failures)
	a.tracker.wallets.toWallet.Wallet = w
	return a, w
}

// audit has the contract audited and waits for the end.
func (a *tAudit) audit(t *testing.T, byStatus bool) {
	t.Helper()
	running := auditsRunning()
	a.startAudit(t, byStatus)
	waitForAudits(t, running)
	a.tracker.mtx.Lock() // for the race detector: the audit's writes come before
	a.tracker.mtx.Unlock()
}

// tAuditTxData is the transaction that startAudit gives with the contract.
var tAuditTxData = dex.Bytes{1, 2, 3}

// startAudit has the contract audited, as the server's audit message or its match
// status on a reconnect does.
func (a *tAudit) startAudit(t *testing.T, byStatus bool) {
	t.Helper()
	coinID, contract := a.coinID, a.contract
	if byStatus {
		resolve := resolveMissedMakerAudit
		if a.match.Side == order.Maker {
			resolve = resolveMissedTakerAudit
		}
		a.tracker.mtx.Lock()
		theirs := &msgjson.MatchStatusResult{MakerSwap: coinID, MakerContract: contract, MakerTxData: tAuditTxData,
			TakerSwap: encode.RandomBytes(36), TakerContract: encode.RandomBytes(75), TakerTxData: encode.RandomBytes(100)}
		if a.match.Side == order.Maker {
			theirs.MakerSwap, theirs.TakerSwap = theirs.TakerSwap, theirs.MakerSwap
			theirs.MakerContract, theirs.TakerContract = theirs.TakerContract, theirs.MakerContract
			theirs.MakerTxData, theirs.TakerTxData = theirs.TakerTxData, theirs.MakerTxData
		}
		resolve(a.rig.dc, a.tracker, a.match, theirs)
		a.tracker.mtx.Unlock()
	} else {
		oid := a.tracker.ID()
		audit := &msgjson.Audit{OrderID: oid[:], MatchID: a.match.MatchID[:], Time: uint64(time.Now().UnixMilli()),
			CoinID: coinID, Contract: contract, TxData: tAuditTxData}
		sign(tDexPriv, audit)
		if err := a.tracker.processAuditMsg(1, audit); err != nil {
			t.Fatalf("audit message error: %v", err)
		}
	}
}

// refusals returns the details of the notes about a refused contract.
func refusals(t *testing.T, notes *NoteFeed) (details []string) {
	for len(notes.C) > 0 {
		if note := <-notes.C; note.Topic() == TopicAuditRefused {
			if note.Severity() != db.ErrorLevel {
				t.Errorf("severity %v", note.Severity())
			}
			details = append(details, note.Details())
		}
	}
	return details
}

// TestRefusedAudit checks that a contract which can never pass the audit is
// refused at once, that the user is told, once, and that we send nothing for it.
// If the server's audit message named it, another contract may still pass.
func TestRefusedAudit(t *testing.T) {
	for _, tt := range []struct {
		name      string
		makerOnly bool
		spoil     func(info *asset.AuditInfo)
	}{
		{"invalid transaction", false, nil},
		{"other address", false, func(info *asset.AuditInfo) { info.Recipient = "another address" }},
		{"low value", false, func(info *asset.AuditInfo) { info.Coin = &tCoin{id: info.Coin.ID(), val: info.Coin.Value() - 1} }},
		{"early lock time", false, func(info *asset.AuditInfo) { info.Expiration = info.Expiration.Add(-time.Minute) }},
		{"immature output", false, func(info *asset.AuditInfo) { info.MaybeImmature = true }},
		{"other secret hash", true, func(info *asset.AuditInfo) { info.SecretHash = encode.RandomBytes(32) }},
	} {
		for _, side := range []order.MatchSide{order.Taker, order.Maker} {
			if tt.makerOnly && side == order.Taker {
				continue // the taker has no other hash to compare with
			}
			for _, byStatus := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%v/by status=%t", tt.name, side, byStatus), func(t *testing.T) {
					a, w := newTFirstAudit(t, side, fmt.Errorf("%w: test", asset.ErrInvalidTxData), 0)
					good, status := a.to.auditInfo, a.match.Status
					if tt.spoil != nil {
						bad := *good
						tt.spoil(&bad)
						a.to.auditInfo = &bad
					} else {
						w.left.Store(2) // one for each audit
					}
					notes := a.rig.core.NotificationFeed()
					defer notes.ReturnFeed()

					stored := make(chan order.MatchStatus, 10)
					a.rig.db.updateMatchChan = stored
					a.audit(t, byStatus)
					if byStatus && len(stored) == 0 {
						t.Error("the revocation is not stored")
					}
					a.rig.db.updateMatchChan = nil
					if tt.spoil == nil && w.left.Load() != 1 {
						t.Errorf("%d tries, want 1", 2-w.left.Load())
					}
					a.rig.core.tick(a.tracker)
					if a.match.Status != status || a.from.swapCounter != 0 || a.to.redeemCounter != 0 {
						t.Errorf("%d swaps, %d redemptions, %s", a.from.swapCounter, a.to.redeemCounter, a.state())
					}
					if revoked := a.match.MetaData.Proof.SelfRevoked; revoked != byStatus {
						t.Errorf("revoked %t", revoked)
					}
					a.audit(t, byStatus)
					if details := refusals(t, notes); len(details) != 1 {
						t.Errorf("notes %q, want one", details)
					}
					if byStatus {
						return
					}
					a.to.auditInfo = good
					a.audit(t, false)
					if a.match.Status != status+1 {
						t.Errorf("a revised contract does not pass: %s", a.state())
					}
				})
			}
		}
	}
}

// TestFailedAuditNotRefused checks that an audit which fails since the wallet has
// not found the contract, or cannot look for it, does not count as refused: the
// user is not told so, the match is not revoked and can still be audited.
func TestFailedAuditNotRefused(t *testing.T) {
	for _, side := range []order.MatchSide{order.Taker, order.Maker} {
		for _, byStatus := range []bool{false, true} {
			for _, tt := range []struct {
				name     string
				err      error
				failures int32
				passes   bool // in the end, by itself
			}{
				{"not found at first", asset.CoinNotFoundError, 40, true},
				{"no block at first", errors.New("no block"), 20, true},
				{"no peers", errors.New("no peers"), 25, false},
			} {
				t.Run(fmt.Sprintf("%v/by status=%t/%s", side, byStatus, tt.name), func(t *testing.T) {
					a, _ := newTFirstAudit(t, side, tt.err, tt.failures)
					status := a.match.Status
					notes := a.rig.core.NotificationFeed()
					defer notes.ReturnFeed()

					a.audit(t, byStatus)
					if passed := a.match.Status == status+1; passed != tt.passes || a.match.MetaData.Proof.IsRevoked() {
						t.Errorf("passed %t, %s", passed, a.state())
					}
					if !tt.passes {
						a.audit(t, byStatus)
						if a.match.Status != status+1 {
							t.Errorf("the next audit does not pass: %s", a.state())
						}
					}
					if details := refusals(t, notes); len(details) != 0 {
						t.Errorf("notes %s", strings.Join(details, "; "))
					}
				})
			}
		}
	}
}

// TestInvalidContractAfterRestart checks that after a restart the search for the
// counterparty's contract ends at once if the data on record is invalid, that the
// user is told, and that our swap is still refunded.
func TestInvalidContractAfterRestart(t *testing.T) {
	for _, side := range []order.MatchSide{order.Taker, order.Maker} {
		a := newTAudit(t, side, order.TakerSwapCast)
		a.store(t)
		w := &tLateAuditWallet{TXCWallet: a.to, err: asset.ErrInvalidTxData}
		w.left.Store(1 << 30)
		a.tracker.wallets.toWallet.Wallet = w
		a.tracker = a.restart(t)
		a.match = a.tracker.matches[a.match.MatchID]
		a.match.counterSwap, a.tracker.readyToTick = nil, false
		notes := a.rig.core.NotificationFeed()
		defer notes.ReturnFeed()
		running := auditsRunning()
		if !a.rig.core.resumeTrade(a.tracker, a.rig.crypter, make(map[uint32]bool), make(assetMap)) {
			t.Fatal("not resumed")
		}
		waitForAudits(t, running)
		if tries := 1<<30 - w.left.Load(); tries != 2 { // one before the search
			t.Errorf("%v: %d tries, want 2", side, tries)
		}
		var told int
		for len(notes.C) > 0 {
			if (<-notes.C).Topic() == TopicMatchRecoveryError {
				told++
			}
		}
		if told != 1 {
			t.Errorf("%v: told %d times, want once", side, told)
		}
		a.from.contractExpired, a.from.refundCoin = true, encode.RandomBytes(36)
		if !a.tickUntil(t, func() bool { return len(a.match.MetaData.Proof.RefundCoin) != 0 }) {
			t.Errorf("%v: not refunded, %s", side, a.state())
		}
	}
}

// TestRefusedAuditAfterGoodOne checks that a contract which is refused after
// another one has passed changes nothing and is not reported.
func TestRefusedAuditAfterGoodOne(t *testing.T) {
	for _, side := range []order.MatchSide{order.Taker, order.Maker} {
		a, w := newTFirstAudit(t, side, asset.ErrInvalidTxData, 0)
		notes := a.rig.core.NotificationFeed()
		defer notes.ReturnFeed()
		a.audit(t, false)
		before := a.state()
		w.left.Store(1)
		a.audit(t, false)
		if after := a.state(); after != before {
			t.Errorf("the match changed\nfrom %s\nto   %s", before, after)
		}
		if details := refusals(t, notes); len(details) != 0 {
			t.Errorf("notes %q", details)
		}
	}
}

// TestMissingTxDataAskedAgain checks that a contract that the server sends without
// its transaction changes nothing, and that the server is asked again, by one
// question at a time, until the transaction is there, the match is revoked, or
// the connection, the login or the client ends.
func TestMissingTxDataAskedAgain(t *testing.T) {
	retry := txDataRetry
	if retry != 30*time.Second { // the server gives us only its broadcast timeout to act
		t.Errorf("asked again after %v", retry)
	}
	txDataRetry = 100 * time.Millisecond
	defer func() { txDataRetry = retry }()
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		for _, end := range []string{"found", "revoked by the server", "revoked", "connection lost", "new login", "logged out", "locked", "moved on during a question", "stop"} {
			t.Run(end, func(t *testing.T) {
				a, _ := newTFirstAudit(t, side, nil, 0)
				a.rig.acct.privKey, a.rig.acct.isAuthed = tDexPriv, true // logged in
				questions := a.questions()
				status := a.match.Status
				answer := func(txData []byte) *msgjson.MatchStatusResult {
					return &msgjson.MatchStatusResult{MatchID: a.match.MatchID[:], Status: uint8(status + 1), Active: true,
						MakerSwap: a.coinID, MakerContract: a.contract, MakerTxData: txData,
						TakerSwap: a.coinID, TakerContract: a.contract, TakerTxData: txData}
				}
				running, before := auditsRunning(), a.state()
				unchanged := func() {
					t.Helper()
					waitForAudits(t, running)
					if after := a.state(); after != before {
						t.Fatalf("the match changed\nfrom %s\nto   %s", before, after)
					}
				}
				a.tracker.mtx.Lock()
				for range 2 {
					a.rig.core.resolveConflictWithServerData(a.rig.dc, a.tracker, a.match, answer(nil))
				}
				a.tracker.mtx.Unlock()
				unchanged()

				q := nextQuestion(t, questions)
				time.Sleep(2 * txDataRetry)
				if len(questions) != 0 {
					t.Error("two questions at once")
				}
				if len(q.reqs) != 1 || !bytes.Equal(q.reqs[0].MatchID, a.match.MatchID[:]) {
					t.Fatalf("asked for %+v", q.reqs)
				}
				q.answer([]*msgjson.MatchStatusResult{answer(nil)}, nil)
				waitUntil(t, "wait for the next question", func() bool {
					a.tracker.mtx.Lock()
					defer a.tracker.mtx.Unlock()
					if a.match.txDataWaits != 3 {
						return false
					}
					switch end {
					case "revoked":
						a.match.MetaData.Proof.ServerRevoked = true
					case "connection lost":
						atomic.AddUint32(&a.rig.dc.connLosses, 1)
					case "new login":
						atomic.AddUint32(&a.rig.dc.connLosses, 1)
						a.rig.core.resolveConflictWithServerData(a.rig.dc, a.tracker, a.match, answer(nil))
					case "logged out":
						a.rig.dc.acct.unAuth()
					case "locked":
						a.rig.dc.acct.lock()
					}
					return true
				})
				switch end {
				case "stop":
					a.rig.shutdown()
				case "revoked by the server":
					q = nextQuestion(t, questions)
					srvData := answer([]byte{1})
					srvData.Active = false
					// A wallet is replaced meanwhile, as in updateAssetWalletRefs, for
					// the race detector.
					from, to := a.tracker.wallets.fromWallet, a.tracker.wallets.toWallet
					stop, stopped := make(chan struct{}), make(chan struct{})
					defer func() { close(stop); <-stopped }()
					go func() {
						defer close(stopped)
						for {
							select {
							case <-stop:
								return
							default:
								a.tracker.mtx.Lock()
								a.tracker.wallets.fromWallet, a.tracker.wallets.toWallet = from, to
								a.tracker.mtx.Unlock()
							}
						}
					}()
					q.answer([]*msgjson.MatchStatusResult{srvData}, nil)
					waitUntil(t, "revoked match", func() bool {
						a.tracker.mtx.RLock()
						defer a.tracker.mtx.RUnlock()
						return a.match.MetaData.Proof.ServerRevoked && a.match.revokeHandled
					})
				case "moved on during a question":
					q = nextQuestion(t, questions)
					a.tracker.mtx.Lock()
					a.match.Status++
					a.tracker.mtx.Unlock()
					q.answer(nil, msgjson.NewError(msgjson.RPCInternalError, "DB error"))
				case "found", "new login":
					q = nextQuestion(t, questions)
					q.answer(nil, msgjson.NewError(msgjson.RPCInternalError, "DB error"))
					q = nextQuestion(t, questions)
					unchanged()
					q.answer([]*msgjson.MatchStatusResult{answer([]byte{1})}, nil)
					waitForMatchStatus(t, a.tracker, a.match.MatchID, status+1)
				}
				time.Sleep(3 * txDataRetry)
				if len(questions) != 0 {
					t.Error("asked again")
				}
			})
		}
	})
}

// TestNoWaitForTxData checks that a conflict that is not a missed audit, or that
// comes without the contract, is settled at once, though the answer has no
// transaction.
func TestNoWaitForTxData(t *testing.T) {
	for _, tt := range []struct {
		side          order.MatchSide
		ours, servers order.MatchStatus
		noContract    bool
	}{
		{order.Maker, order.NewlyMatched, order.MakerSwapCast, false},
		{order.Taker, order.MakerSwapCast, order.TakerSwapCast, false},
		{order.Taker, order.TakerSwapCast, order.MakerSwapCast, false},
		{order.Maker, order.MakerRedeemed, order.TakerSwapCast, false},
		{order.Taker, order.NewlyMatched, order.TakerSwapCast, false},
		{order.Maker, order.MakerSwapCast, order.MakerRedeemed, false},
		{order.Taker, order.NewlyMatched, order.MakerSwapCast, true},
		{order.Maker, order.MakerSwapCast, order.TakerSwapCast, true},
	} {
		t.Run(fmt.Sprintf("%v/%v/%v/no contract=%t", tt.side, tt.ours, tt.servers, tt.noContract), func(t *testing.T) {
			a := newTAudit(t, tt.side, tt.ours)
			contract := a.contract
			if tt.noContract {
				contract = nil
			}
			a.tracker.mtx.Lock()
			defer a.tracker.mtx.Unlock()
			a.rig.core.resolveConflictWithServerData(a.rig.dc, a.tracker, a.match, &msgjson.MatchStatusResult{
				MatchID: a.match.MatchID[:], Status: uint8(tt.servers), Active: true,
				MakerSwap: a.coinID, MakerContract: contract, TakerSwap: a.coinID, TakerContract: contract})
			if !a.match.MetaData.Proof.SelfRevoked || a.match.txDataWaits != 0 {
				t.Errorf("revoked %t, %d waits", a.match.MetaData.Proof.SelfRevoked, a.match.txDataWaits)
			}
		})
	}
}

// TestImmatureContractAfterRestart checks that a restart does not keep us from
// redeeming a contract that was audited before, though the wallet reports that it
// may be immature, also if the wallet does not find it at once.
func TestImmatureContractAfterRestart(t *testing.T) {
	for _, failures := range []int32{0, 1} {
		a := newTAudit(t, order.Taker, order.MakerRedeemed)
		a.store(t)
		info := *a.to.auditInfo
		info.MaybeImmature = true
		a.to.auditInfo = &info
		w := &tLateAuditWallet{TXCWallet: a.to, err: errors.New("test error")}
		w.left.Store(failures)
		a.tracker.wallets.toWallet.Wallet = w
		a.tracker = a.restart(t)
		a.match = a.tracker.matches[a.match.MatchID]
		a.match.counterSwap, a.tracker.readyToTick = nil, false
		running := auditsRunning()
		if !a.rig.core.resumeTrade(a.tracker, a.rig.crypter, make(map[uint32]bool), make(assetMap)) {
			t.Fatal("not resumed")
		}
		waitForAudits(t, running)
		a.tracker.mtx.Lock()
		a.tracker.readyToTick = true
		a.tracker.mtx.Unlock()
		if !a.tickUntil(t, func() bool { return a.to.redeemCounter == 1 }) {
			t.Fatalf("%d failures: %d redemptions, want 1: %s", failures, a.to.redeemCounter, a.state())
		}
	}
}
