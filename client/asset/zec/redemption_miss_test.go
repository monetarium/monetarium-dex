package zec

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex/encode"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	dexzec "decred.org/dcrdex/dex/networks/zec"
	"github.com/btcsuite/btcd/wire"
)

// TestRedemptionSearchMissedBlock checks that a search for a redemption ends
// with an error if the redemption's block could not be read.
func TestRedemptionSearchMissedBlock(t *testing.T) {
	w, cl, shutdown := tNewWallet()
	shutdown() // the block watcher reads the responses queued below

	secret, _, pkScript, contract, _, _, _ := makeSwapContract(12 * time.Hour)
	newTx := func(in *wire.TxIn) *dexzec.Tx {
		return dexzec.NewTxFromMsgTx(&wire.MsgTx{
			Version: 5,
			TxIn:    []*wire.TxIn{in},
			TxOut:   []*wire.TxOut{wire.NewTxOut(1e8, pkScript)},
		}, dexzec.MaxExpiryHeight)
	}
	contractTx := newTx(dummyInput())
	contractHash := contractTx.TxHash()
	txB, err := contractTx.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	height := cl.getBestBlockHeight() + 1
	contractBlockHash, _ := cl.addRawTx(height, contractTx)
	cl.getTransactionMap = map[string]*btc.GetTransactionResult{"any": {BlockHash: contractBlockHash.String(), Bytes: txB}}
	redeemScript, err := dexbtc.RedeemP2SHContract(contract, encode.RandomBytes(73), encode.RandomBytes(33), secret)
	if err != nil {
		t.Fatal(err)
	}
	redeemTx := newTx(wire.NewTxIn(wire.NewOutPoint(&contractHash, 0), redeemScript, nil))
	cl.addRawTx(height+1, redeemTx)

	find := func() ([]byte, error) {
		ctx, cancel := context.WithTimeout(tCtx, 3*time.Second)
		defer cancel()
		_, secret, err := w.FindRedemption(ctx, btc.ToCoinID(&contractHash, 0), contract)
		if ctx.Err() != nil {
			t.Fatal("the search goes on without the block")
		}
		return secret, err
	}

	// The contract's block is read twice, then the redemption's fails.
	cl.queueResponse("getblock", blockHex(t, contractTx))
	cl.queueResponse("getblock", blockHex(t, contractTx))
	cl.queueResponse("getblock", tErr)
	cl.queueResponse("getrawmempool", []string{})
	if _, err := find(); !errors.Is(err, tErr) {
		t.Errorf("redemption's block not read: error %v", err)
	}
	cl.queueResponse("getblock", blockHex(t, contractTx))
	cl.queueResponse("getblock", blockHex(t, contractTx))
	cl.queueResponse("getblock", blockHex(t, redeemTx))
	if found, err := find(); err != nil || !bytes.Equal(found, secret) {
		t.Errorf("new search: secret %x, error %v", found, err)
	}
}

// blockHex is a block with a header of zeros and a 36-byte solution.
func blockHex(t *testing.T, tx *dexzec.Tx) string {
	t.Helper()
	txB, err := tx.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	b := append(make([]byte, 140), 36)
	b = append(append(b, make([]byte, 36)...), 1)
	return hex.EncodeToString(append(b, txB...))
}
