package zec

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex/encode"
	dexzec "decred.org/dcrdex/dex/networks/zec"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
)

// TestRefundFee checks that a refund pays the ZIP-317 fee for its size,
// whatever fee rate is provided, and that a contract below the fee is not sent.
func TestRefundFee(t *testing.T) {
	w, cl, shutdown := tNewWallet()
	shutdown() // the block watcher reads the responses replaced below

	_, _, pkScript, contract, _, _, _ := makeSwapContract(-time.Hour)
	privKey, _ := btcec.PrivKeyFromBytes(encode.RandomBytes(32))
	wif, err := btcutil.NewWIF(privKey, &chaincfg.MainNetParams, true)
	if err != nil {
		t.Fatal(err)
	}
	refund := func(val, rate uint64) (sent *dexzec.Tx, err error) {
		cl.responses = map[string][]any{}
		cl.queueResponse("gettxout", &btcjson.GetTxOutResult{
			Value:        float64(val) / 1e8,
			ScriptPubKey: btcjson.ScriptPubKeyResult{Hex: hex.EncodeToString(pkScript)},
		})
		cl.queueResponse(methodZGetAddressForAccount, &zGetAddressForAccountResult{Address: tUnifiedAddr})
		cl.queueResponse(methodZListUnifiedReceivers, &unifiedReceivers{Transparent: tAddr})
		cl.queueResponse("dumpprivkey", wif.String())
		cl.queueResponse("sendrawtransaction", func(args []json.RawMessage) (json.RawMessage, error) {
			var txHex string
			if err := json.Unmarshal(args[0], &txHex); err != nil {
				return nil, err
			}
			b, err := hex.DecodeString(txHex)
			if err != nil {
				return nil, err
			}
			if sent, err = dexzec.DeserializeTx(b); err != nil {
				return nil, err
			}
			return json.Marshal(sent.TxHash().String())
		})
		_, err = w.Refund(btc.ToCoinID(&chainhash.Hash{1}, 0), contract, rate)
		return sent, err
	}

	const val = 1e6
	for _, rate := range []uint64{0, 1, 5000, val / 2, math.MaxUint64} {
		tx, err := refund(val, rate)
		if err != nil {
			t.Fatalf("rate %d: %v", rate, err)
		}
		if fee := val - uint64(tx.TxOut[0].Value); fee != tx.RequiredTxFeesZIP317() {
			t.Errorf("rate %d: refund pays %d, want %d", rate, fee, tx.RequiredTxFeesZIP317())
		}
	}
	if tx, err := refund(9_999, 0); err == nil {
		t.Errorf("contract below the fee refunded with output %d", tx.TxOut[0].Value)
	}
}
