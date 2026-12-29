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
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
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
	change      *tCoin
	out, stored bool // a peer has it, the wallet has it
}

// tNetWallet makes another contract at each swap, as the BTC and VAR wallets do.
// What becomes of a transaction does not depend on what the send returns.
type tNetWallet struct {
	*TXCWallet
	mtx           sync.Mutex
	txs           []*tSentSwap
	sends         [][]byte
	getsOut, kept bool // by a peer, by the wallet
	sendErr       error
	onSend        func() // while a peer may have it
	refunds       []dex.Bytes
	lookUpErr     error
}

func (w *tNetWallet) FeeRate() uint64 { return tMaxFeeRate }

func (w *tNetWallet) Swap(swaps *asset.Swaps) ([]asset.Receipt, asset.Coin, uint64, error) {
	w.swapCounter++
	w.lastSwaps = append(w.lastSwaps, swaps)
	tx := &tSentSwap{raw: encode.RandomBytes(100), change: &tCoin{id: encode.RandomBytes(36), val: dcrBtcLotSize}}
	var receipts []asset.Receipt
	for _, c := range swaps.Contracts {
		r := &tReceipt{coin: &tCoin{id: encode.RandomBytes(36), val: c.Value}, contract: encode.RandomBytes(75)}
		receipts = append(receipts, r)
		tx.coinIDs, tx.contracts = append(tx.coinIDs, r.coin.id), append(tx.contracts, r.contract)
		tx.secretHash = append(tx.secretHash, c.SecretHash)
	}
	if swaps.BeforeSend != nil {
		if err := swaps.BeforeSend(tx.raw, receipts, tx.change, tSwapFeesPaid); err != nil {
			return nil, nil, 0, err
		}
	}
	w.mtx.Lock()
	w.txs = append(w.txs, tx)
	w.mtx.Unlock()
	if _, err := w.SendTransaction(tx.raw); err != nil {
		return nil, nil, 0, err
	}
	return receipts, tx.change, tSwapFeesPaid, nil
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

func (w *tNetWallet) SwapConfirmations(_ context.Context, coinID, _ dex.Bytes, _ time.Time) (uint32, bool, error) {
	if tx := w.find(coinID); tx == nil || !tx.out {
		return 0, false, asset.CoinNotFoundError
	}
	return 0, false, nil
}

// FundingCoins finds the change of a transaction the wallet has, and any coin
// that is not of a transaction.
func (w *tNetWallet) FundingCoins(ids []dex.Bytes) (coins asset.Coins, err error) {
	for _, id := range ids {
		tx := w.find(id)
		if tx != nil && !tx.stored {
			return nil, asset.CoinNotFoundError
		}
		coins = append(coins, &tCoin{id: id, val: dcrBtcLotSize})
	}
	return coins, nil
}

func (w *tNetWallet) Refund(coinID, contract dex.Bytes, _ uint64) (dex.Bytes, error) {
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
	w := &tNetWallet{TXCWallet: a.from, getsOut: true, kept: true}
	a.tracker.wallets.fromWallet.Wallet = w
	a.rig.core.loggedIn = true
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
	if !a.rig.core.resumeTrade(tracker, a.rig.crypter, make(map[uint32]bool), make(assetMap)) {
		t.Fatal("the order is not resumed")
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

func (a *tAudit) matchedAgo(d time.Duration) {
	stamp := uint64(time.Now().Add(-d).UnixMilli())
	for _, m := range a.tracker.matches {
		auth := &m.MetaData.Proof.Auth
		auth.MatchStamp, auth.AuditStamp, m.MetaData.Stamp = stamp, stamp, stamp
	}
}

// nextTry lets a match that waits after a failed send be tried at the next tick.
func (a *tAudit) nextTry() {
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
// time shows the maker a contract that it can still redeem, and the maker's, whose
// secret nobody knows, for 15 days. A transaction with both has the taker's time.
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
		{"maker, after its lock time", order.Maker, false, func(a *tAudit) time.Duration { return a.tracker.lockTimeMaker + time.Minute }, true, false},
		{"maker, before 15 days", order.Maker, false, func(*tAudit) time.Duration { return 15*day - time.Minute }, true, false},
		{"maker, after 15 days", order.Maker, false, func(*tAudit) time.Duration { return 15*day + time.Minute }, false, false},
		{"maker, just before the end", order.Maker, false, func(*tAudit) time.Duration { return 30*day - time.Minute }, false, false},
		{"maker, at the end", order.Maker, false, func(*tAudit) time.Duration { return 30*day + time.Minute }, false, true},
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
				if restart {
					a.restartOrder(t)
				}
				a.tryAgain(t)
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
				returned := len(w.returnedCoins) > 0
				if returned != (!tt.sent && !restart) { // what another order may have locked stays locked
					t.Errorf("inputs returned: %t", returned)
				}
				if tt.sent || tt.ended {
					return
				}
				// It got out after all, and is refunded.
				w.contractExpired = true
				w.txs[0].out, w.txs[0].stored = true, true
				a.tryAgain(t)
				a.tryAgain(t)
				noInit(t, inits)
				if len(w.sends) != 1 || len(w.refunds) == 0 {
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
	if a.match.Status == order.MatchConfirmed || len(w.returnedCoins) > 0 {
		t.Fatal("ended by a wallet that does not answer")
	}
	w.lookUpErr = nil
	a.tracker.wallets.fromWallet.syncStatus = &asset.SyncStatus{}
	a.tryAgain(t)
	if a.match.Status == order.MatchConfirmed {
		t.Fatal("ended by a wallet that is not synced")
	}
	a.tracker.wallets.fromWallet.syncStatus = &asset.SyncStatus{Synced: true}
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
		a.tryAgain(t)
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
		if err := a.tracker.revokeMatch(a.match.MatchID, true); err != nil {
			t.Fatal(err)
		}
		a.restartOrder(t)
		w.set(true, true, nil)
		a.tryAgain(t)
		w.contractExpired = true
		a.tryAgain(t)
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

// TestSwapNotStored checks that a swap that cannot be stored is not sent, and
// that another is made later as if there had been none.
func TestSwapNotStored(t *testing.T) {
	bothSides(t, func(t *testing.T, side order.MatchSide) {
		a, w, boltDB := newTNetAudit(t, side)
		inits := a.inits()
		failing := &tFailingDB{boltDB, errors.New("test error")}
		a.tracker.db = failing
		change, paid, status := a.tracker.change, a.tracker.metaData.SwapFeesPaid, a.match.Status
		changeCoin := a.tracker.metaData.ChangeCoin
		a.rig.core.tick(a.tracker)
		proof := &a.match.MetaData.Proof
		if len(w.txs) > 0 || len(proof.ContractData) > 0 || proof.UnsentSwap != nil || a.match.Status != status ||
			len(proof.MakerSwap) > 0 != (side == order.Taker) || len(proof.TakerSwap) > 0 {
			t.Fatalf("%d sent, match %+v", len(w.txs), proof)
		}
		if a.tracker.change != change || !a.tracker.changeLocked || a.tracker.changeSought || a.tracker.coinsLocked ||
			a.tracker.metaData.SwapFeesPaid != paid || !bytes.Equal(a.tracker.metaData.ChangeCoin, changeCoin) {
			t.Fatal("the order has changed")
		}
		failing.err = nil
		a.tryAgain(t)
		if len(w.txs) != 1 {
			t.Fatalf("%d transactions", len(w.txs))
		}
		waitInit(t, inits, w.txs[0].contracts[0])
		a.checkRecords(t, w, boltDB)
	})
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
					case <-inits:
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
		a.tryAgain(t)
		if len(w.sends) != 1 || w.swapCounter != 1 {
			t.Fatalf("%d sends, %d swaps", len(w.sends), w.swapCounter)
		}
	}
	noInit(t, inits)
	set(true, 1)
	a.tryAgain(t)
	waitInit(t, inits, w.txs[0].contracts[0])
}
