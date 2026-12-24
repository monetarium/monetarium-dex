//go:build !harness && !botlive

package core

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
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

// audit has the contract audited, as the server's audit message or its match
// status on a reconnect does, and waits for the end.
func (a *tAudit) audit(t *testing.T, byStatus bool) {
	t.Helper()
	running := auditsRunning()
	coinID, contract := msgjson.Bytes(a.coinID), msgjson.Bytes(a.contract)
	if byStatus {
		resolve := resolveMissedMakerAudit
		if a.match.Side == order.Maker {
			resolve = resolveMissedTakerAudit
		}
		a.tracker.mtx.Lock()
		resolve(a.rig.dc, a.tracker, a.match, &msgjson.MatchStatusResult{MakerSwap: coinID, MakerContract: contract,
			TakerSwap: coinID, TakerContract: contract})
		a.tracker.mtx.Unlock()
	} else {
		oid := a.tracker.ID()
		audit := &msgjson.Audit{OrderID: oid[:], MatchID: a.match.MatchID[:], Time: uint64(time.Now().UnixMilli()),
			CoinID: coinID, Contract: contract}
		sign(tDexPriv, audit)
		if err := a.tracker.processAuditMsg(1, audit); err != nil {
			t.Fatalf("audit message error: %v", err)
		}
	}
	waitForAudits(t, running)
	a.tracker.mtx.Lock() // for the race detector: the audit's writes come before
	a.tracker.mtx.Unlock()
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

					a.audit(t, byStatus)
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
				{"not connected", nil, 0, false},
			} {
				t.Run(fmt.Sprintf("%v/by status=%t/%s", side, byStatus, tt.name), func(t *testing.T) {
					a, _ := newTFirstAudit(t, side, tt.err, tt.failures)
					status, wallet := a.match.Status, a.tracker.wallets.toWallet
					connect := func(hookedUp bool) {
						wallet.mtx.Lock()
						wallet.hookedUp = hookedUp
						wallet.mtx.Unlock()
					}
					connect(tt.err != nil)
					notes := a.rig.core.NotificationFeed()
					defer notes.ReturnFeed()

					a.audit(t, byStatus)
					if passed := a.match.Status == status+1; passed != tt.passes || a.match.MetaData.Proof.IsRevoked() {
						t.Errorf("passed %t, %s", passed, a.state())
					}
					if !tt.passes {
						connect(true)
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
