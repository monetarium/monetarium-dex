//go:build !spvlive && !harness

package btc

import (
	"testing"
	"time"

	"decred.org/dcrdex/dex"
	"github.com/btcsuite/btcd/wire"
)

// TestSPVScanOutputIndex checks that an SPV wallet's scan reads the output the
// coin ID names, not another one of the transaction with the same script.
func TestSPVScanOutputIndex(t *testing.T) {
	wallet, node, shutdown := tNewWallet(true, walletTypeSPV)
	defer shutdown()

	_, _, pkScript, contract, _, _, lockTime := makeSwapContract(true, time.Hour*12)
	tx := makeRawTx([]dex.Bytes{pkScript, pkScript, randBytes(22)}, []*wire.TxIn{dummyInput()})
	tx.TxOut[0].Value, tx.TxOut[1].Value = 1e8, 1000
	txHash := tx.TxHash()
	const blockHeight = 10
	for h := int64(1); h < blockHeight; h++ {
		node.addRawTx(h, dummyTx())
	}
	blockHash, _ := node.addRawTx(blockHeight, tx)
	node.getCFilterScripts[*blockHash] = [][]byte{pkScript}
	node.getTransactionErr = WalletTransactionNotFound

	for vout, want := range []uint64{1e8, 1000, 0, 0} { // 2 has another script, 3 does not exist
		coinID := ToCoinID(&txHash, uint32(vout))
		var val uint64
		ai, auditErr := wallet.AuditContract(coinID, contract, nil, false)
		if auditErr == nil {
			val = ai.Coin.Value()
		}
		if val != want {
			t.Errorf("output %d: audited value %d, want %d (error %v)", vout, val, want, auditErr)
		}
		confs, _, err := wallet.SwapConfirmations(tCtx, coinID, contract, lockTime.Add(-time.Hour*12))
		if found := err == nil && confs > 0; found != (want > 0) {
			t.Errorf("output %d: %d confirmations, error %v", vout, confs, err)
		}
	}
}
