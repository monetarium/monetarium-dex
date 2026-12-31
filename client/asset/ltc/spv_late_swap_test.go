//go:build !spvlive && !harness

package ltc

import (
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	btcchainhash "github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/dcrlabs/ltcwallet/wallet"
	"github.com/ltcsuite/ltcd/chaincfg/chainhash"
	"github.com/ltcsuite/ltcd/wire"
)

// label stores the time until which the transaction is sent, as a swap does.
func (r *tKeptRig) label(tx *wire.MsgTx, until time.Time) {
	r.Helper()
	hash := btcchainhash.Hash(tx.TxHash())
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
	if err := r.w.Wallet.PublishTransaction(swap, ""); err != nil {
		t.Fatal(err)
	}
	r.w.ForceRescan()
	if h := r.height(swap); h != -2 {
		t.Fatalf("height %d after a forced rescan", h)
	}
	if err := r.w.Wallet.PublishTransaction(swap, ""); err != nil {
		t.Fatal(err)
	}
	hash := swap.TxHash()
	if tx, err := wallet.UnstableAPI(r.w.Wallet).TxDetails(&hash); err != nil || tx == nil || !btc.LateSwap(tx.Label, 0) {
		t.Fatalf("got %v, error %v", tx, err)
	}
}

// TestSwapLabelInDetails checks that btc's wallet, which must not spend the change of
// a late swap, sees the label of the transaction.
func TestSwapLabelInDetails(t *testing.T) {
	r := newKeptRig(t, tNever)
	swap := r.spend(0, 5e7)
	r.label(swap, time.Now().Add(-time.Minute))
	if err := r.w.Wallet.PublishTransaction(swap, ""); err != nil {
		t.Fatal(err)
	}
	hash := btcchainhash.Hash(swap.TxHash())
	if tx, err := r.w.WalletTransaction(&hash); err != nil || !btc.LateSwap(tx.Label, 0) {
		t.Fatalf("got %v, error %v", tx, err)
	}
}
