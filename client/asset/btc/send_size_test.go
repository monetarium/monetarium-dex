//go:build !spvlive && !harness

package btc

import (
	"fmt"
	"testing"

	dexbtc "decred.org/dcrdex/dex/networks/btc"
	dexltc "decred.org/dcrdex/dex/networks/ltc"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
)

// TestSendSizeByRecipient checks that a send is priced by the output it pays,
// for every type of address: all that is available goes through with bond
// reserves held and leaves them whole, one satoshi more is refused, and the fee
// shown is the fee paid.
func TestSendSizeByRecipient(t *testing.T) {
	runRubric(t, testSendSizeByRecipient)
}

func testSendSizeByRecipient(t *testing.T, segwit bool, walletType string) {
	const feeRate, balance, bond = 20, uint64(100_000_000), uint64(30_000_000)
	inputSize, changeSize := uint64(dexbtc.RedeemP2PKHInputSize), uint64(dexbtc.P2PKHOutputSize)
	if segwit {
		inputSize, changeSize = dexbtc.RedeemP2WPKHInputTotalSize, dexbtc.P2WPKHOutputSize
	}
	_, pubKey := btcec.PrivKeyFromBytes(randBytes(32))
	for _, coin := range []struct {
		name    string
		params  *chaincfg.Params
		txExtra uint64 // bytes the clone's tx format adds
	}{
		{"BTC", &chaincfg.MainNetParams, 0},
		{"LTC", dexltc.MainNetParams, 0},
		{"larger tx format", &chaincfg.MainNetParams, 19},
	} {
		hash20, hash32 := randBytes(20), randBytes(32)
		p2wpkh, _ := btcutil.NewAddressWitnessPubKeyHash(hash20, coin.params)
		p2sh, _ := btcutil.NewAddressScriptHashFromHash(hash20, coin.params)
		p2pkh, _ := btcutil.NewAddressPubKeyHash(hash20, coin.params)
		p2wsh, _ := btcutil.NewAddressWitnessScriptHash(hash32, coin.params)
		p2tr, _ := btcutil.NewAddressTaproot(hash32, coin.params)
		p2pk, _ := btcutil.NewAddressPubKey(pubKey.SerializeUncompressed(), coin.params)
		for _, to := range []struct {
			name string
			addr btcutil.Address
			size uint64
		}{
			{"P2WPKH", p2wpkh, dexbtc.P2WPKHOutputSize},
			{"P2SH", p2sh, dexbtc.P2SHOutputSize},
			{"P2PKH", p2pkh, dexbtc.P2PKHOutputSize},
			{"P2WSH", p2wsh, dexbtc.P2WSHOutputSize},
			{"P2TR", p2tr, dexbtc.P2WSHOutputSize}, // the same size
			{"P2PK", p2pk, dexbtc.TxOutOverhead + 1 + 65 + 1},
		} {
			fee := (dexbtc.MinimumTxOverhead + coin.txExtra + to.size + changeSize + inputSize) * feeRate
			for _, tt := range []struct {
				name     string
				reserves uint64
				val      uint64
				subtract bool
				change   uint64
				fee      uint64 // 0: refused
			}{
				{"max with reserves", bond, balance - bond, true, bond, fee},
				{"one more than max with reserves", bond, balance - bond + 1, true, 0, 0},
				{"max without reserves", 0, balance, true, 0, fee},
				{"withdraw with change", 0, balance / 2, true, balance / 2, fee},
				{"withdraw leaving dust", 0, balance - 100, true, 0, fee + 100},
				{"max send with reserves", bond, balance - bond - fee, false, bond, fee},
				{"send with change", 0, balance / 2, false, balance/2 - fee, fee},
				{"send without change", 0, balance - fee, false, 0, fee},
				{"one more than a send without change", 0, balance - fee + 1, false, 0, 0},
			} {
				name := fmt.Sprintf("%s, %s to %s", coin.name, tt.name, to.name)
				w := newTReservesWallet(t, segwit, walletType, tt.reserves)
				w.chainParams = coin.params
				w.calcTxSize = func(tx *wire.MsgTx) uint64 { return dexbtc.MsgTxVBytes(tx) + coin.txExtra }
				w.setOutputs(balance)

				send := w.Send
				if tt.subtract {
					send = w.Withdraw
				}
				est, _, estErr := w.EstimateSendTxFee(to.addr.String(), tt.val, feeRate, tt.subtract, false)
				sent, err := send(to.addr.String(), tt.val, feeRate)
				if tt.fee == 0 {
					if estErr == nil || err == nil || w.node.sentRawTx != nil {
						t.Fatalf("%s: estimate error %v, send error %v, broadcast %v", name, estErr, err, w.node.sentRawTx != nil)
					}
					continue
				}
				if estErr != nil || err != nil {
					t.Fatalf("%s: estimate error %v, send error %v", name, estErr, err)
				}
				var change uint64
				for _, out := range w.node.sentRawTx.TxOut[1:] {
					change += uint64(out.Value)
				}
				paid := balance - sent.Value() - change
				if est != paid || paid != tt.fee {
					t.Fatalf("%s: fee shown %d, paid %d, want %d", name, est, paid, tt.fee)
				}
				if change != tt.change {
					t.Fatalf("%s: change %d, want %d", name, change, tt.change)
				}
			}
		}
	}
}
