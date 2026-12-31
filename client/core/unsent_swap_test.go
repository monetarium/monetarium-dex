//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/comms"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
)

var errKilled = errors.New("killed")

// tSentSwap is a swap transaction that tNetWallet has made.
type tSentSwap struct {
	raw         []byte
	coinIDs     []dex.Bytes
	contracts   []dex.Bytes
	secretHash  []dex.Bytes
	inputs      []string
	change      *tCoin
	out, stored bool // a peer has it, the wallet has it
}

// tNetWallet makes another contract at each swap, as the BTC and VAR wallets do.
// What becomes of a transaction does not depend on what the send returns.
type tNetWallet struct {
	mined bool // our swap, whether or not the wallet has it
	*TXCWallet
	mtx           sync.Mutex
	txs           []*tSentSwap
	sends         [][]byte
	getsOut, kept bool // by a peer, by the wallet
	sendErr       error
	onSend        func() // while a peer may have it
	refunds       []dex.Bytes
	lookUpErr     error
	noChange      bool
	locked        map[string]bool // the coins that nothing else can take
	returned      int
	returnErr     error
	refused       string // the only coin that returnErr is for, if any
	fundErr       error
	asked         map[string]time.Time // for confirmations, since when
}

func (w *tNetWallet) FeeRate() uint64 { return tMaxFeeRate }

func (w *tNetWallet) Swap(swaps *asset.Swaps) ([]asset.Receipt, asset.Coin, uint64, error) {
	w.swapCounter++
	w.lastSwaps = append(w.lastSwaps, swaps)
	tx := &tSentSwap{raw: encode.RandomBytes(100), change: &tCoin{id: encode.RandomBytes(36), val: dcrBtcLotSize}}
	for _, c := range swaps.Inputs {
		tx.inputs = append(tx.inputs, c.ID().String())
	}
	var change asset.Coin = tx.change
	if w.noChange {
		change = nil
	}
	var receipts []asset.Receipt
	for _, c := range swaps.Contracts {
		r := &tReceipt{coin: &tCoin{id: encode.RandomBytes(36), val: c.Value}, contract: encode.RandomBytes(75)}
		receipts = append(receipts, r)
		tx.coinIDs, tx.contracts = append(tx.coinIDs, r.coin.id), append(tx.contracts, r.contract)
		tx.secretHash = append(tx.secretHash, c.SecretHash)
	}
	if swaps.BeforeSend != nil {
		if err := swaps.BeforeSend(tx.raw, receipts, change, tSwapFeesPaid); err != nil {
			return nil, nil, 0, err
		}
	}
	w.mtx.Lock()
	w.txs = append(w.txs, tx)
	w.mtx.Unlock()
	if _, err := w.SendTransaction(tx.raw); err != nil {
		return nil, nil, 0, err
	}
	if swaps.LockChange && change != nil {
		w.locked[change.ID().String()] = true
	}
	return receipts, change, tSwapFeesPaid, nil
}

func (w *tNetWallet) SendTransaction(rawTx []byte) ([]byte, error) {
	w.mtx.Lock()
	i := slices.IndexFunc(w.txs, func(tx *tSentSwap) bool { return bytes.Equal(tx.raw, rawTx) })
	if i < 0 {
		w.mtx.Unlock()
		return nil, errors.New("not a transaction of ours")
	}
	tx := w.txs[i]
	w.sends = append(w.sends, rawTx)
	tx.out, tx.stored = tx.out || w.getsOut, tx.stored || w.kept
	onSend, err := w.onSend, w.sendErr
	if err == nil { // the drivers free the inputs
		for _, id := range tx.inputs {
			delete(w.locked, id)
		}
	}
	w.mtx.Unlock()
	if onSend != nil {
		onSend()
	}
	return tx.coinIDs[0], err
}

// find returns the transaction with the coin, which may be its change.
func (w *tNetWallet) find(coinID dex.Bytes) *tSentSwap {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	for _, tx := range w.txs {
		if bytes.Equal(tx.change.id, coinID) || slices.ContainsFunc(tx.coinIDs, func(id dex.Bytes) bool { return bytes.Equal(id, coinID) }) {
			return tx
		}
	}
	return nil
}

func (w *tNetWallet) RegFeeConfirmations(_ context.Context, coinID dex.Bytes) (uint32, error) {
	if w.lookUpErr != nil {
		return 0, w.lookUpErr
	}
	if tx := w.find(coinID); tx == nil || !tx.stored {
		return 0, asset.CoinNotFoundError
	}
	return 0, nil
}

func (w *tNetWallet) SwapConfirmations(ctx context.Context, coinID, _ dex.Bytes, since time.Time) (uint32, bool, error) {
	if w.asked != nil && ctx.Err() == nil {
		w.asked[coinID.String()] = since
	}
	if w.mined {
		return 1, false, nil
	}
	if tx := w.find(coinID); tx == nil || !tx.out {
		return 0, false, asset.CoinNotFoundError
	}
	return 0, false, nil
}

// coin has another value than the change of a swap if it is none.
func (w *tNetWallet) coin(id dex.Bytes) *tCoin {
	if w.find(id) == nil {
		return &tCoin{id: id, val: 2 * dcrBtcLotSize}
	}
	return &tCoin{id: id, val: dcrBtcLotSize}
}

// FundingCoins finds and locks the change of a transaction the wallet has, and any
// coin that is not of a transaction, unless one that the wallet has spends it.
func (w *tNetWallet) FundingCoins(ids []dex.Bytes) (coins asset.Coins, err error) {
	for _, id := range ids {
		if w.locked[id.String()] { // the drivers keep these, whoever has locked them
			coins = append(coins, w.coin(id))
			continue
		}
		if w.fundErr != nil {
			return nil, w.fundErr
		}
		tx := w.find(id)
		if tx != nil && !tx.stored {
			return nil, asset.CoinNotFoundError
		}
		w.mtx.Lock()
		spent := slices.ContainsFunc(w.txs, func(tx *tSentSwap) bool { return tx.stored && slices.Contains(tx.inputs, id.String()) })
		w.mtx.Unlock()
		if spent {
			return nil, asset.CoinNotFoundError
		}
		coins = append(coins, w.coin(id))
	}
	for _, id := range ids {
		w.locked[id.String()] = true
	}
	return coins, nil
}

func (w *tNetWallet) ReturnCoins(coins asset.Coins) error {
	if w.returnErr != nil && (w.refused == "" || slices.ContainsFunc(coins, func(c asset.Coin) bool { return c.ID().String() == w.refused })) {
		return w.returnErr
	}
	w.returned++
	if coins == nil { // every coin of the wallet, as the drivers do
		w.locked = make(map[string]bool)
	} else if len(coins) == 0 {
		return errors.New("cannot return zero coins")
	}
	for _, c := range coins {
		delete(w.locked, c.ID().String())
	}
	return nil
}

func (w *tNetWallet) Refund(coinID, contract dex.Bytes, _ uint64) (dex.Bytes, error) {
	if w.refundErr != nil {
		return nil, w.refundErr
	}
	tx := w.find(coinID)
	if tx == nil || !tx.out {
		return nil, asset.CoinNotFoundError
	}
	w.refunds = append(w.refunds, contract)
	return encode.RandomBytes(36), nil
}

func (w *tNetWallet) set(getsOut, kept bool, err error) {
	w.mtx.Lock()
	w.getsOut, w.kept, w.sendErr = getsOut, kept, err
	w.mtx.Unlock()
}

// newTNetAudit is a match that is ready for our swap, in a database, and the
// wallet that pays for it.
func newTNetAudit(t *testing.T, side order.MatchSide) (*tAudit, *tNetWallet, db.DB) {
	t.Helper()
	status := order.NewlyMatched
	if side == order.Taker {
		status = order.MakerSwapCast
	}
	a := newTAudit(t, side, status)
	a.match.MetaData.Proof.Auth.InitSig = nil
	w := &tNetWallet{TXCWallet: a.from, getsOut: true, kept: true, locked: map[string]bool{a.tracker.change.ID().String(): true}}
	a.tracker.wallets.fromWallet.Wallet = w
	a.rig.core.loggedIn = true
	a.rig.dc.cfg.BroadcastTimeout = 60_000 // not 1 s, which a slow machine takes for the setup
	return a, w, a.store(t)
}

// inits returns the init requests that the server gets, which it accepts.
func (a *tAudit) inits() chan *msgjson.Init {
	inits := make(chan *msgjson.Init, 10)
	for range cap(inits) {
		a.rig.ws.queueResponse(msgjson.InitRoute, func(msg *msgjson.Message, f msgFunc) error {
			init := new(msgjson.Init)
			if err := msg.Unmarshal(init); err != nil {
				return err
			}
			sigMsg := init.Serialize()
			resp, _ := msgjson.NewResponse(msg.ID, &msgjson.Acknowledgement{Sig: signMsg(tDexPriv, sigMsg)}, nil)
			f(resp)
			inits <- init
			return nil
		})
	}
	return inits
}

// tickKilled ticks until the send, in which the process is killed.
func (a *tAudit) tickKilled(t *testing.T, w *tNetWallet) {
	t.Helper()
	w.onSend = func() { panic(errKilled) }
	defer func() {
		if r := recover(); r != errKilled {
			t.Fatalf("no send, or another panic: %v", r)
		}
		w.onSend = nil
	}()
	a.rig.core.tick(a.tracker)
}

// restartOrder loads the order from the database, and resumes it as a login
// does.
func (a *tAudit) restartOrder(t *testing.T) {
	t.Helper()
	trackers, err := a.rig.core.dbTrackers(a.rig.dc)
	if err != nil {
		t.Fatal(err)
	}
	tracker := trackers[a.tracker.ID()]
	if tracker == nil {
		t.Fatal("the order is not loaded")
	}
	tracker.wallets = a.tracker.wallets
	a.rig.dc.tradeMtx.Lock()
	a.rig.dc.trades = trackers
	a.rig.dc.tradeMtx.Unlock()
	a.tracker, a.match = tracker, tracker.matches[a.match.MatchID]
	if w, is := tracker.wallets.fromWallet.Wallet.(*tNetWallet); is {
		sends := len(w.sends)
		if a.rig.core.tick(tracker); len(w.sends) != sends {
			t.Error("sent before the order is resumed")
		}
	}
	relocks := make(assetMap)
	if !a.rig.core.resumeTrade(tracker, a.rig.crypter, make(map[uint32]bool), relocks) {
		t.Fatal("the order is not resumed")
	}
	if _, updated := relocks[tracker.wallets.fromWallet.AssetID]; tracker.changeSought && !updated {
		t.Error("the balance is not updated after the coins are locked")
	}
	tracker.redeemFeeSuggestion.stamp = time.Now()
	for _, m := range tracker.matches { // the login has shown that the server has it
		m.exceptionMtx.Lock()
		m.checkServerRevoke, m.activeAsked = false, time.Now()
		m.exceptionMtx.Unlock()
	}
}

// checkRecords checks that each contract that a peer has is on record, with all
// that a refund and a redemption need.
func (a *tAudit) checkRecords(t *testing.T, w *tNetWallet, boltDB db.DB) {
	t.Helper()
	records, err := boltDB.MatchesForOrder(a.tracker.ID(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tx := range w.txs {
		if !tx.out {
			continue
		}
		for i, contract := range tx.contracts {
			if !slices.ContainsFunc(records, func(m *db.MetaMatch) bool {
				p := &m.MetaData.Proof
				ours, cast := p.TakerSwap, order.TakerSwapCast
				if m.Side == order.Maker {
					ours, cast = p.MakerSwap, order.MakerSwapCast
					if hash := sha256.Sum256(p.Secret); !bytes.Equal(hash[:], tx.secretHash[i]) {
						return false
					}
				}
				return bytes.Equal(p.ContractData, contract) && bytes.Equal(ours, tx.coinIDs[i]) && m.Status == cast
			}) {
				t.Errorf("contract %d of a transaction that is out is not on record", i)
			}
		}
	}
}

// revokeMatch and the next two change what a report to the server may be reading.
func (a *tAudit) revokeMatch(mid order.MatchID, fromServer bool) error {
	a.tracker.mtx.Lock()
	defer a.tracker.mtx.Unlock()
	return a.tracker.revokeMatch(mid, fromServer)
}

func (a *tAudit) matchedAgo(d time.Duration) {
	a.tracker.mtx.Lock()
	defer a.tracker.mtx.Unlock()
	stamp := uint64(time.Now().Add(-d).UnixMilli())
	for _, m := range a.tracker.matches {
		auth := &m.MetaData.Proof.Auth
		auth.MatchStamp, auth.AuditStamp, m.MetaData.Stamp = stamp, stamp, stamp
	}
}

// nextTry lets a match that waits after a failed send be tried at the next tick.
func (a *tAudit) nextTry() {
	a.tracker.mtx.Lock()
	defer a.tracker.mtx.Unlock()
	for _, m := range a.tracker.matches {
		m.exceptionMtx.Lock()
		if m.tickGovernor != nil {
			m.tickGovernor.Stop()
			m.tickGovernor = nil
		}
		m.exceptionMtx.Unlock()
		m.nextRefund = time.Time{}
	}
}

// tryAgain ticks once the match does not wait any more.
func (a *tAudit) tryAgain(t *testing.T) {
	t.Helper()
	a.nextTry()
	a.rig.core.tick(a.tracker)
}

func waitInit(t *testing.T, inits chan *msgjson.Init, contract dex.Bytes) {
	t.Helper()
	select {
	case init := <-inits:
		if !bytes.Equal(init.Contract, contract) {
			t.Fatalf("the server got contract %.4x, want %.4x", []byte(init.Contract), []byte(contract))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no init")
	}
}

func noInit(t *testing.T, inits chan *msgjson.Init) {
	t.Helper()
	select {
	case <-inits:
		t.Fatal("the server got an init")
	case <-time.After(50 * time.Millisecond):
	}
}

// TestSwapOnRecord checks that whatever ends the send of our swap, each contract
// that may be mined is on record, the server is told of that one, no other is
// ever made, and it is refunded at its lock time.
func TestSwapOnRecord(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		for _, killed := range []bool{false, true} {
			for _, out := range []bool{false, true} {
				for _, late := range []bool{false, true} { // past the time in which a failed swap is tried again
					t.Run(fmt.Sprintf("killed=%t/out=%t/late=%t", killed, out, late), func(t *testing.T) {
						a, w, boltDB := newTNetAudit(t, side)
						inits := a.inits()
						if late {
							a.matchedAgo(a.tracker.broadcastTimeout() + time.Minute)
						}
						w.set(out, false, errors.New("test error"))
						if killed {
							a.tickKilled(t, w)
						} else {
							a.rig.core.tick(a.tracker)
						}
						a.checkRecords(t, w, boltDB)
						if killed {
							a.restartOrder(t)
						}
						noInit(t, inits)
						w.set(true, true, nil)
						a.tryAgain(t)
						a.tryAgain(t)
						if n := w.swapCounter; n != 1 || len(w.sends) != 2 {
							t.Fatalf("%d transactions made and %d sent, want 1 sent twice", n, len(w.sends))
						}
						waitInit(t, inits, w.txs[0].contracts[0])
						a.checkRecords(t, w, boltDB)

						w.contractExpired = true
						a.tryAgain(t)
						if len(w.refunds) != 1 || !bytes.Equal(w.refunds[0], w.txs[0].contracts[0]) {
							t.Errorf("%d refunds of our contract", len(w.refunds))
						}
					})
				}
			}
		}
	})
}

// addOurMatch adds a match on our side that is ready for our swap.
func (a *tAudit) addOurMatch(t *testing.T, side order.MatchSide, boltDB db.DB) *matchTracker {
	t.Helper()
	status := order.NewlyMatched
	if side == order.Taker {
		status = order.MakerSwapCast
	}
	other := newTAudit(t, side, status).match
	other.prefix, other.trade, other.OrderID = a.match.prefix, a.match.trade, a.match.OrderID
	other.MetaData.Proof.Auth.InitSig = nil
	a.tracker.mtx.Lock()
	a.tracker.matches[other.MatchID] = other
	a.tracker.mtx.Unlock()
	if side == order.Taker {
		a.to.setConfs(dex.Bytes(other.MetaData.Proof.MakerSwap), tUTXOAssetB.SwapConf, nil)
	}
	if err := boltDB.UpdateMatch(&other.MetaMatch); err != nil {
		t.Fatal(err)
	}
	return other
}

func (a *tAudit) stored(t *testing.T, boltDB db.DB, mid order.MatchID) *db.MetaMatch {
	t.Helper()
	matches, err := boltDB.MatchesForOrder(a.tracker.ID(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range matches {
		if m.MatchID == mid {
			return m
		}
	}
	t.Fatal("no match in the database")
	return nil
}

// TestUnsentSwapBound checks how long a swap that may not have got out is sent
// again: the taker's until its lock time, since a refund after the maker's lock
// time shows the maker a contract that it can still redeem, and the maker's until
// its own, when it would only wait for its refund. A transaction with both has the
// taker's time. The match ends 15 days later.
func TestUnsentSwapBound(t *testing.T) {
	const day = 24 * time.Hour
	for _, tt := range []struct {
		name        string
		side        order.MatchSide
		both        bool
		ago         func(a *tAudit) time.Duration
		sent, ended bool
	}{
		{"taker, before its lock time", order.Taker, false, func(a *tAudit) time.Duration { return a.tracker.lockTimeTaker - time.Minute }, true, false},
		{"taker, after its lock time", order.Taker, false, func(a *tAudit) time.Duration { return a.tracker.lockTimeTaker + time.Minute }, false, false},
		{"taker, just before the end", order.Taker, false, func(a *tAudit) time.Duration { return a.tracker.lockTimeTaker + 15*day - time.Minute }, false, false},
		{"taker, at the end", order.Taker, false, func(a *tAudit) time.Duration { return a.tracker.lockTimeTaker + 15*day + time.Minute }, false, true},
		{"maker, before its lock time", order.Maker, false, func(a *tAudit) time.Duration { return a.tracker.lockTimeMaker - time.Minute }, true, false},
		{"maker, after its lock time", order.Maker, false, func(a *tAudit) time.Duration { return a.tracker.lockTimeMaker + time.Minute }, false, false},
		{"maker, just before the end", order.Maker, false, func(a *tAudit) time.Duration { return a.tracker.lockTimeMaker + 15*day - time.Minute }, false, false},
		{"maker, at the end", order.Maker, false, func(a *tAudit) time.Duration { return a.tracker.lockTimeMaker + 15*day + time.Minute }, false, true},
		{"both, before the taker's lock time", order.Maker, true, func(a *tAudit) time.Duration { return a.tracker.lockTimeTaker - time.Minute }, true, false},
		{"both, after the taker's lock time", order.Maker, true, func(a *tAudit) time.Duration { return a.tracker.lockTimeTaker + time.Minute }, false, false},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart=%t", tt.name, restart), func(t *testing.T) {
				a, w, boltDB := newTNetAudit(t, tt.side)
				if tt.both {
					a.addOurMatch(t, order.Taker, boltDB)
				}
				inits := a.inits()
				w.set(false, false, errors.New("test error"))
				a.rig.core.tick(a.tracker)
				if len(w.txs) != 1 || len(w.sends) != 1 {
					t.Fatalf("%d transactions sent %d times", len(w.txs), len(w.sends))
				}
				a.matchedAgo(tt.ago(a))
				for _, m := range a.tracker.matches {
					if err := boltDB.UpdateMatch(&m.MetaMatch); err != nil {
						t.Fatal(err)
					}
				}
				input := w.txs[0].inputs[0]
				if !w.locked[input] {
					t.Error("the input is free after the failed send")
				}
				if restart {
					w.locked = make(map[string]bool)
					a.restartOrder(t)
				}
				if tt.sent && !w.locked[input] {
					t.Error("the input is free before the next send")
				}
				a.tryAgain(t)
				if w.locked[input] != tt.sent {
					t.Errorf("input locked: %t", w.locked[input])
				}
				if sent := len(w.sends) == 2; sent != tt.sent {
					t.Errorf("sent again: %t", sent)
				}
				if ended := a.match.Status == order.MatchConfirmed; ended != tt.ended {
					t.Errorf("ended: %t", ended)
				}
				if a.tracker.changeSought != tt.sent {
					t.Errorf("the change is looked for: %t", a.tracker.changeSought)
				}
				if !tt.sent && !a.match.MetaData.Proof.IsRevoked() {
					t.Error("not revoked")
				}
				if returned := w.returned > 0; returned != (!tt.sent && !restart) { // what another order may have locked stays locked
					t.Errorf("inputs returned: %t", returned)
				}
				if tt.sent && tt.side == order.Taker && a.match.MetaData.Proof.IsRevoked() {
					t.Error("revoked in time")
				}
				if tt.ended {
					if a.stored(t, boltDB, a.match.MatchID).Status != order.MatchConfirmed {
						t.Error("not ended in the database")
					}
					if matches, _ := a.tracker.unsentSwap(); len(matches) > 0 {
						t.Error("still to be sent")
					}
					return
				}
				sends := len(w.sends)
				if tt.sent {
					w.set(true, true, nil)
					a.tryAgain(t)
					sends++
				}
				// It got out after all, and is refunded.
				w.contractExpired = true
				w.txs[0].out, w.txs[0].stored = true, true
				a.tryAgain(t)
				a.tryAgain(t)
				if !tt.sent || tt.side == order.Maker && !tt.both { // too late for the server
					noInit(t, inits)
				}
				if !a.tracker.hasFundingCoins() {
					t.Error("the change is not found")
				}
				if len(w.sends) != sends || len(w.refunds) == 0 {
					t.Errorf("%d sends and %d refunds", len(w.sends), len(w.refunds))
				}
			})
		}
	}
}

// TestUnsentSwapKept checks that a match is not ended by a wallet that is not
// synced, or that cannot say whether it has the swap.
func TestUnsentSwapKept(t *testing.T) {
	a, w, _ := newTNetAudit(t, order.Taker)
	w.set(false, false, errors.New("test error"))
	a.rig.core.tick(a.tracker)
	a.matchedAgo(a.tracker.lockTimeTaker + unsentSwapWait + time.Minute)
	w.lookUpErr = errors.New("no answer")
	a.tryAgain(t)
	if a.match.Status == order.MatchConfirmed || w.returned > 0 || !a.tracker.changeSought {
		t.Fatal("ended by a wallet that does not answer")
	}
	w.lookUpErr = nil
	a.tracker.wallets.fromWallet.syncStatus = &asset.SyncStatus{}
	a.tryAgain(t)
	if a.match.Status == order.MatchConfirmed || w.returned > 0 || !a.tracker.changeSought {
		t.Fatal("ended by a wallet that is not synced")
	}
	a.tracker.wallets.fromWallet.syncStatus = &asset.SyncStatus{Synced: true}
	a.matchedAgo(a.tracker.lockTimeTaker + time.Minute)
	w.returnErr = errors.New("test error")
	a.tryAgain(t)
	if a.tracker.hasFundingCoins() {
		t.Fatal("still funded")
	}
	w.returnErr = nil
	a.tryAgain(t)
	a.tryAgain(t)
	if w.returned != 1 {
		t.Fatal("the inputs are not returned after a failure")
	}
	a.matchedAgo(a.tracker.lockTimeTaker + unsentSwapWait + time.Minute)
	w.mined = true
	a.tryAgain(t)
	if a.match.Status == order.MatchConfirmed {
		t.Fatal("ended though the swap is mined")
	}
	w.mined = false
	a.tryAgain(t)
	if a.match.Status != order.MatchConfirmed {
		t.Fatal("not ended")
	}
}

// TestSwapSentNotStored checks that the server is not told of a swap that the
// wallet says it has sent and does not have, until it has it.
func TestSwapSentNotStored(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		a, w, boltDB := newTNetAudit(t, side)
		inits := a.inits()
		w.set(false, false, nil)
		a.rig.core.tick(a.tracker)
		if !w.locked[w.txs[0].inputs[0]] {
			t.Error("the input is free after Swap")
		}
		a.tryAgain(t)
		if !w.locked[w.txs[0].inputs[0]] {
			t.Error("the input is free after the next send")
		}
		noInit(t, inits)
		if w.swapCounter != 1 || len(w.sends) != 2 || a.stored(t, boltDB, a.match.MatchID).MetaData.Proof.UnsentSwap == nil {
			t.Fatalf("%d swaps, %d sends", w.swapCounter, len(w.sends))
		}
		w.set(true, true, nil)
		a.tryAgain(t)
		waitInit(t, inits, w.txs[0].contracts[0])
		if a.stored(t, boltDB, a.match.MatchID).MetaData.Proof.UnsentSwap != nil {
			t.Error("still on record as not sent")
		}
	})
}

// TestUnsentSwapRevoked checks that a swap which may be out is sent again also
// for a revoked match, without a word to the server, and is refunded.
func TestUnsentSwapRevoked(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		a, w, _ := newTNetAudit(t, side)
		inits := a.inits()
		w.set(false, false, errors.New("test error"))
		a.rig.core.tick(a.tracker)
		if err := a.revokeMatch(a.match.MatchID, true); err != nil {
			t.Fatal(err)
		}
		a.restartOrder(t)
		w.set(true, true, nil)
		a.tryAgain(t)
		w.contractExpired, w.asked = true, make(map[string]time.Time)
		a.tryAgain(t)
		if since := w.asked[w.txs[0].coinIDs[0].String()]; side == order.Maker && since.UnixMilli() != int64(a.match.MetaData.Stamp) {
			t.Errorf("refunded without a look for the swap since its match: %v", since)
		}
		noInit(t, inits)
		if w.swapCounter != 1 || len(w.sends) != 2 || len(w.refunds) != 1 {
			t.Fatalf("%d swaps, %d sends, %d refunds", w.swapCounter, len(w.sends), len(w.refunds))
		}
	})
}

// tFailingDB does not store orders with matches.
type tFailingDB struct {
	db.DB
	err error
}

func (d *tFailingDB) UpdateOrderAndMatches(oid order.OrderID, md *db.OrderMetaData, matches []*db.MetaMatch) error {
	if d.err != nil {
		return d.err
	}
	return d.DB.UpdateOrderAndMatches(oid, md, matches)
}

// tRefusingDB does not store matches alone either.
type tRefusingDB struct{ *tFailingDB }

func (d tRefusingDB) UpdateMatch(*db.MetaMatch) error { return d.err }

// TestSentSwapNotStored checks that the user is told of a swap that is on no record,
// if the wallet does not hand it over before it sends it.
func TestSentSwapNotStored(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		a := newTAudit(t, side, order.NewlyMatched)
		if side == order.Taker {
			a = newTAudit(t, side, order.MakerSwapCast)
		}
		a.match.MetaData.Proof.Auth.InitSig = nil
		a.from.swapReceipts = []asset.Receipt{&tReceipt{coin: &tCoin{id: encode.RandomBytes(36)}, contract: encode.RandomBytes(75)}}
		a.tracker.db = tRefusingDB{&tFailingDB{a.store(t), errors.New("test error")}}
		_, err := a.rig.core.tick(a.tracker)
		if a.from.swapCounter != 1 || err == nil || !strings.Contains(err.Error(), "storing swap details") {
			t.Fatalf("%d swaps, error %v", a.from.swapCounter, err)
		}
	})
}

// TestSwapNotStored checks that a swap that cannot be stored is not sent, and
// that another is made later as if there had been none, whether the order is paid
// with its funding coins or with the change of an earlier swap.
func TestSwapNotStored(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		for _, first := range []bool{false, true} {
			t.Run(fmt.Sprintf("first=%t", first), func(t *testing.T) {
				a, w, boltDB := newTNetAudit(t, side)
				a.addOurMatch(t, side, boltDB)
				tr := a.tracker
				if first {
					tr.coinsLocked, tr.changeLocked, tr.change = true, false, nil
				} else {
					tr.metaData.Status = order.OrderStatusExecuted // its last swap: the new change is not locked
				}
				failing := &tFailingDB{boltDB, errors.New("test error")}
				tr.db = failing
				change, paid, status, changeCoin := tr.change, tr.metaData.SwapFeesPaid, a.match.Status, tr.metaData.ChangeCoin
				if _, err := a.rig.core.tick(tr); err == nil {
					t.Error("no error for a swap that is not stored")
				}
				for _, m := range tr.matches {
					proof := &m.MetaData.Proof
					if len(w.txs) > 0 || len(proof.ContractData) > 0 || proof.UnsentSwap != nil || m.Status != status ||
						len(proof.MakerSwap) > 0 != (side == order.Taker) || len(proof.TakerSwap) > 0 {
						t.Fatalf("%d sent, match %+v", len(w.txs), proof)
					}
				}
				if tr.change != change || tr.changeLocked == first || tr.changeSought || tr.coinsLocked != first ||
					len(tr.coins) != 1 || tr.metaData.SwapFeesPaid != paid || !bytes.Equal(tr.metaData.ChangeCoin, changeCoin) {
					t.Fatal("the order has changed")
				}
				failing.err = nil
				a.tryAgain(t)
				if len(w.txs) != 2 { // each match alone after a failure
					t.Fatalf("%d transactions", len(w.txs))
				}
				a.checkRecords(t, w, boltDB)
			})
		}
	})
}

// TestSwapChangeLocked checks that the change of a swap that is sent is known as
// locked only if it may pay for another.
func TestSwapChangeLocked(t *testing.T) {
	for _, booked := range []bool{false, true} {
		a, w, _ := newTNetAudit(t, order.Maker)
		a.tracker.metaData.Status = order.OrderStatusExecuted
		if booked {
			a.tracker.metaData.Status = order.OrderStatusBooked
		}
		paid := a.tracker.metaData.SwapFeesPaid
		if _, err := a.rig.core.tick(a.tracker); err != nil || len(w.txs) != 1 {
			t.Fatalf("%d transactions, error %v", len(w.txs), err)
		}
		if a.tracker.changeLocked != booked || a.tracker.hasFundingCoins() != booked {
			t.Errorf("booked %t: change locked %t", booked, a.tracker.changeLocked)
		}
		if got := a.tracker.metaData.SwapFeesPaid - paid; got != tSwapFeesPaid {
			t.Errorf("%d fees", got)
		}
	}
}

// TestUnsentSwapOfSeveral checks that one transaction with the swaps of several
// matches is sent again once for all, that a later match's swap waits for it, and
// that it is paid with its change.
func TestUnsentSwapOfSeveral(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
				a, w, boltDB := newTNetAudit(t, side)
				a.addOurMatch(t, side, boltDB)
				inits := a.inits()
				ch := a.rig.core.NotificationFeed()
				defer ch.ReturnFeed()
				w.set(true, false, errors.New("test error"))
				if restart {
					a.tickKilled(t, w)
				} else {
					a.rig.core.tick(a.tracker)
				}
				if len(w.txs) != 1 || len(w.txs[0].contracts) != 2 {
					t.Fatalf("%d transactions", len(w.txs))
				}
				a.checkRecords(t, w, boltDB)
				a.addOurMatch(t, side, boltDB)
				if restart {
					a.restartOrder(t)
				}
				a.tryAgain(t)
				a.tryAgain(t)
				if !a.tracker.hasFundingCoins() {
					t.Error("a standing order would be canceled")
				}
				if _, _, _, _, err := a.tracker.orderAccelerationParameters(); err == nil || !strings.Contains(err.Error(), "not sent yet") {
					t.Errorf("acceleration: %v", err)
				}
				if w.swapCounter != 1 || len(w.sends) != 3 {
					t.Fatalf("%d swaps and %d sends before the first is out", w.swapCounter, len(w.sends))
				}
				noInit(t, inits)
				for len(ch.C) > 0 {
					if note := <-ch.C; note.Topic() == TopicSwapsInitiated {
						t.Error("the user is told of a swap")
					}
				}

				w.set(true, true, nil)
				a.tryAgain(t)
				a.tryAgain(t)
				if w.swapCounter != 2 || len(w.sends) != 5 {
					t.Fatalf("%d swaps and %d sends", w.swapCounter, len(w.sends))
				}
				if in := w.lastSwaps[1].Inputs; len(in) != 1 || !bytes.Equal(in[0].ID(), w.txs[0].change.id) {
					t.Errorf("the second swap spends %v", in)
				}
				a.checkRecords(t, w, boltDB)
				for range 3 {
					select {
					case init := <-inits:
						var mid order.MatchID
						copy(mid[:], init.MatchID)
						m := a.tracker.matches[mid]
						if m == nil {
							t.Fatal("init of another match")
						}
						coin := m.MetaData.Proof.TakerSwap
						if side == order.Maker {
							coin = m.MetaData.Proof.MakerSwap
						}
						if !bytes.Equal(init.CoinID, coin) || !bytes.Equal(init.Contract, m.MetaData.Proof.ContractData) {
							t.Error("the init has the swap of another match")
						}
					case <-time.After(5 * time.Second):
						t.Fatal("no init")
					}
				}
			})
		}
	})
}

// TestUnsentSwapWalletAway checks that a swap is sent again once the wallet is
// connected and has peers.
func TestUnsentSwapWalletAway(t *testing.T) {
	a, w, _ := newTNetAudit(t, order.Maker)
	inits := a.inits()
	w.set(false, false, errors.New("test error"))
	a.rig.core.tick(a.tracker)
	w.set(true, true, nil)
	wallet := a.tracker.wallets.fromWallet
	set := func(connected bool, peers int32) {
		wallet.mtx.Lock()
		wallet.hookedUp, wallet.peerCount = connected, peers
		wallet.mtx.Unlock()
	}
	for _, away := range []func(){func() { set(false, 1) }, func() { set(true, 0) }} {
		away()
		w.locked = make(map[string]bool)
		a.tryAgain(t)
		if wallet.connected() && !w.locked[w.txs[0].inputs[0]] {
			t.Error("the input is free while there are no peers")
		}
		if len(w.sends) != 1 || w.swapCounter != 1 {
			t.Fatalf("%d sends, %d swaps", len(w.sends), w.swapCounter)
		}
	}
	noInit(t, inits)
	set(true, 1)
	a.tryAgain(t)
	waitInit(t, inits, w.txs[0].contracts[0])
}

// TestUnsentSwapThenSuspect checks that a match which is swapped alone, right
// after the others' swap has failed, does not spend the change of that swap.
func TestUnsentSwapThenSuspect(t *testing.T) {
	a, w, boltDB := newTNetAudit(t, order.Maker)
	a.addOurMatch(t, order.Maker, boltDB).suspectSwap = true
	w.set(true, false, errors.New("test error"))
	a.rig.core.tick(a.tracker)
	if w.swapCounter != 1 || len(w.sends) != 1 {
		t.Fatalf("%d swaps, %d sends", w.swapCounter, len(w.sends))
	}
	w.set(true, true, nil)
	a.tryAgain(t)
	if w.swapCounter != 2 || !bytes.Equal(w.lastSwaps[1].Inputs[0].ID(), w.txs[0].change.id) {
		t.Fatalf("%d swaps", w.swapCounter)
	}
}

// TestUnsentSwapStandingOrder checks that a standing order is canceled when
// nothing may ever pay for its next matches, and only then: when its unsent swap
// is of a revoked match, has no change, or is sent and its change is gone.
func TestUnsentSwapStandingOrder(t *testing.T) {
	for _, tt := range []struct {
		name     string
		set      func(t *testing.T, a *tAudit, w *tNetWallet)
		canceled bool
	}{
		{"unsent", func(*testing.T, *tAudit, *tNetWallet) {}, false},
		{"revoked", func(t *testing.T, a *tAudit, _ *tNetWallet) {
			if err := a.revokeMatch(a.match.MatchID, true); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"one of two revoked", func(t *testing.T, a *tAudit, _ *tNetWallet) {
			other := newTAudit(t, order.Maker, order.MakerSwapCast).match
			other.prefix, other.trade, other.OrderID = a.match.prefix, a.match.trade, a.match.OrderID
			other.MetaData.Proof = a.match.MetaData.Proof
			a.tracker.matches[other.MatchID] = other
			if err := a.revokeMatch(a.match.MatchID, true); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"revoked and sent", func(t *testing.T, a *tAudit, w *tNetWallet) {
			if err := a.revokeMatch(a.match.MatchID, true); err != nil {
				t.Fatal(err)
			}
			w.set(true, true, nil)
		}, false},
		{"sent, no change", func(_ *testing.T, a *tAudit, w *tNetWallet) {
			a.tracker.metaData.ChangeCoin = nil
			w.set(true, true, nil)
		}, true},
		{"sent, change spent", func(_ *testing.T, _ *tAudit, w *tNetWallet) {
			w.txs = append(w.txs, &tSentSwap{inputs: []string{w.txs[0].change.ID().String()}, change: &tCoin{}, stored: true})
			w.set(true, true, nil)
		}, true},
		{"sent, change not found by a wallet that is not synced", func(_ *testing.T, a *tAudit, w *tNetWallet) {
			w.txs = append(w.txs, &tSentSwap{inputs: []string{w.txs[0].change.ID().String()}, change: &tCoin{}, stored: true})
			w.set(true, true, nil)
			a.tracker.wallets.fromWallet.syncStatus = &asset.SyncStatus{}
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, w, _ := newTNetAudit(t, order.Maker)
			a.tracker.Order.(*order.LimitOrder).Force = order.StandingTiF
			a.inits()
			a.rig.queueCancel(nil)
			w.set(false, false, errors.New("test error"))
			a.rig.core.tick(a.tracker)
			tt.set(t, a, w)
			a.tryAgain(t)
			a.rig.core.wg.Wait()
			if a.tracker.cancel != nil {
				t.Error("canceled at once")
			}
			if waits := !a.tracker.cancelAt.IsZero(); waits != tt.canceled {
				t.Errorf("to be canceled: %t", waits)
			}
			if tt.canceled {
				a.tracker.cancelAt = time.Now()
			}
			a.tryAgain(t)
			a.rig.core.wg.Wait()
			if canceled := a.tracker.cancel != nil; canceled != tt.canceled {
				t.Errorf("canceled: %t", canceled)
			}
		})
	}
}

// TestUnsentSwapReconfigure checks that a wallet that is configured again does not
// say that the order's coins are gone, while its last swap is not sent.
func TestUnsentSwapReconfigure(t *testing.T) {
	a, w, _ := newTNetAudit(t, order.Maker)
	w.set(false, false, nil) // Swap locks the change
	a.rig.core.tick(a.tracker)
	ch := a.rig.core.NotificationFeed()
	defer ch.ReturnFeed()
	w.locked = make(map[string]bool) // as another wallet
	a.rig.core.reReserveFunding(a.tracker.wallets.fromWallet)
	if len(w.locked) == 0 {
		t.Fatal("the coins of the unsent swap are not locked")
	}
	if a.tracker.changeLocked || a.tracker.change != nil {
		t.Fatal("the change is taken for locked in a wallet that does not have it")
	}
	for {
		select {
		case note := <-ch.C:
			if note.Topic() == TopicOrderCoinFetchError {
				t.Fatal("the coins are said to be gone")
			}
			continue
		default:
		}
		break
	}
	if !a.tracker.changeSought {
		t.Fatal("the change is not looked for")
	}

	a.matchedAgo(a.tracker.lockTimeMaker + time.Minute)
	a.tryAgain(t)
	if len(w.locked) != 0 {
		t.Fatalf("locked after its bound: %v", w.locked)
	}
	a.rig.core.reReserveFunding(a.tracker.wallets.fromWallet)
	if len(w.locked) != 0 {
		t.Fatalf("locked again after its bound: %v", w.locked)
	}
	a.match.MetaData.Proof.UnsentSwap, a.tracker.changeSought = nil, true // sent, the change not found yet
	a.rig.core.reReserveFunding(a.tracker.wallets.fromWallet)
}

// TestUnsentSwapInputMissing checks that the inputs of an unsent swap which the
// wallet has are locked and returned when it lacks another.
func TestUnsentSwapInputMissing(t *testing.T) {
	a, w, _ := newTNetAudit(t, order.Maker)
	w.set(false, false, errors.New("test error"))
	a.rig.core.tick(a.tracker)
	if amt := a.tracker.unspentContractAmounts(); amt != 0 {
		t.Errorf("%d counted as in a contract beside its locked coins", amt)
	}
	unsent := a.match.MetaData.Proof.UnsentSwap
	has, lacks := unsent.Inputs[0], order.CoinID(w.txs[0].change.id) // not stored
	unsent.Inputs = []order.CoinID{lacks, has}
	w.locked = make(map[string]bool)
	a.tryAgain(t)
	if len(w.locked) != 1 || !w.locked[dex.Bytes(has).String()] {
		t.Fatalf("locked: %v", w.locked)
	}
	a.tracker.dropUnsentSwap()
	if len(w.locked) != 0 {
		t.Fatalf("still locked: %v", w.locked)
	}
}

// TestUnsentSwapChangeLocked checks that nothing else can take the change of a swap
// whose send has failed though the wallet has it, before the next tick.
func TestUnsentSwapChangeLocked(t *testing.T) {
	a, w, _ := newTNetAudit(t, order.Maker)
	w.set(true, true, errors.New("test error"))
	if _, err := a.rig.core.tick(a.tracker); err == nil {
		t.Error("no error for the failed send")
	}
	if !w.locked[w.txs[0].change.ID().String()] {
		t.Fatal("the change is free")
	}
}

// TestUnsentSwapChangeFound checks that an order is funded as after any swap once
// the change of its unsent swap is found, and returns it when it ends.
func TestUnsentSwapChangeFound(t *testing.T) {
	for _, restart := range []bool{false, true} {
		a, w, _ := newTNetAudit(t, order.Maker)
		w.set(false, false, errors.New("test error"))
		a.rig.core.tick(a.tracker)
		if restart {
			w.locked = make(map[string]bool)
			a.restartOrder(t)
		}
		a.tracker.cancelAt = time.Now().Add(time.Hour)
		w.set(true, true, nil)
		a.tryAgain(t)
		change := w.txs[0].change.ID().String()
		if a.tracker.changeSought || !a.tracker.hasFundingCoins() || !w.locked[change] || !a.tracker.cancelAt.IsZero() {
			t.Fatalf("restart %t: change locked %t, to be canceled at %v", restart, w.locked[change], a.tracker.cancelAt)
		}
		a.tracker.revoke()
		if w.locked[change] || a.tracker.hasFundingCoins() {
			t.Errorf("restart %t: the change is locked for good", restart)
		}
	}
}

// TestUnsentSwapChangeNotNeeded checks that the change of the last swap of an order
// is left alone once the wallet has the swap, since another order may have taken it,
// unless this order has locked it when it still needed it.
func TestUnsentSwapChangeNotNeeded(t *testing.T) {
	for _, booked := range []bool{false, true} {
		for _, late := range []bool{false, true} { // the wallet stores it after the failure
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("booked=%t,late=%t,restart=%t", booked, late, restart), func(t *testing.T) {
					a, w, _ := newTNetAudit(t, order.Maker)
					a.tracker.metaData.Status = order.OrderStatusExecuted
					if booked {
						a.tracker.metaData.Status = order.OrderStatusBooked
					}
					if late {
						w.set(true, false, nil)
					} else {
						w.set(true, true, errors.New("test error"))
					}
					a.rig.core.tick(a.tracker)
					w.set(true, true, nil)
					w.txs[0].stored = true
					change := w.txs[0].change.ID().String()
					if restart {
						w.locked = make(map[string]bool)
						a.restartOrder(t)
					}
					if a.tracker.changeLocked != booked {
						t.Fatalf("the change is ours: %t", a.tracker.changeLocked)
					}
					w.locked[change] = true // for this order, or by another one
					a.tracker.metaData.Status = order.OrderStatusExecuted
					w.returnErr = errors.New("test error")
					a.tryAgain(t)
					if a.match.MetaData.Proof.UnsentSwap != nil || a.tracker.changeSought {
						t.Fatal("not sent")
					}
					w.returnErr = nil
					if err := a.revokeMatch(a.match.MatchID, true); err != nil {
						t.Fatal(err)
					}
					w.contractExpired = true
					a.tryAgain(t) // the refund returns what the order still holds
					if len(w.refunds) != 1 || w.locked[change] == booked || a.tracker.hasFundingCoins() {
						t.Fatalf("%d refunds, the change is locked: %t", len(w.refunds), w.locked[change])
					}
				})
			}
		}
	}
}

// TestUnsentSwapFoundAfterRestart checks that the change is not locked for good if
// the wallet has the swap at a start after its bound: not when another match of the
// order is revoked before its swap, and not when the order is canceled later.
func TestUnsentSwapFoundAfterRestart(t *testing.T) {
	for _, booked := range []bool{false, true} {
		a, w, boltDB := newTNetAudit(t, order.Maker)
		w.set(true, true, errors.New("test error"))
		a.rig.core.tick(a.tracker)
		a.addOurMatch(t, order.Maker, boltDB)
		a.tracker.metaData.Status = order.OrderStatusExecuted
		if booked {
			a.tracker.metaData.Status = order.OrderStatusBooked
		}
		if err := boltDB.UpdateOrder(a.tracker.metaOrder()); err != nil {
			t.Fatal(err)
		}
		a.matchedAgo(a.tracker.lockTimeMaker + time.Minute)
		for mid, m := range a.tracker.matches {
			if err := a.revokeMatch(mid, true); err != nil {
				t.Fatal(err)
			}
			if err := boltDB.UpdateMatch(&m.MetaMatch); err != nil {
				t.Fatal(err)
			}
		}
		w.locked = make(map[string]bool)
		a.restartOrder(t)
		a.tryAgain(t)
		if a.match.MetaData.Proof.UnsentSwap != nil || len(w.locked) > 0 != booked || a.tracker.hasFundingCoins() != booked {
			t.Fatalf("booked %t: locked: %v", booked, w.locked)
		}
		a.tracker.revoke()
		if len(w.locked) != 0 || a.tracker.hasFundingCoins() {
			t.Fatalf("booked %t: locked after the order's end: %v", booked, w.locked)
		}
	}
}

// TestUnsentSwapAmounts checks that the inputs of an unsent swap, without its
// change, are what the order has locked, that the last order note says so too, and
// that the wallet's balance is read again when they are spent or returned, not at
// every tick.
func TestUnsentSwapAmounts(t *testing.T) {
	for _, sent := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			for _, sendErr := range []error{nil, errors.New("test error")} { // Swap locks the change if nil
				t.Run(fmt.Sprintf("sent=%t,restart=%t,failed=%t", sent, restart, sendErr != nil), func(t *testing.T) {
					a, w, _ := newTNetAudit(t, order.Maker)
					w.set(false, false, sendErr)
					a.rig.core.tick(a.tracker)
					if restart {
						w.locked = make(map[string]bool)
						a.restartOrder(t)
					}
					ch := a.rig.core.NotificationFeed()
					defer ch.ReturnFeed()
					check := func(when string, want uint64, updates bool) {
						t.Helper()
						a.nextTry()
						assets, _ := a.rig.core.tick(a.tracker)
						if amt := a.tracker.lockedAmount(); amt != want {
							t.Errorf("%s: %d locked, want %d", when, amt, want)
						}
						if _, updated := assets[a.tracker.fromAssetID]; updated != updates {
							t.Errorf("%s: the balance is updated: %t", when, updated)
						}
						noted := uint64(1) // none
						for len(ch.C) > 0 {
							if note, is := (<-ch.C).(*OrderNote); is {
								noted = note.Order.LockedAmt
							}
						}
						if noted != want && (updates || noted != 1) {
							t.Errorf("%s: the last note says that %d is locked, want %d", when, noted, want)
						}
					}
					check("not sent", 2*dcrBtcLotSize, false)
					if sent {
						w.set(true, true, nil)
						if sendErr != nil { // the change is not locked yet
							w.fundErr = errors.New("test error")
							check("sent, the change not found", 0, true)
							w.fundErr = nil
						}
						check("sent", dcrBtcLotSize, true)
						return
					}
					a.matchedAgo(a.tracker.lockTimeMaker + time.Minute)
					check("after its bound", 0, true)
					check("after that", 0, false)
					a.matchedAgo(a.tracker.lockTimeMaker + unsentSwapWait + time.Minute)
					check("given up", 0, true)
				})
			}
		}
	}
	a, _, _ := newTNetAudit(t, order.Maker)
	a.tracker.unsentInputs = asset.Coins{&tCoin{val: 2}, &tCoin{val: 3}}
	if amt := a.tracker.lockedAmount(); amt != 5 {
		t.Errorf("%d locked in two coins, want 5", amt)
	}
}

// TestUnsentSwapFoundLate checks that the inputs of a swap that turns up after its
// bound are not returned: they are spent, and a VAR wallet that mixes would try to
// move them.
func TestUnsentSwapFoundLate(t *testing.T) {
	a, w, _ := newTNetAudit(t, order.Maker)
	w.set(true, false, errors.New("test error"))
	a.rig.core.tick(a.tracker)
	input := w.txs[0].inputs[0]
	w.txs[0].stored = true
	a.matchedAgo(a.tracker.lockTimeMaker + time.Minute)
	a.tryAgain(t)
	if a.match.MetaData.Proof.UnsentSwap != nil || !w.locked[input] || len(a.tracker.unsentInputs) != 0 {
		t.Fatalf("input locked %t, %d known", w.locked[input], len(a.tracker.unsentInputs))
	}
}

// TestMatchSwapUnsent checks that an order's match says that our swap is not sent,
// from the failed send, also over a restart, until the wallet has the transaction
// or the match is given up.
func TestMatchSwapUnsent(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		for _, sent := range []bool{true, false} {
			a, w, _ := newTNetAudit(t, side)
			a.inits()
			check := func(when string, want bool) {
				t.Helper()
				match := a.tracker.coreOrder().Matches[0]
				if match.SwapUnsent != want || (match.Swap != nil) != (when != "before the send") {
					t.Fatalf("%s: unsent %t, want %t; swap %v", when, match.SwapUnsent, want, match.Swap)
				}
			}
			check("before the send", false)
			w.set(false, false, errors.New("test error"))
			a.rig.core.tick(a.tracker)
			check("after a failed send", true)
			a.restartOrder(t)
			check("after a restart", true)
			if sent {
				w.set(true, true, nil)
				a.tryAgain(t)
				check("sent", false)
				continue
			}
			a.matchedAgo(unsentSwapWait + 48*time.Hour)
			a.tryAgain(t)
			check("given up", false)
		}
	})
}

// TestUnsentSwapDropped checks that no lock is left of a swap that has not got out
// by its bound, also if the wallet fails to find the coins once, and that a match
// which waits for the change is told, and one that is swapped is not touched.
func TestUnsentSwapDropped(t *testing.T) {
	for _, noChange := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("noChange=%t,restart=%t", noChange, restart), func(t *testing.T) {
				a, w, boltDB := newTNetAudit(t, order.Maker)
				w.noChange = noChange
				w.set(false, false, nil)
				w.fundErr = errors.New("test error") // the coins are locked already
				a.rig.core.tick(a.tracker)
				w.fundErr = nil
				if a.tracker.changeLocked == noChange || len(a.tracker.unsentInputs) != 1 {
					t.Fatalf("change locked %t, %d inputs", a.tracker.changeLocked, len(a.tracker.unsentInputs))
				}
				swapped, waits := a.addOurMatch(t, order.Maker, boltDB), a.addOurMatch(t, order.Maker, boltDB)
				swapped.Status = order.MakerSwapCast
				swapped.MetaData.Proof.ContractData, swapped.MetaData.Proof.MakerSwap = encode.RandomBytes(75), encode.RandomBytes(36)
				if err := boltDB.UpdateMatch(&swapped.MetaMatch); err != nil {
					t.Fatal(err)
				}
				input, change := w.txs[0].inputs[0], w.txs[0].change.ID().String()
				if restart {
					w.locked = make(map[string]bool)
					a.restartOrder(t)
					swapped, waits = a.tracker.matches[swapped.MatchID], a.tracker.matches[waits.MatchID]
				} else if w.locked[change] == noChange {
					t.Fatal("the change is not locked by Swap")
				}
				w.fundErr = errors.New("test error")
				a.tryAgain(t)
				w.fundErr = nil
				w.locked[input] = true
				a.matchedAgo(a.tracker.lockTimeMaker + time.Minute)
				w.returnErr = errors.New("test error")
				a.tryAgain(t)
				w.returnErr = nil
				a.tryAgain(t)
				if w.locked[input] || a.tracker.change != nil || w.locked[change] || a.tracker.changeLocked || a.tracker.hasFundingCoins() {
					t.Fatalf("locked: input %t, change %t", w.locked[input], a.tracker.changeLocked)
				}
				if swapped.swapErr != nil || waits.swapErr == nil {
					t.Fatalf("swapped: %v, waits: %v", swapped.swapErr, waits.swapErr)
				}
			})
		}
	}
}

// TestUnsentSwapEndRefused checks that a match is not given up while the wallet
// refuses to return the coins of its swap: nothing would return them later, and the
// change of a swap that never got out would pay for the order's next one.
func TestUnsentSwapEndRefused(t *testing.T) {
	for _, refused := range []string{"input", "change"} {
		t.Run(refused, func(t *testing.T) {
			bothSides(t, func(t *testing.T, side order.MatchSide) {
				a, w, _ := newTNetAudit(t, side)
				w.contractExpired, w.refundErr = true, asset.CoinNotFoundError
				to := &TAccountLocker{TXCWallet: a.to}
				a.tracker.wallets.toWallet.Wallet = to
				a.tracker.redemptionReserves, a.tracker.redemptionLocked = 1000, 1000
				w.set(false, false, nil)
				a.rig.core.tick(a.tracker)
				w.refused = w.txs[0].inputs[0]
				if refused == "change" {
					w.refused = w.txs[0].change.ID().String()
				}
				a.matchedAgo(a.tracker.lockTimeMaker + unsentSwapWait + time.Minute) // the later one
				w.returnErr = errors.New("test error")
				a.tryAgain(t)
				if a.match.Status == order.MatchConfirmed || len(w.locked) != 1 || !w.locked[w.refused] || a.tracker.lockedAmount() == 0 {
					t.Fatalf("status %v, locked %v, %d", a.match.Status, w.locked, a.tracker.lockedAmount())
				}
				w.returnErr = nil
				a.tryAgain(t)
				if a.match.Status != order.MatchConfirmed || len(w.locked) != 0 || a.tracker.hasFundingCoins() {
					t.Fatalf("status %v, locked %v", a.match.Status, w.locked)
				}
				if want := applyFraction(a.match.Quantity, a.tracker.Trade().Quantity, 1000); to.redemptionUnlocked != want {
					t.Fatalf("%d of the reserves for the redemption returned, want %d", to.redemptionUnlocked, want)
				}
			})
		})
	}
}

// TestUnsentSwapYounger checks that all matches of a transaction are revoked at
// the first of their lock times, since it is not sent any more.
func TestUnsentSwapYounger(t *testing.T) {
	a, w, boltDB := newTNetAudit(t, order.Maker)
	younger := a.addOurMatch(t, order.Maker, boltDB)
	w.set(false, false, errors.New("test error"))
	a.rig.core.tick(a.tracker)
	a.matchedAgo(a.tracker.lockTimeMaker + time.Minute)
	now := uint64(time.Now().UnixMilli())
	younger.MetaData.Proof.Auth.MatchStamp, younger.MetaData.Stamp = now, now
	a.tryAgain(t)
	if len(w.sends) != 1 || !younger.MetaData.Proof.IsRevoked() {
		t.Fatalf("%d sends, revoked %t", len(w.sends), younger.MetaData.Proof.IsRevoked())
	}

	a.matchedAgo(a.tracker.lockTimeMaker + unsentSwapWait + time.Minute)
	a.tryAgain(t)
	if a.match.Status != order.MatchConfirmed || younger.Status != order.MatchConfirmed {
		t.Fatalf("%v and %v at the end", a.match.Status, younger.Status)
	}

	younger.MetaData.Proof.UnsentSwap = &db.UnsentSwap{Tx: encode.RandomBytes(100)}
	a.match.Status, younger.Status = order.MakerSwapCast, order.MakerSwapCast
	if matches, _ := a.tracker.unsentSwap(); len(matches) != 1 {
		t.Fatalf("%d matches of one of two transactions", len(matches))
	}
}

// TestCancelUnfunded checks which orders without coins are canceled: those that the
// server may still match.
func TestCancelUnfunded(t *testing.T) {
	limit := func(force order.TimeInForce, status order.OrderStatus) func(*trackedTrade) {
		return func(tr *trackedTrade) {
			tr.Order.(*order.LimitOrder).Force, tr.metaData.Status = force, status
		}
	}
	for _, tt := range []struct {
		name     string
		set      func(*trackedTrade)
		canceled bool
	}{
		{"booked", limit(order.StandingTiF, order.OrderStatusBooked), true},
		{"in an epoch", limit(order.StandingTiF, order.OrderStatusEpoch), true},
		{"executed", limit(order.StandingTiF, order.OrderStatusExecuted), false},
		{"immediate", limit(order.ImmediateTiF, order.OrderStatusEpoch), false},
		{"market", func(tr *trackedTrade) { tr.Order = &order.MarketOrder{} }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, _, _ := newTNetAudit(t, order.Maker)
			a.rig.queueCancel(nil)
			tt.set(a.tracker)
			a.tracker.cancelAt = time.Now().Add(-time.Minute)
			a.rig.core.cancelUnfunded(a.tracker)
			a.rig.core.wg.Wait()
			if canceled := a.tracker.cancel != nil; canceled != tt.canceled {
				t.Fatalf("canceled: %t", canceled)
			}
		})
	}
}

// TestTooLateToSwap checks until when a swap is made, or its server told of it.
func TestTooLateToSwap(t *testing.T) {
	a, _, _ := newTNetAudit(t, order.Maker)
	taker := a.tracker.lockTimeTaker
	for _, tt := range []struct {
		side order.MatchSide
		left time.Duration // until the taker's lock time
		want bool
	}{
		{order.Maker, taker/8 + time.Minute, false},
		{order.Maker, taker/8 - time.Minute, true},
		{order.Taker, time.Minute, false},
		{order.Taker, -time.Minute, true},
	} {
		a.match.Side = tt.side
		a.matchedAgo(taker - tt.left)
		if late := a.tracker.tooLateToSwap(a.match); late != tt.want {
			t.Errorf("%v, %v left: too late: %t", tt.side, tt.left, late)
		}
	}
}

// TestUnsentSwapChangeNeeded checks that an order which is matched to the end keeps
// the change of its unsent swap for a match that is not swapped yet.
func TestUnsentSwapChangeNeeded(t *testing.T) {
	a, w, boltDB := newTNetAudit(t, order.Maker)
	w.set(false, false, errors.New("test error"))
	a.rig.core.tick(a.tracker)
	a.addOurMatch(t, order.Maker, boltDB)
	a.tracker.metaData.Status = order.OrderStatusExecuted
	if a.tracker.maybeReturnCoins() || w.returned != 0 {
		t.Fatal("the coins of a match that waits for its swap are returned")
	}
	w.set(true, true, nil)
	a.tryAgain(t)
	a.tryAgain(t)
	if w.swapCounter != 2 || !bytes.Equal(w.lastSwaps[1].Inputs[0].ID(), w.txs[0].change.id) {
		t.Fatalf("%d swaps", w.swapCounter)
	}
}

// TestCancelUnfundedNoAnswer checks that a server which does not answer the cancel
// of an order does not hold up the refund of another match, that it is not asked
// at each tick, and not while it is not connected.
func TestCancelUnfundedNoAnswer(t *testing.T) {
	a, w, boltDB := newTNetAudit(t, order.Maker)
	a.tracker.Order.(*order.LimitOrder).Force = order.StandingTiF
	inits := a.inits()
	asked := make(chan func(), 10)
	for range cap(asked) {
		a.rig.ws.queueResponse(msgjson.CancelRoute, func(msg *msgjson.Message, f msgFunc) error {
			asked <- func() {
				resp, _ := msgjson.NewResponse(msg.ID, nil, msgjson.NewError(msgjson.RPCInternalError, "test error"))
				f(resp)
			}
			return nil
		})
	}
	noQuestion := func(when string) {
		t.Helper()
		select {
		case answer := <-asked:
			answer()
			t.Fatalf("asked %s", when)
		case <-time.After(50 * time.Millisecond):
		}
	}
	answer := func() {
		t.Helper()
		select {
		case f := <-asked:
			f()
		case <-time.After(10 * time.Second):
			t.Fatal("not asked")
		}
	}
	a.rig.core.tick(a.tracker)
	waitInit(t, inits, w.txs[0].contracts[0])
	other := a.addOurMatch(t, order.Maker, boltDB)
	w.set(false, false, errors.New("test error"))
	a.tryAgain(t)
	if w.swapCounter != 2 {
		t.Fatalf("%d swaps", w.swapCounter)
	}
	if err := a.revokeMatch(other.MatchID, true); err != nil {
		t.Fatal(err)
	}

	a.tryAgain(t)
	noQuestion("at once")
	if d := time.Until(a.tracker.cancelAt); d < time.Minute || d > 2*time.Minute {
		t.Errorf("to be canceled in %v", d)
	}
	a.tracker.cancelAt = time.Now()
	atomic.StoreUint32(&a.rig.dc.connectionStatus, uint32(comms.Disconnected))
	a.tryAgain(t)
	noQuestion("a server that is not connected")
	atomic.StoreUint32(&a.rig.dc.connectionStatus, uint32(comms.Connected))

	w.contractExpired = true
	ticked := make(chan struct{})
	go func() {
		a.tryAgain(t)
		close(ticked)
	}()
	select {
	case <-ticked:
	case <-time.After(10 * time.Second):
		answer() // which the tick waits for
		t.Fatal("no refund before the server's answer")
	}
	if len(w.refunds) != 1 || !bytes.Equal(w.refunds[0], w.txs[0].contracts[0]) {
		t.Errorf("%d refunds", len(w.refunds))
	}
	answer()
	a.rig.core.wg.Wait()
	a.tryAgain(t)
	noQuestion("again at the next tick")
	if d := time.Until(a.tracker.cancelAt); d < 9*time.Minute || d > 10*time.Minute {
		t.Errorf("asked again in %v", d)
	}
	a.tracker.cancelAt = time.Now()
	a.tryAgain(t)
	answer()
	a.rig.core.wg.Wait()
}
