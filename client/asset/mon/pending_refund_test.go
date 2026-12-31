//go:build !harness && !vspd

package mon

import (
	"context"
	"crypto/sha256"
	"errors"
	"math/big"
	"reflect"
	"testing"
	"time"

	"decred.org/dcrdex/dex/encode"
	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/txscript"
	"github.com/monetarium/monetarium-node/txscript/sign"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	walleterrors "github.com/monetarium/monetarium-wallet/errors"
	"github.com/monetarium/monetarium-wallet/wallet"
)

// tPeers is a syncer that records what it gives to the peers.
type tPeers struct {
	*tDcrWallet
	got []*wire.MsgTx
	err error
}

func (p *tPeers) PublishTransactions(_ context.Context, txs ...*wire.MsgTx) error {
	p.got = append(p.got, txs...)
	return p.err
}

func (*tPeers) LoadTxFilter(context.Context, bool, []stdaddr.Address, []wire.OutPoint) error {
	return nil
}

// tKeepsWallet does not drop a transaction, and may not list them.
type tKeepsWallet struct {
	*extendedWallet
	listErr error
}

func (*tKeepsWallet) AbandonTransaction(context.Context, *chainhash.Hash) error { return tErr }

func (w *tKeepsWallet) GetTransactions(ctx context.Context, f func(*wallet.Block) (bool, error), start, end *wallet.BlockIdentifier) error {
	if w.listErr != nil {
		return w.listErr
	}
	return w.extendedWallet.GetTransactions(ctx, f, start, end)
}

func (s *tEndedSyncer) PublishTransactions(ctx context.Context, _ ...*wire.MsgTx) error {
	return s.wait(ctx)
}

// TestContractSpends checks that a mined spend is not among the pending ones, and that
// the search ends at a block before its time.
func TestContractSpends(t *testing.T) {
	ew, dcrw, shutdown := tNewHostWallet()
	defer shutdown()
	out := newOutPoint(&chainhash.Hash{5}, 1)
	block := func(header *wire.BlockHeader, value int64) *wallet.Block {
		tx := wire.NewMsgTx()
		tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&out.txHash, out.vout, wire.TxTreeRegular), 1, nil))
		tx.AddTxOut(wire.NewTxOut(value, tP2PKHScript))
		b, err := tx.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		return &wallet.Block{Header: header, Transactions: []wallet.TransactionSummary{{Transaction: b}}}
	}
	since := time.Unix(1e9, 0)
	header := func(at time.Time) *wire.BlockHeader { return &wire.BlockHeader{Timestamp: at} }
	dcrw.blocks = []*wallet.Block{block(nil, 1), block(header(since), 2), block(header(since.Add(-time.Second)), 3), block(header(since), 4)}
	pending, mined, err := ew.wallet.(builtInWallet).contractSpends(tCtx, []outPoint{{vout: 7}, out}, since)
	if err != nil || len(pending) != 1 || pending[0].TxOut[0].Value != 1 || len(mined) != 1 || mined[0].TxOut[0].Value != 2 {
		t.Errorf("%d pending spends, %d mined, error %v", len(pending), len(mined), err)
	}
	if want := header(since).BlockHash(); dcrw.mainchainAsked != want {
		t.Errorf("asked if block %s is in the chain, not %s", dcrw.mainchainAsked, want)
	}
	for what, is := range map[string]*bool{"disapproved": &dcrw.mainchainInvalidated, "not in the chain any more": &dcrw.mainchainDontHave} {
		*is = true
		if pending, mined, err := ew.wallet.(builtInWallet).contractSpends(tCtx, []outPoint{out}, since); err != nil || len(pending) != 1 || len(mined) != 0 {
			t.Errorf("block %s: %d pending spends, %d mined, error %v", what, len(pending), len(mined), err)
		}
		*is = false
	}
	if from, to := wallet.NewBlockIdentifierFromHeight(-1), wallet.NewBlockIdentifierFromHeight(0); !reflect.DeepEqual(dcrw.txsFrom, from) || !reflect.DeepEqual(dcrw.txsTo, to) {
		t.Errorf("listed from %+v to %+v, not from the pending ones down", dcrw.txsFrom, dcrw.txsTo)
	}
	dcrw.blocks = append([]*wallet.Block{block(header(since.Add(time.Second)), 5)}, dcrw.blocks...)
	dcrw.mainchainErr, dcrw.mainchainErrOnce = tErr, true
	if _, _, err := ew.wallet.(builtInWallet).contractSpends(tCtx, []outPoint{out}, since); !errors.Is(err, tErr) {
		t.Errorf("block not known: error %v", err)
	}
	if pending, mined, err := ew.wallet.(builtInWallet).contractSpends(tCtx, []outPoint{{vout: 7}}, since); err != nil || len(pending)+len(mined) != 0 {
		t.Errorf("another contract: %d pending spends, %d mined, error %v", len(pending), len(mined), err)
	}
}

// TestRelayEnds checks that a relay ends with its syncer.
func TestRelayEnds(t *testing.T) {
	syncer := newTEndedSyncer()
	w := &spvWallet{spv: syncer}
	done := make(chan error, 1)
	go func() { done <- w.relay(tCtx, wire.NewMsgTx()) }()
	<-syncer.begun
	close(syncer.done)
	select {
	case err := <-done:
		if err == nil {
			t.Error("no error")
		}
	case <-time.After(20 * time.Second):
		t.Error("still waiting")
	}
}

// TestPendingRefund checks on a wallet itself, the native one's and the host's, that
// a pending spend of our contract is dropped, whichever account it pays, unless it
// is our refund, and that the wallet takes our refund then. If it has another spend by
// the time of the send, the peers are given ours.
func TestPendingRefund(t *testing.T) {
	const val = 5e8
	for name, host := range map[string]bool{"native": false, "host": true} {
		t.Run(name, func(t *testing.T) {
			ew, _, shutdown := tNewHostWallet()
			defer shutdown()
			w := tOpenWallet(t, tChainParams, []byte("pw"))
			if err := w.Unlock(tCtx, []byte("pw"), nil); err != nil {
				t.Fatal(err)
			}
			acct, err := w.NextAccount(tCtx, "dex")
			if err != nil {
				t.Fatal(err)
			}
			spvw := &spvWallet{dcrWallet: &extendedWallet{w}, chainParams: tChainParams, log: tLogger}
			ew.wallet = spvw
			if host {
				ew.wallet = &hostSPVWallet{spvWallet: spvw, w: w, acct: acct}
			}
			ew.currentTip.Store(&block{hash: &tChainParams.GenesisHash})

			key := func() (*secp256k1.PrivateKey, string) {
				k, err := secp256k1.GeneratePrivateKey()
				if err != nil {
					t.Fatal(err)
				}
				a, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(stdaddr.Hash160(k.PubKey().SerializeCompressed()), tChainParams)
				if err != nil {
					t.Fatal(err)
				}
				return k, a.String()
			}
			ours, ourAddr := key()
			theirs, theirAddr := key()
			secret := encode.RandomBytes(32)
			secretHash := sha256.Sum256(secret)
			lockTime := time.Now().Add(-time.Hour).Unix()
			contract, err := dexmon.MakeContract(theirAddr, ourAddr, secretHash[:], lockTime, tChainParams)
			if err != nil {
				t.Fatal(err)
			}
			swapHash := chainhash.Hash{5}
			const noAcct = 99
			// spend pays the account, or none of the wallet's with noAcct, and has the secret if it is a redemption.
			spend := func(k *secp256k1.PrivateKey, secret []byte, lockTime int64, acct uint32) *wire.MsgTx {
				var addr stdaddr.Address = tPKHAddr
				if acct != noAcct {
					var err error
					if addr, err = w.NewExternalAddress(tCtx, acct); err != nil {
						t.Fatal(err)
					}
				}
				_, script := addr.PaymentScript()
				tx := wire.NewMsgTx()
				tx.LockTime = uint32(lockTime)
				tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{6}}, 0, nil)) // another coin
				tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&swapHash, 0, wire.TxTreeRegular), val, nil))
				tx.TxIn[1].Sequence = wire.MaxTxInSequenceNum - 1
				tx.AddTxOut(wire.NewTxOut(val-1000, script))
				sig, err := sign.RawTxInSignature(tx, 1, contract, txscript.SigHashAll, k.Serialize(), dcrec.STEcdsaSecp256k1)
				if err != nil {
					t.Fatal(err)
				}
				if pub := k.PubKey().SerializeCompressed(); secret != nil {
					tx.TxIn[1].SignatureScript, err = dexmon.RedeemP2SHContract(contract, sig, pub, secret)
				} else {
					tx.TxIn[1].SignatureScript, err = dexmon.RefundP2SHContract(contract, sig, pub)
				}
				if err != nil {
					t.Fatal(err)
				}
				return tx
			}
			has := func(tx *wire.MsgTx) bool {
				h := tx.TxHash()
				_, err := spvw.TxDetails(tCtx, &h)
				return err == nil
			}
			pendingRefund := func(out outPoint) *wire.MsgTx {
				tx, err := ew.pendingRefund(out, contract)
				if err != nil {
					t.Fatal(err)
				}
				return tx
			}
			mixed := spend(theirs, secret, lockTime, acct)
			mixed.AddTxOut(wire.NewTxOutSKA(big.NewInt(1), 1, mixed.TxOut[0].PkScript))
			out := newOutPoint(&swapHash, 0)
			refund := spend(ours, nil, lockTime, acct)
			otherRefund := spend(theirs, nil, lockTime, acct)
			otherRefund.TxIn[0], otherRefund.TxIn[1] = otherRefund.TxIn[1], otherRefund.TxIn[0] // as ours has it
			refused := spend(ours, nil, lockTime, acct)
			refused.TxIn[1].SignatureScript = append([]byte{txscript.OP_1}, refused.TxIn[1].SignatureScript...)
			for what, tx := range map[string]*wire.MsgTx{
				"a redemption with a later lock time":       spend(theirs, secret, time.Now().Add(time.Hour).Unix(), acct),
				"a redemption that pays another account":    spend(theirs, secret, lockTime, 0),
				"a redemption that pays the wallet nothing": spend(theirs, secret, lockTime, noAcct),
				"a refund that is not ours":                 otherRefund,
				"a redemption with one more output":         mixed,
				"a refund that the nodes refuse":            refused,
			} {
				if err := w.AddTransaction(tCtx, tx, nil); err != nil || !has(tx) {
					t.Fatalf("%s is not in the wallet: %v", what, err)
				}
				if err := ew.checkSpend(tx, inputOf(tx, out), contract); (err == nil) == (tx == otherRefund || tx == mixed || tx == refused) {
					t.Errorf("%s: %v", what, err)
				}
				if w.AddTransaction(tCtx, refund, nil) == nil {
					t.Fatalf("the wallet takes our refund beside %s", what)
				}
				if got := pendingRefund(out); got != nil || has(tx) {
					t.Errorf("%s: taken for our refund %t, still in the wallet %t", what, got != nil, has(tx))
				}
			}

			again := spend(theirs, secret, lockTime, acct)
			if err := w.AddTransaction(tCtx, again, nil); err != nil {
				t.Fatal(err)
			}
			peers := &tPeers{tDcrWallet: new(tDcrWallet)}
			spvw.spv = peers
			if _, err := ew.sendRefund(refund); !errors.Is(err, walleterrors.DoubleSpend) || has(refund) || len(peers.got) != 1 || peers.got[0] != refund {
				t.Errorf("beside another spend: error %v, peers were given %d", err, len(peers.got))
			}
			spvw.dcrWallet = &tKeepsWallet{extendedWallet: &extendedWallet{w}, listErr: tErr}
			if tx, err := ew.pendingRefund(out, contract); err != nil || tx != nil {
				t.Errorf("transactions not listed: error %v, so no refund is sent", err)
			}
			spvw.dcrWallet = &tKeepsWallet{extendedWallet: &extendedWallet{w}}
			if tx, err := ew.pendingRefund(out, contract); !errors.Is(err, tErr) || tx != nil {
				t.Errorf("a spend that is not dropped: error %v", err)
			}
			spvw.dcrWallet = &extendedWallet{w}
			pendingRefund(out)
			peers.got, peers.err = nil, tErr
			if _, err := ew.sendRefund(refund); !errors.Is(err, tErr) || len(peers.got) != 1 {
				t.Errorf("no peers: error %v, asked %d times", err, len(peers.got))
			}
			if err := w.AddTransaction(tCtx, refund, nil); err != nil {
				t.Fatalf("our refund is refused: %v", err)
			}
			if got := pendingRefund(out); got == nil || got.TxHash() != refund.TxHash() || !has(refund) {
				t.Error("our refund is not found")
			}
			if pendingRefund(newOutPoint(&swapHash, 1)) != nil || !has(refund) {
				t.Error("found for another contract")
			}
		})
	}
}
