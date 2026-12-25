//go:build !spvlive && !harness

package btc

import (
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	"github.com/btcsuite/btcd/wire"
)

// TestAuditContractTxHash checks that the audited value comes from the
// transaction the coin ID names: data for another transaction, here the same
// contract with a larger output, is refused.
func TestAuditContractTxHash(t *testing.T) {
	runRubric(t, testAuditContractTxHash)
}

func testAuditContractTxHash(t *testing.T, segwit bool, walletType string) {
	wallet, _, shutdown := tNewWallet(segwit, walletType)
	defer shutdown()

	const realVal, claimedVal = 1000, 1e8
	_, _, pkScript, contract, _, _, _ := makeSwapContract(segwit, time.Hour*12)
	in := dummyInput()
	in.Witness = wire.TxWitness{randBytes(72), randBytes(33)}
	tx := makeRawTx([]dex.Bytes{pkScript}, []*wire.TxIn{in})
	tx.TxOut[0].Value = realVal
	txHash := tx.TxHash()
	coinID := ToCoinID(&txHash, 0)

	audit := func(tx *wire.MsgTx) (uint64, error) {
		txData, err := serializeMsgTx(tx)
		if err != nil {
			t.Fatal(err)
		}
		ai, err := wallet.AuditContract(coinID, contract, txData, false)
		if err != nil {
			return 0, err
		}
		return ai.Coin.Value(), nil
	}

	// The coin ID is the txid, so data without the witness still matches it.
	stripped := tx.Copy()
	stripped.TxIn[0].Witness = nil
	for name, honest := range map[string]*wire.MsgTx{"full": tx, "witness-stripped": stripped} {
		if v, err := audit(honest); err != nil || v != realVal {
			t.Fatalf("%s data: value %d, error %v", name, v, err)
		}
	}

	forged := tx.Copy()
	forged.TxOut[0].Value = claimedVal
	if v, err := audit(forged); !errors.Is(err, asset.ErrInvalidTxData) {
		t.Fatalf("the coin holds %d, data for another transaction: value %d, error %v", realVal, v, err)
	}
}
