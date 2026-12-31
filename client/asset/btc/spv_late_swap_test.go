//go:build !spvlive && !harness

package btc

import (
	"encoding/hex"
	"errors"
	"slices"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wtxmgr"
)

// label stores the time until which the transaction is sent, as a swap does.
func (r *tKeptRig) label(tx *wire.MsgTx, until time.Time) {
	r.Helper()
	hash := tx.TxHash()
	if err := r.w.LabelSwap(&hash, until); err != nil {
		r.Fatal(err)
	}
}

// TestLateSwap checks that a swap past its lock time is not sent again, by the
// repeat or at a start, that it stays pending while nodes may have it, and that the
// next start after that frees its coin, unless a pending transaction spends its
// change. One before its lock time is sent.
func TestLateSwap(t *testing.T) {
	r := newKeptRig(t, tNever)
	late, old, swap, parent := r.spend(0, 5e7), r.spend(1, 5e7), r.spend(2, 5e7), r.spend(3, 5e7)
	parent.AddTxOut(wire.NewTxOut(4e7, payTo(t, r.addr)))
	hash := parent.TxHash()
	child := tKeptTx(wire.NewOutPoint(&hash, 1), nil, 3e7, []byte{0x51})
	tFirst(late, swap, child)
	for _, tx := range []*wire.MsgTx{late, old, swap, parent} {
		r.label(tx, time.Now().Add(time.Hour))
		if err := r.send(tx); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.send(child); err != nil {
		t.Fatal(err)
	}
	const expiry = 14 * 24 * time.Hour
	r.label(late, time.Now().Add(time.Hour-expiry))
	r.label(old, time.Now().Add(-time.Minute-expiry))
	r.label(parent, time.Now().Add(-time.Minute-expiry))
	sent := map[chainhash.Hash]bool{swap.TxHash(): true, child.TxHash(): true}
	var last chainhash.Hash
	for range 4 {
		tx := r.w.chainClient.nextPending(last)
		if tx == nil || !sent[tx.TxHash()] || tx.TxHash() == last {
			t.Fatalf("%v is sent again", tx)
		}
		last = tx.TxHash()
	}
	r.w.Stop()
	r.start()
	peer := &tPeer{asks: true}
	r.connect(peer)
	r.sync()
	for range len(sent) {
		select {
		case got := <-peer.taken:
			if !sent[got.TxHash()] {
				t.Fatalf("sent %s", got.TxHash())
			}
			delete(sent, got.TxHash())
		case <-time.After(20 * time.Second):
			t.Fatal("not sent at the start")
		}
	}
	r.waitFor("the old swap's end", func() bool { return r.height(old) == -2 })
	time.Sleep(3 * time.Second)
	if n := len(peer.taken); n != 0 {
		t.Fatalf("%d more sent", n)
	}
	r.label(late, time.Now().Add(-time.Minute))
	if _, err := r.w.chainClient.SendRawTransaction(late, false); err != nil || len(peer.taken) != 0 {
		t.Fatalf("%d sent a minute after the lock time, error %v", len(peer.taken), err)
	}
	for _, tx := range []*wire.MsgTx{late, swap, parent, child} {
		r.checkPending(tx, 3)
	}
}

// TestSwapRefusedLate checks that a refusal which comes after the lock time ends a
// swap, and that one before it does not.
func TestSwapRefusedLate(t *testing.T) {
	r := newKeptRig(t, tNever)
	r.connect(&tPeer{}, refusing(tInvalid, true)) // the silent one delays the answer
	late, swap := r.spend(0, 5e7), r.spend(1, 5e7)
	r.label(late, time.Now().Add(3*time.Second))
	if err := r.send(late); err != nil {
		t.Fatal(err)
	}
	r.checkPending(late, 1)
	r.waitFor("the late swap's end", func() bool { return r.height(late) == -2 })
	r.label(swap, time.Now().Add(time.Hour))
	if err := r.send(swap); err != nil {
		t.Fatal(err)
	}
	time.Sleep(6 * time.Second)
	r.checkPending(swap, 1)
}

// TestLabelAfterRescan checks that a swap which is sent again after a forced rescan
// still has its lock time.
func TestLabelAfterRescan(t *testing.T) {
	r := newKeptRig(t, tNever)
	swap := r.spend(0, 5e7)
	r.label(swap, time.Now().Add(-time.Minute))
	if err := r.w.PublishTransaction(swap, ""); err != nil {
		t.Fatal(err)
	}
	r.w.ForceRescan()
	if h := r.height(swap); h != -2 {
		t.Fatalf("height %d after a forced rescan", h)
	}
	if err := r.w.PublishTransaction(swap, ""); err != nil {
		t.Fatal(err)
	}
	hash := swap.TxHash()
	if tx, err := wallet.UnstableAPI(r.w.Wallet).TxDetails(&hash); err != nil || tx == nil || !LateSwap(tx.Label, 0) {
		t.Fatalf("got %v, error %v", tx, err)
	}
}

// TestLateSwapChange checks that no coin is chosen which hangs on a swap that is past
// its lock time: neither the swap's change nor that of a pending transaction which
// spends it. An order that has such a coin still finds it, but cannot spend it. Once
// a block has the swap, all is as before.
func TestLateSwapChange(t *testing.T) {
	r := newKeptRig(t, tNever)
	var hang []*wire.MsgTx // the transactions whose output 1 hangs on a swap
	for i := range uint32(2) {
		swap := r.spend(i, 5e7)
		swap.AddTxOut(wire.NewTxOut(4e7, payTo(t, r.addr)))
		r.label(swap, time.Now().Add(time.Hour))
		if err := r.w.PublishTransaction(swap, ""); err != nil {
			t.Fatal(err)
		}
		hang = append(hang, swap)
	}
	swaps := slices.Clone(hang)
	hash := swaps[1].TxHash()
	child := r.spend(2, 1e7) // a mined coin first
	child.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&hash, 1), nil, nil))
	child.AddTxOut(wire.NewTxOut(3e7, payTo(t, r.addr)))
	childHash := child.TxHash()
	grandchild := tKeptTx(wire.NewOutPoint(&childHash, 1), nil, 1e7, payTo(t, r.addr))
	grandchild.AddTxOut(wire.NewTxOut(15e6, payTo(t, r.addr)))
	foreign := tKeptTx(&wire.OutPoint{Hash: chainhash.Hash{8}}, nil, 2e7, payTo(t, r.addr))
	for _, tx := range []*wire.MsgTx{child, grandchild, foreign} {
		if err := r.w.PublishTransaction(tx, ""); err != nil {
			t.Fatal(err)
		}
	}
	hang[1] = grandchild

	w := &spvWallet{log: tLogger, chainParams: r.params, acctName: "default"}
	check := func(when string, late bool) {
		t.Helper()
		w.wallet = r.w
		unspents, err := w.ListUnspent()
		if err != nil {
			t.Fatal(err)
		}
		utxos, known, sum, err := ConvertUnspent(0, unspents, r.params)
		if err != nil {
			t.Fatal(err)
		}
		coins, want := tCoins-3, uint64(tCoins-3)*1e8
		if !late {
			coins, want = coins+3, want+65e6
		}
		if len(utxos) != coins || sum != want || len(known) != tCoins {
			t.Errorf("%s: %d coins of %d to choose from, want %d of %d, %d known", when, len(utxos), sum, coins, want, len(known))
		}
		bal, err := w.Balances()
		if err != nil || toSatoshi(bal.Mine.Trusted) != want || toSatoshi(bal.Mine.Trusted+bal.Mine.Untrusted) != uint64(tCoins-3)*1e8+85e6 {
			t.Errorf("%s: balance %+v, want %d, error %v", when, bal.Mine, want, err)
		}
		btc := &baseWallet{node: w}
		for i, tx := range hang {
			pt := NewOutPoint(new(chainhash.Hash), 1)
			pt.TxHash = tx.TxHash()
			if known[pt] == nil {
				t.Errorf("%s: coin %d is not known", when, i)
			}
			if err := btc.checkLateSwap(pt); (err != nil) != late {
				t.Errorf("%s: coin %d: error %v", when, i, err)
			}
		}
		coin, unknown := NewOutPoint(&hash, 9), NewOutPoint(&chainhash.Hash{7}, 0)
		for _, pts := range [][]OutPoint{{coin, unknown}, {unknown, coin}} {
			if err := btc.checkLateSwap(pts...); (err != nil) != late {
				t.Errorf("%s: two coins, one unknown: error %v", when, err)
			}
		}
	}
	check("before the lock time", false)

	// What cannot be told to be free is not.
	w.wallet = &tLabeler{BTCWallet: r.w, unread: &hash}
	if unspents, err := w.ListUnspent(); err != nil {
		t.Fatal(err)
	} else if _, _, sum, err := ConvertUnspent(0, unspents, r.params); err != nil || sum != uint64(tCoins-3)*1e8+4e7 {
		t.Errorf("a swap is not read: %d to choose from, error %v", sum, err)
	}
	if bal, err := w.Balances(); err != nil || toSatoshi(bal.Mine.Trusted) != uint64(tCoins-3)*1e8+4e7 {
		t.Errorf("a swap is not read: balance %+v, error %v", bal, err)
	}
	for _, swap := range swaps {
		r.label(swap, time.Now().Add(-time.Minute))
	}
	check("after the lock time", true)
	r.w.Stop()
	r.mine(swaps...)
	r.start()
	r.sync()
	check("mined", false)
}

type tLabeler struct {
	BTCWallet
	hash  *chainhash.Hash
	until time.Time
	err   error

	parent *wtxmgr.TxDetails // of tTxHash
	unread *chainhash.Hash
}

var errUnread = errors.New("not read")

func (w *tLabeler) WalletTransaction(txHash *chainhash.Hash) (*wtxmgr.TxDetails, error) {
	if w.unread != nil && *txHash == *w.unread {
		return nil, errUnread
	}
	if w.parent != nil && *txHash == *tTxHash {
		return w.parent, nil
	}
	return w.BTCWallet.WalletTransaction(txHash)
}

func (w *tLabeler) LabelSwap(txHash *chainhash.Hash, until time.Time) error {
	w.hash, w.until = txHash, until
	return w.err
}

// TestSwapLabel checks that a swap has the first lock time of its contracts stored
// before it is handed over, that nothing is handed over or sent if that fails, and
// that one made after its lock time has none.
func TestSwapLabel(t *testing.T) {
	w, node, shutdown := tNewWallet(true, walletTypeSPV)
	defer shutdown()
	node.newAddress, node.changeAddr = tP2WPKHAddr, tP2WPKHAddr
	node.signFunc = func(tx *wire.MsgTx) { signFunc(tx, 0, true) }
	privBytes, _ := hex.DecodeString("b07209eec1a8fb6cfe5cb6ace36567406971a75c330db7101fb21bc679bc5330")
	privKey, _ := btcec.PrivKeyFromBytes(privBytes)
	node.privKeyForAddr, _ = btcutil.NewWIF(privKey, &chaincfg.MainNetParams, true)
	spvw := w.node.(*spvWallet)
	labeler := &tLabeler{BTCWallet: spvw.wallet, err: errors.New("not stored")}
	spvw.wallet = labeler

	first := time.Now().Add(time.Hour)
	contract := func(lockTime time.Time) *asset.Contract {
		return &asset.Contract{Address: tP2WPKHAddr, Value: toSatoshi(1), SecretHash: randBytes(32), LockTime: uint64(lockTime.Unix())}
	}
	var handed *chainhash.Hash
	swaps := &asset.Swaps{
		Inputs:    asset.Coins{NewOutput(&chainhash.Hash{7}, 0, toSatoshi(1)), NewOutput(tTxHash, 0, toSatoshi(5))},
		Contracts: []*asset.Contract{contract(first.Add(time.Hour)), contract(first), contract(first.Add(time.Minute))},
		FeeRate:   tBTC.MaxFeeRate,
		BeforeSend: func([]byte, []asset.Receipt, asset.Coin, uint64) error {
			handed = labeler.hash
			return nil
		},
	}
	if _, _, _, err := w.Swap(swaps); !errors.Is(err, labeler.err) || handed != nil || node.sentRawTx != nil {
		t.Fatalf("no label: handed over %t, sent %t, error %v", handed != nil, node.sentRawTx != nil, err)
	}
	labeler.hash, labeler.err = nil, nil

	// A swap is not paid with an output that hangs on a late one, nor is it pulled
	// into a block by an acceleration.
	pending := func(label string) *wtxmgr.TxDetails {
		tx := &wtxmgr.TxDetails{Label: label}
		tx.MsgTx = *tKeptTx(&wire.OutPoint{Hash: chainhash.Hash{9}}, nil, 1e8, nil)
		tx.Block.Height = -1
		return tx
	}
	lateSwap := pending(SwapLabel(time.Now().Add(-time.Minute)))
	change := NewOutput(tTxHash, 0, toSatoshi(5))
	node.changeAddrErr = errors.New("an address is used")
	node.listLockUnspent = []*RPCOutpoint{{TxID: tTxHash.String()}} // as while the order has more swaps
	for _, tt := range []struct {
		parent *wtxmgr.TxDetails
		unread *chainhash.Hash
		err    error
	}{
		{lateSwap, nil, asset.ErrLateSwap},
		{nil, tTxHash, errUnread},
		{pending(""), &chainhash.Hash{9}, errUnread},
	} {
		labeler.parent, labeler.unread = tt.parent, tt.unread
		if _, _, _, err := w.Swap(swaps); !errors.Is(err, tt.err) || labeler.hash != nil || handed != nil || node.sentRawTx != nil {
			t.Fatalf("paid with a late swap's change: label %t, handed over %t, sent %t, error %v", labeler.hash != nil, handed != nil, node.sentRawTx != nil, err)
		}
		for _, more := range []bool{true, false} {
			if err := w.changeCanBeAccelerated(change, more); !errors.Is(err, tt.err) {
				t.Fatalf("a late swap can be accelerated, more swaps %t: error %v", more, err)
			}
		}
	}
	node.changeAddrErr, node.listLockUnspent = nil, nil
	labeler.parent, labeler.unread = lateSwap, nil
	lateSwap.Block.Height = 5 // mined in between
	if _, _, _, err := w.Swap(swaps); err != nil {
		t.Fatal(err)
	}
	if handed == nil || *handed != node.sentRawTx.TxHash() || labeler.until.Unix() != first.Unix() {
		t.Fatalf("label of %v until %s, want %s until %s", handed, labeler.until, node.sentRawTx.TxHash(), first)
	}
	labeler.hash = nil
	swaps.Contracts = append(swaps.Contracts, contract(time.Now().Add(-time.Minute)))
	if _, _, _, err := w.Swap(swaps); err != nil || labeler.hash != nil {
		t.Fatalf("a late swap: label %t, error %v", labeler.hash != nil, err)
	}
}
