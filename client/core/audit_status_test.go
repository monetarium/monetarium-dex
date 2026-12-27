//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/calc"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
)

// tAudit is a match of a DCR sell order of three lots, one of them matched, and
// the counterparty's BTC contract.
type tAudit struct {
	rig      *testRig
	tracker  *trackedTrade
	match    *matchTracker
	from, to *TXCWallet
	coinID   dex.Bytes
	contract dex.Bytes
}

// newTAudit creates a match that got to status the usual way: what each side
// has sent by then is recorded, and the order's change coin funds its next swap.
func newTAudit(t *testing.T, side order.MatchSide, status order.MatchStatus) *tAudit {
	t.Helper()
	rig := newTestRig()
	t.Cleanup(rig.shutdown)
	fromWallet, from := newTWallet(tUTXOAssetA.ID)
	toWallet, to := newTWallet(tUTXOAssetB.ID)
	fromWallet.Wallet = &TFeeRater{from, tMaxFeeRate} // refunds go out in the tick
	rig.core.wallets[tUTXOAssetA.ID], rig.core.wallets[tUTXOAssetB.ID] = fromWallet, toWallet
	walletSet, _, _, _ := rig.core.walletSet(rig.dc, tUTXOAssetA.ID, tUTXOAssetB.ID, true)

	lo, dbOrder, preImg, addr := makeLimitOrder(rig.dc, true, 3*dcrBtcLotSize, dcrBtcRateStep*10)
	dbOrder.MetaData.Status = order.OrderStatusBooked
	change := &tCoin{id: encode.RandomBytes(36), val: 2 * dcrBtcLotSize}
	dbOrder.MetaData.ToSwapConf = tUTXOAssetB.SwapConf
	tracker := newTrackedTrade(dbOrder, preImg, rig.dc, rig.core.lockTimeTaker, rig.core.lockTimeMaker,
		rig.db, rig.queue, walletSet, nil, rig.core.notify, rig.core.formatDetails)
	tracker.redeemFeeSuggestion.stamp = time.Now() // no fee_rate request for the redeem
	tracker.metaData.ChangeCoin = change.id
	tracker.coins[hex.EncodeToString(change.id)] = change
	tracker.change, tracker.changeLocked = change, true
	rig.dc.trades[tracker.ID()] = tracker

	now := time.Now().Truncate(time.Millisecond)
	stamp := uint64(now.UnixMilli())
	match := &matchTracker{
		prefix: lo.Prefix(),
		trade:  lo.Trade(),
		// The server has just said so. TestAskBeforeSwap has the question.
		activeAsked: time.Now(),
		MetaMatch: db.MetaMatch{
			MetaData: &db.MatchMetaData{
				DEX:   rig.dc.acct.host,
				Base:  tUTXOAssetA.ID,
				Quote: tUTXOAssetB.ID,
				Stamp: stamp,
				Proof: db.MatchProof{Auth: db.MatchAuth{MatchStamp: stamp, AuditStamp: stamp, InitSig: []byte{1}, RedeemSig: []byte{1}}},
			},
			UserMatch: &order.UserMatch{
				OrderID:     lo.ID(),
				MatchID:     ordertest.RandomMatchID(),
				Side:        side,
				Address:     ordertest.RandomAddress(),
				Status:      status,
				Quantity:    dcrBtcLotSize,
				Rate:        dcrBtcRateStep * 10,
				FeeRateSwap: tMaxFeeRate,
			},
		},
	}
	tracker.matches[match.MatchID] = match

	a := &tAudit{rig: rig, tracker: tracker, match: match, from: from, to: to,
		coinID: encode.RandomBytes(36), contract: encode.RandomBytes(75)}
	secret, lockTime := encode.RandomBytes(32), tracker.lockTimeMaker
	if side == order.Maker {
		lockTime = tracker.lockTimeTaker
	}
	secretHash := encode.RandomBytes(32)
	to.auditInfo = &asset.AuditInfo{
		Recipient:  addr,
		Coin:       &tCoin{id: a.coinID, val: calc.BaseToQuote(match.Rate, match.Quantity)},
		Contract:   a.contract,
		SecretHash: secretHash,
		Expiration: encode.DropMilliseconds(now.Add(lockTime)),
	}
	to.contractLockTime = now.Add(lockTime)
	from.contractLockTime = now.Add(rig.core.lockTimeTaker)
	to.setConfs(a.coinID, tUTXOAssetB.SwapConf, nil)
	to.redeemCoins = []dex.Bytes{encode.RandomBytes(36)}
	to.confirmRedemptionResult = &asset.ConfirmRedemptionStatus{Req: 1}

	proof := &match.MetaData.Proof
	theirs, ours := &proof.MakerSwap, &proof.TakerSwap
	audited, swapped := order.MakerSwapCast, order.TakerSwapCast
	if side == order.Maker {
		theirs, ours = ours, theirs
		audited, swapped = swapped, audited
		proof.Secret = secret
		proof.SecretHash = secretHash
	}
	if status >= audited {
		proof.SecretHash = secretHash
		*theirs = order.CoinID(a.coinID)
		proof.CounterContract = a.contract
		match.counterSwap = to.auditInfo
	}
	if status >= swapped {
		*ours = encode.RandomBytes(36)
		proof.ContractData = encode.RandomBytes(36)
		from.setConfs(dex.Bytes(*ours), 0, nil)
	}
	if status >= order.MakerRedeemed {
		proof.MakerRedeem = encode.RandomBytes(36)
		proof.Secret = secret
	}
	if status >= order.MatchComplete && side == order.Taker {
		proof.TakerRedeem = encode.RandomBytes(36)
	}
	if status >= order.MatchComplete || status == order.MakerRedeemed && side == order.Maker {
		toWallet.Wallet = &tSpentWallet{TXCWallet: to, spent: a.coinID} // we redeemed their contract
	}
	return a
}

// allowSwap lets the wallet send one more swap.
func (a *tAudit) allowSwap() (coinID, contract dex.Bytes) {
	coinID, contract = encode.RandomBytes(36), encode.RandomBytes(36)
	a.from.swapReceipts = []asset.Receipt{&tReceipt{coin: &tCoin{id: coinID}, contract: contract}}
	return
}

// otherContract makes the wallet find another contract of the counterparty,
// valid too and with the same secret hash.
func (a *tAudit) otherContract() (coinID, contract dex.Bytes) {
	coinID, contract = encode.RandomBytes(36), encode.RandomBytes(75)
	info := *a.to.auditInfo
	info.Coin = &tCoin{id: coinID, val: info.Coin.Value()}
	info.Contract = contract
	a.to.auditInfo = &info
	a.to.setConfs(coinID, tUTXOAssetB.SwapConf, nil)
	return
}

func (a *tAudit) state() string {
	a.tracker.mtx.RLock()
	defer a.tracker.mtx.RUnlock()
	p := &a.match.MetaData.Proof
	short := func(b []byte) []byte { return b[:min(4, len(b))] }
	return fmt.Sprintf("%v, revoked %t, maker swap %x, taker swap %x, our contract %x, their contract %x, secret hash %x, redeems %x %x",
		a.match.Status, p.IsRevoked(), short(p.MakerSwap), short(p.TakerSwap), short(p.ContractData), short(p.CounterContract),
		short(p.SecretHash), short(p.MakerRedeem), short(p.TakerRedeem))
}

// TestRepeatedAudit checks that an audit of the counterparty's contract, once we
// have acted on the first one, changes nothing and sends no second swap or
// redemption, whether it names the same contract or another.
func TestRepeatedAudit(t *testing.T) {
	for _, side := range []order.MatchSide{order.Taker, order.Maker} {
		for _, status := range []order.MatchStatus{order.TakerSwapCast, order.MakerRedeemed, order.MatchComplete, order.MatchConfirmed} {
			for _, other := range []bool{false, true} {
				t.Run(fmt.Sprintf("%v/%v/other=%t", side, status, other), func(t *testing.T) {
					a := newTAudit(t, side, status)
					a.allowSwap()
					coinID, contract := a.coinID, a.contract
					if other {
						coinID, contract = a.otherContract()
					}
					before := a.state()
					err := a.tracker.auditContract(a.match, coinID, contract, nil)
					if other != (err != nil) {
						t.Errorf("audit error %v, want one: %t", err, other)
					}
					if after := a.state(); after != before {
						t.Errorf("the match changed\nfrom %s\nto   %s", before, after)
					}
					// Whatever the match's own next step is, it is not a swap.
					a.rig.core.tick(a.tracker)
					if a.from.swapCounter != 0 {
						t.Errorf("%d more swaps sent, with our secret hash again: %t", a.from.swapCounter,
							bytes.Equal(a.from.lastSwaps[0].Contracts[0].SecretHash, a.match.MetaData.Proof.SecretHash))
					}
					wantRedeems := 0
					if side == order.Maker && status == order.TakerSwapCast || side == order.Taker && status == order.MakerRedeemed {
						wantRedeems = 1
					}
					if a.to.redeemCounter != wantRedeems {
						t.Errorf("%d redemptions sent, want %d", a.to.redeemCounter, wantRedeems)
					}
					if a.match.MetaData.Proof.IsRevoked() {
						t.Error("the match is revoked")
					}
				})
			}
		}
	}
}

// TestRepeatedAuditRefund checks that our swap is still refunded after the
// counterparty's contract is audited again.
func TestRepeatedAuditRefund(t *testing.T) {
	for _, side := range []order.MatchSide{order.Taker, order.Maker} {
		t.Run(side.String(), func(t *testing.T) {
			a := newTAudit(t, side, order.TakerSwapCast)
			a.to.setConfs(a.coinID, 0, nil) // no swap and no redemption
			a.from.contractExpired, a.from.refundCoin = true, encode.RandomBytes(36)
			if err := a.tracker.auditContract(a.match, a.coinID, a.contract, nil); err != nil {
				t.Fatalf("audit error: %v", err)
			}
			_, err := a.rig.core.tick(a.tracker)
			if !bytes.Equal(a.match.MetaData.Proof.RefundCoin, a.from.refundCoin) {
				t.Fatalf("not refunded in %v (tick error %v)", a.match.Status, err)
			}
		})
	}
}

// TestMatchSetBack checks a match whose status an earlier version has set back
// after our swap: no second swap goes out, and the first one is refunded once
// its lock time has passed.
func TestMatchSetBack(t *testing.T) {
	for _, tt := range []struct {
		side             order.MatchSide
		expired, revoked bool
	}{
		{order.Taker, false, false},
		{order.Taker, true, false},
		{order.Taker, true, true},
		{order.Maker, false, false},
		{order.Maker, true, false},
		{order.Maker, true, true},
	} {
		side, expired := tt.side, tt.expired
		t.Run(fmt.Sprintf("%v/expired=%t/revoked=%t", side, expired, tt.revoked), func(t *testing.T) {
			a := newTAudit(t, side, order.TakerSwapCast)
			a.allowSwap()
			a.match.MetaData.Proof.ServerRevoked = tt.revoked
			a.match.Status = order.MakerSwapCast
			if side == order.Maker {
				a.match.Status = order.NewlyMatched
			}
			if expired { // the counterparty's contract can not be redeemed
				a.to.setConfs(a.coinID, 0, nil)
				a.from.contractExpired, a.from.refundCoin = true, encode.RandomBytes(36)
			}
			a.tracker.mtx.Lock()
			err := a.rig.core.swapMatches(a.tracker, []*matchTracker{a.match}) // as if tick had found it swappable
			a.tracker.mtx.Unlock()
			if err == nil {
				t.Error("no error for a second swap")
			}
			a.rig.core.tick(a.tracker)
			if a.from.swapCounter != 0 {
				t.Errorf("%d more swaps sent", a.from.swapCounter)
			}
			if refunded := len(a.match.MetaData.Proof.RefundCoin) > 0; refunded != expired {
				t.Errorf("refunded %t, want %t", refunded, expired)
			}
		})
	}
}

// TestRevisedAudit checks that another contract of the maker replaces the first
// one as long as our swap is not out, and that our swap then goes out once.
func TestRevisedAudit(t *testing.T) {
	a := newTAudit(t, order.Taker, order.MakerSwapCast)
	a.allowSwap()
	coinID, contract := a.otherContract()
	if err := a.tracker.auditContract(a.match, coinID, contract, nil); err != nil {
		t.Fatalf("audit error: %v", err)
	}
	proof := &a.match.MetaData.Proof
	if !bytes.Equal(proof.MakerSwap, coinID) || !bytes.Equal(proof.CounterContract, contract) {
		t.Fatalf("the revised contract is not stored")
	}
	for range 2 {
		a.rig.core.tick(a.tracker)
	}
	if a.match.Status != order.TakerSwapCast || a.from.swapCounter != 1 {
		t.Fatalf("%d swaps, status %v; want 1 and %v", a.from.swapCounter, a.match.Status, order.TakerSwapCast)
	}
}

// tSpentWallet reports one coin as spent, and calls onConfs when asked for
// confirmations.
type tSpentWallet struct {
	*TXCWallet
	spent   dex.Bytes
	onConfs func()
}

func (w *tSpentWallet) SwapConfirmations(ctx context.Context, coinID, contract dex.Bytes, matchTime time.Time) (uint32, bool, error) {
	if w.onConfs != nil {
		w.onConfs()
	}
	confs, spent, err := w.TXCWallet.SwapConfirmations(ctx, coinID, contract, matchTime)
	return confs, spent || bytes.Equal(coinID, w.spent), err
}

// tSlowAuditWallet holds its first AuditContract call back until released.
type tSlowAuditWallet struct {
	*TXCWallet
	calls            chan struct{}
	started, release chan struct{}
}

func (w *tSlowAuditWallet) AuditContract(coinID, contract, txData dex.Bytes, rebroadcast bool) (*asset.AuditInfo, error) {
	info := *w.auditInfo
	select {
	case <-w.calls:
		close(w.started)
		<-w.release
	default:
	}
	return &info, nil
}

// auditsRunning counts the goroutines that audit a contract for an audit message,
// a match status or a resumed trade.
func auditsRunning() (n int) {
	buf := make([]byte, 1<<22)
	for _, stack := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(stack, "processAuditMsg") || strings.Contains(stack, "resolveMissed") ||
			strings.Contains(stack, "resumeTrade") {
			n++
		}
	}
	return n
}

// waitForAudits waits until no more audits run than did before the test's own.
func waitForAudits(t *testing.T, before int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); auditsRunning() > before; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the audit does not end")
		}
	}
}

// TestLateFailedAudit checks that a match status audit that refuses the contract
// revokes the match, unless the match has moved on by another audit meanwhile.
func TestLateFailedAudit(t *testing.T) {
	for _, side := range []order.MatchSide{order.Taker, order.Maker} {
		for _, movedOn := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/moved on=%t", side, movedOn), func(t *testing.T) {
				before, resolve := order.NewlyMatched, resolveMissedMakerAudit
				if side == order.Maker {
					before, resolve = order.MakerSwapCast, resolveMissedTakerAudit
				}
				a := newTAudit(t, side, before)
				slow := &tSlowAuditWallet{a.to, make(chan struct{}, 1), make(chan struct{}), make(chan struct{})}
				slow.calls <- struct{}{}
				a.tracker.wallets.toWallet.Wallet = slow
				a.to.auditInfo.Recipient = "another address" // the slower audit fails

				running := auditsRunning()
				bad := msgjson.Bytes(encode.RandomBytes(36))
				a.tracker.mtx.Lock()
				resolve(a.rig.dc, a.tracker, a.match, &msgjson.MatchStatusResult{MakerSwap: bad, MakerContract: bad,
					TakerSwap: bad, TakerContract: bad})
				a.tracker.mtx.Unlock()
				<-slow.started
				if movedOn {
					a.to.auditInfo.Recipient = a.tracker.Trade().Address
					if err := a.tracker.auditContract(a.match, a.coinID, a.contract, nil); err != nil {
						t.Fatalf("audit error: %v", err)
					}
				}
				close(slow.release)
				waitForAudits(t, running)
				a.tracker.mtx.RLock()
				defer a.tracker.mtx.RUnlock()
				if revoked := a.match.MetaData.Proof.SelfRevoked; revoked == movedOn {
					t.Errorf("revoked %t in %v", revoked, a.match.Status)
				}
			})
		}
	}
}

// TestTwoAuditsAtOnce checks that when the server's audit message and its match
// status, read on a reconnect, both start an audit of the maker's contract, the
// one that ends after our swap is out changes nothing.
func TestTwoAuditsAtOnce(t *testing.T) {
	for _, statusFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("message is slower=%t", statusFirst), func(t *testing.T) {
			a := newTAudit(t, order.Taker, order.NewlyMatched)
			a.allowSwap()
			slow := &tSlowAuditWallet{a.to, make(chan struct{}, 1), make(chan struct{}), make(chan struct{})}
			slow.calls <- struct{}{}
			a.tracker.wallets.toWallet.Wallet = slow

			loid := a.tracker.ID()
			byMessage := func() {
				audit := &msgjson.Audit{OrderID: loid[:], MatchID: a.match.MatchID[:], Time: uint64(time.Now().UnixMilli()),
					CoinID: a.coinID, Contract: a.contract}
				sign(tDexPriv, audit)
				msg, _ := msgjson.NewRequest(1, msgjson.AuditRoute, audit)
				if err := handleAuditRoute(a.rig.core, a.rig.dc, msg); err != nil {
					t.Errorf("audit message error: %v", err)
				}
			}
			byStatus := func() {
				a.tracker.mtx.Lock()
				defer a.tracker.mtx.Unlock()
				a.rig.core.resolveConflictWithServerData(a.rig.dc, a.tracker, a.match, &msgjson.MatchStatusResult{
					MatchID: a.match.MatchID[:], Status: uint8(order.MakerSwapCast), Active: true,
					MakerSwap: a.coinID, MakerContract: a.contract, MakerTxData: a.contract})
			}
			first, second := byStatus, byMessage
			if statusFirst {
				first, second = second, first
			}
			waitFor := func(what string, f func() bool) {
				t.Helper()
				for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
					a.tracker.mtx.RLock()
					ok := f()
					a.tracker.mtx.RUnlock()
					if ok {
						return
					}
				}
				t.Fatalf("no %s", what)
			}

			running := auditsRunning()
			first()
			<-slow.started
			second()
			waitFor("audited contract", func() bool { return a.match.Status == order.MakerSwapCast })
			a.rig.core.tick(a.tracker)
			if a.from.swapCounter != 1 || a.match.Status != order.TakerSwapCast {
				t.Fatalf("%d swaps, status %v; want 1 and %v", a.from.swapCounter, a.match.Status, order.TakerSwapCast)
			}
			before := a.state()
			close(slow.release)
			waitForAudits(t, running)
			if after := a.state(); after != before {
				t.Errorf("the match changed\nfrom %s\nto   %s", before, after)
			}
			a.rig.core.tick(a.tracker)
			if a.from.swapCounter != 1 {
				t.Errorf("%d swaps sent, want 1", a.from.swapCounter)
			}
		})
	}
}

// TestRevokeDuringTick checks that a match revoked after a tick has found it
// swappable, and before the tick takes the lock to swap, is not swapped.
func TestRevokeDuringTick(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoked=%t", revoke), func(t *testing.T) {
			a := newTAudit(t, order.Taker, order.MakerSwapCast)
			a.allowSwap()
			done := make(chan struct{})
			var once sync.Once
			a.tracker.wallets.toWallet.Wallet = &tSpentWallet{TXCWallet: a.to, onConfs: func() {
				once.Do(func() {
					go func() {
						defer close(done)
						if revoke {
							a.tracker.mtx.Lock() // waits for the tick's checks to end
							defer a.tracker.mtx.Unlock()
							a.tracker.revokeMatch(a.match.MatchID, true)
						}
					}()
					time.Sleep(100 * time.Millisecond) // it is waiting now
				})
			}}
			a.rig.core.tick(a.tracker)
			<-done
			want := 1
			if revoke {
				want = 0
			}
			if a.from.swapCounter != want {
				t.Fatalf("%d swaps sent, want %d", a.from.swapCounter, want)
			}
		})
	}
}

// TestRevisedAuditDuringTick checks that another contract of the maker, audited
// while a tick checks the confirmations of the first one, does not get our swap.
func TestRevisedAuditDuringTick(t *testing.T) {
	a := newTAudit(t, order.Taker, order.MakerSwapCast)
	a.allowSwap()
	checked := a.match.MetaData.Proof.SecretHash
	auditErr := make(chan error, 1)
	var once sync.Once
	a.tracker.wallets.toWallet.Wallet = &tSpentWallet{TXCWallet: a.to, onConfs: func() {
		once.Do(func() {
			coinID, contract := a.otherContract()
			a.to.auditInfo.SecretHash = encode.RandomBytes(32)
			a.to.setConfs(coinID, 0, nil)
			go func() { auditErr <- a.tracker.auditContract(a.match, coinID, contract, nil) }()
			time.Sleep(100 * time.Millisecond) // it has found the contract now
		})
	}}
	a.rig.core.tick(a.tracker)
	if err := <-auditErr; err == nil {
		t.Error("another contract is accepted after our swap")
	}
	if a.from.swapCounter != 1 || !bytes.Equal(a.from.lastSwaps[0].Contracts[0].SecretHash, checked) {
		t.Fatalf("%d swaps, want one for the contract that has its confirmations", a.from.swapCounter)
	}
}

// tAuditFuncWallet answers AuditContract with a function.
type tAuditFuncWallet struct {
	*TXCWallet
	audit func() (*asset.AuditInfo, error)
}

func (w *tAuditFuncWallet) AuditContract(coinID, contract, txData dex.Bytes, rebroadcast bool) (*asset.AuditInfo, error) {
	return w.audit()
}

// TestRevisedAuditAfterRestart checks that when the maker's contract is searched
// for after a restart, and another one is audited meanwhile, our swap waits for
// the confirmations of the other one.
func TestRevisedAuditAfterRestart(t *testing.T) {
	a := newTAudit(t, order.Taker, order.MakerSwapCast)
	a.allowSwap()
	a.from.fundingCoins = asset.Coins{a.tracker.change}
	a.tracker.readyToTick, a.match.counterSwap = false, nil
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	a.tracker.wallets.toWallet.Wallet = &tAuditFuncWallet{a.to, func() (*asset.AuditInfo, error) {
		info := *a.to.auditInfo
		switch calls.Add(1) {
		case 1:
			return nil, errors.New("not found")
		case 2: // the search
			close(started)
			<-release
		}
		return &info, nil
	}}
	running := auditsRunning()
	a.rig.core.resumeTrades(a.rig.crypter)
	<-started
	coinID, contract := a.otherContract()
	a.to.setConfs(coinID, 0, nil)
	if err := a.tracker.auditContract(a.match, coinID, contract, nil); err != nil {
		t.Fatalf("audit error: %v", err)
	}
	close(release)
	waitForAudits(t, running)

	a.rig.core.tick(a.tracker)
	if a.from.swapCounter != 0 {
		t.Fatal("swapped with no confirmations of the contract on record")
	}
	a.to.setConfs(coinID, tUTXOAssetB.SwapConf, nil)
	a.rig.core.tick(a.tracker)
	if a.from.swapCounter != 1 {
		t.Fatalf("%d swaps once it is confirmed, want 1", a.from.swapCounter)
	}
}
