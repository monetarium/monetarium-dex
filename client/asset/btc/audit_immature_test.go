//go:build !spvlive && !harness

package btc

import (
	"math"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
	"github.com/btcsuite/btcd/wire"
)

// TestAuditImmature checks that the audit marks a contract in a coinbase, whose
// output the network does not let be spent at once. Without the transaction's
// data the wallet cannot tell, and marks it too.
func TestAuditImmature(t *testing.T) {
	runRubric(t, testAuditImmature)
}

func testAuditImmature(t *testing.T, segwit bool, walletType string) {
	wallet, node, shutdown := tNewWallet(segwit, walletType)
	defer shutdown()
	_, _, pkScript, contract, _, _, _ := makeSwapContract(segwit, time.Hour*12)

	audit := func(name string, prevOut wire.OutPoint, noData, immature bool) {
		t.Helper()
		tx := makeRawTx([]dex.Bytes{pkScript}, []*wire.TxIn{wire.NewTxIn(&prevOut, []byte{1, 2}, nil)})
		tx.TxOut[0].Value = 1e8
		txHash := tx.TxHash()
		txData, err := serializeMsgTx(tx)
		if err != nil {
			t.Fatal(err)
		}
		if noData {
			txData = nil
			node.txOutRes = newTxOutResult(pkScript, 1e8, 1) // rpc
			blockHash, _ := node.addRawTx(1, tx)             // spv, with the next two
			node.getCFilterScripts[*blockHash] = [][]byte{pkScript}
			node.getTransactionErr = WalletTransactionNotFound
		}
		ai, err := wallet.AuditContract(ToCoinID(&txHash, 0), contract, txData, false)
		if err != nil {
			t.Fatalf("%s: audit error: %v", name, err)
		}
		if ai.MaybeImmature != immature {
			t.Fatalf("%s: immature %t, want %t", name, ai.MaybeImmature, immature)
		}
	}
	coin := dummyInput().PreviousOutPoint
	audit("swap", coin, false, false)
	audit("coinbase", wire.OutPoint{Index: math.MaxUint32}, false, true)
	audit("no data", coin, true, true)
}
