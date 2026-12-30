//go:build !spvlive && !harness

package btc

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/wallet"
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

// TestLateSwapChange checks that the change of a swap pays for nothing more once the
// swap's lock time has passed.
func TestLateSwapChange(t *testing.T) {
	r := newKeptRig(t, tNever)
	swap := r.spend(0, 5e7)
	swap.AddTxOut(wire.NewTxOut(4e7, payTo(t, r.addr)))
	r.label(swap, time.Now().Add(time.Hour))
	if err := r.w.PublishTransaction(swap, ""); err != nil {
		t.Fatal(err)
	}
	w := &spvWallet{wallet: r.w, log: tLogger, chainParams: r.params, acctName: "default"}
	safe := func() bool {
		unspents, err := w.ListUnspent()
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range unspents {
			if u.TxID == swap.TxHash().String() {
				return u.Safe()
			}
		}
		t.Fatal("the wallet does not have the change")
		return false
	}
	if !safe() {
		t.Fatal("the change is not safe before the lock time")
	}
	r.label(swap, time.Now().Add(-time.Minute))
	if safe() {
		t.Fatal("the change is safe after the lock time")
	}
}

type tLabeler struct {
	BTCWallet
	hash  *chainhash.Hash
	until time.Time
	err   error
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
		Inputs:    asset.Coins{NewOutput(tTxHash, 0, toSatoshi(5))},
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
