//go:build !spvlive && !harness

package btc

import (
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// tFillTo makes the node sign the first input with a witness, or a script, of the
// size that gives the transaction the weight.
func tFillTo(node *testData, segwit bool, weight int) {
	node.signFunc = func(tx *wire.MsgTx) {
		signFunc(tx, 0, segwit)
		now := func() int { return 3*tx.SerializeSizeStripped() + tx.SerializeSize() }
		if in := tx.TxIn[0]; segwit {
			in.Witness[0] = randBytes(len(in.Witness[0]) + weight - now())
			in.Witness[0] = in.Witness[0][:len(in.Witness[0])+weight-now()] // its length takes more bytes now
		} else {
			in.SignatureScript = randBytes(len(in.SignatureScript) + (weight-now())/4)
			in.SignatureScript = in.SignatureScript[:len(in.SignatureScript)+(weight-now())/4]
		}
	}
}

// TestTxTooLarge checks that a transaction of 400,000 weight units is sent, and
// that one above that is refused before it is sent, recorded or handed over, with
// its coins as they were.
func TestTxTooLarge(t *testing.T) {
	runRubric(t, testTxTooLarge)
}

func testTxTooLarge(t *testing.T, segwit bool, walletType string) {
	above := 400_004 // a byte more
	if segwit {
		above = 400_001
	}
	for _, weight := range []int{400_000, above} {
		wallet, node, shutdown := tNewWallet(segwit, walletType)
		defer shutdown()
		tooLarge := weight > 400_000
		check := func(what string, err error) {
			t.Helper()
			if errors.Is(err, asset.ErrTxTooLarge) != tooLarge || !tooLarge && err != nil {
				t.Errorf("%s of %d weight units: error %v", what, weight, err)
			}
			if sent := node.sentRawTx != nil; sent == tooLarge {
				t.Errorf("%s of %d weight units: sent %t", what, weight, sent)
			}
			node.sentRawTx = nil
		}
		addr := btcAddr(segwit)
		node.newAddress, node.changeAddr = addr.String(), addr.String()
		privKey, _ := btcec.PrivKeyFromBytes(randBytes(32))
		node.privKeyForAddr, _ = btcutil.NewWIF(privKey, &chaincfg.MainNetParams, true)
		pkScript, err := txscript.PayToAddrScript(addr)
		if err != nil {
			t.Fatal(err)
		}
		tFillTo(node, segwit, weight)
		baseTx := wire.NewMsgTx(2)
		baseTx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(tTxHash, 0), nil, nil))
		baseTx.AddTxOut(wire.NewTxOut(1e8, pkScript))
		_, err = wallet.sendWithReturn(baseTx.Copy(), addr, 5e8, 1e8, 10)
		check("send with change", err)
		_, err = wallet.sendWithReturn(baseTx.Copy(), addr, 1e8+10*100_001, 1e8, 10)
		check("send without change", err)

		pt := NewOutPoint(tTxHash, 0)
		wallet.cm.LockUTXOs([]*UTxO{{TxHash: tTxHash, Vout: 0, Amount: 5e8}})
		handedOver := false
		_, _, _, err = wallet.Swap(&asset.Swaps{
			Inputs:     asset.Coins{NewOutput(tTxHash, 0, 5e8)},
			Contracts:  []*asset.Contract{{Address: addr.String(), Value: 1e8, SecretHash: randBytes(32), LockTime: uint64(time.Now().Unix())}},
			LockChange: true,
			FeeRate:    10,
			BeforeSend: func([]byte, []asset.Receipt, asset.Coin, uint64) error {
				handedOver = true
				return nil
			},
		})
		check("swap", err)
		if handedOver == tooLarge {
			t.Errorf("swap of %d weight units: handed over to be recorded %t", weight, handedOver)
		}
		if locked := wallet.cm.LockedOutput(pt) != nil; tooLarge && !locked { // the order's, until it ends
			t.Error("the coins of a swap that was not sent are free")
		}
	}
}
