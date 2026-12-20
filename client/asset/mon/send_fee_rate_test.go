//go:build !harness && !vspd

package mon

import (
	"encoding/hex"
	"testing"

	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/wire"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestSendPaysEstimatedFee checks that a send at the fee rate its estimate used
// pays the fee the estimate showed, at that rate: with the fee taken from the
// amount or not, with a change output and without one, and at a rate the wallet
// replaces with its fallback. One input, no bond reserve, no dust left over.
func TestSendPaysEstimatedFee(t *testing.T) {
	wallet, node, shutdown := tNewWallet()
	defer shutdown()
	node.changeAddr = tPKHAddr
	// The estimate prices each input at the largest P2PKH signature script; a
	// real signature is a byte or two shorter, so the send pays a little less.
	node.signFunc = func(msgTx *wire.MsgTx) (*wire.MsgTx, bool, error) {
		return signFunc(msgTx, dexmon.P2PKHSigScriptSize)
	}
	fallback := wallet.config().fallbackFeeRate
	addr := tPKHAddr.String()
	const balance uint64 = 1e8

	for _, tt := range []struct {
		name     string
		val      uint64
		feeRate  uint64
		paidRate uint64
		subtract bool
		change   bool
	}{
		{name: "whole balance, fee from the amount", val: balance, feeRate: 37, paidRate: 37, subtract: true},
		{name: "half, fee from the amount", val: balance / 2, feeRate: 37, paidRate: 37, subtract: true, change: true},
		{name: "half, fee on top", val: balance / 2, feeRate: 37, paidRate: 37, change: true},
		{name: "rate below the limit", val: balance / 2, feeRate: defaultFeeRateLimit - 1, paidRate: defaultFeeRateLimit - 1, change: true},
		{name: "rate at the limit", val: balance / 2, feeRate: defaultFeeRateLimit, paidRate: fallback, change: true},
		{name: "rate above the limit", val: balance / 2, feeRate: defaultFeeRateLimit + 1, paidRate: fallback, change: true},
		{name: "no rate", val: balance, feeRate: 0, paidRate: fallback, subtract: true},
	} {
		node.unspent = []walletjson.ListUnspentResult{{
			TxID:          tTxID,
			Address:       addr,
			Account:       tAcctName,
			Amount:        toCoinStr(float64(balance) / 1e8),
			Confirmations: 5,
			ScriptPubKey:  hex.EncodeToString(tP2PKHScript),
			Spendable:     true,
		}}
		node.sentRawTx = nil

		fee, valid, err := wallet.EstimateSendTxFee(addr, tt.val, tt.feeRate, tt.subtract, false)
		if err != nil || !valid {
			t.Fatalf("%s: estimate: valid %v, error %v", tt.name, valid, err)
		}
		var sent uint64
		if tt.subtract {
			coin, err := wallet.Withdraw(addr, tt.val, tt.feeRate)
			if err != nil {
				t.Fatalf("%s: withdraw error: %v", tt.name, err)
			}
			sent = coin.Value()
		} else {
			coin, err := wallet.Send(addr, tt.val, tt.feeRate)
			if err != nil {
				t.Fatalf("%s: send error: %v", tt.name, err)
			}
			sent = coin.Value()
		}
		tx := node.sentRawTx
		if tx == nil {
			t.Fatalf("%s: nothing sent", tt.name)
		}
		if got := len(tx.TxOut) > 1; got != tt.change {
			t.Fatalf("%s: change output %v, expected %v", tt.name, got, tt.change)
		}
		var out uint64
		for _, txOut := range tx.TxOut {
			out += uint64(txOut.Value)
		}
		paid := balance - out
		if paid != fee {
			t.Fatalf("%s: the estimate shows a fee of %d, the send pays %d", tt.name, fee, paid)
		}
		if want := uint64(tx.SerializeSize()) * tt.paidRate; paid != want {
			t.Fatalf("%s: the send pays %d, %d at the rate", tt.name, paid, want)
		}
		if tt.subtract {
			if taken := tt.val - sent; taken != fee {
				t.Fatalf("%s: the estimate shows a fee of %d, Withdraw takes %d off the amount", tt.name, fee, taken)
			}
		} else if sent != tt.val {
			t.Fatalf("%s: sent %d, expected %d", tt.name, sent, tt.val)
		}
	}
}
