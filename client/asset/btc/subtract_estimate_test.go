//go:build !spvlive && !harness

package btc

import (
	"testing"

	"decred.org/dcrdex/dex"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// TestSubtractEstimateMatchesWithdraw checks that with the fee taken from the
// amount, the estimate shows the fee Withdraw takes off it: with a change output
// or without one, to an output of the wallet's kind or another, and with any
// dust left over added.
func TestSubtractEstimateMatchesWithdraw(t *testing.T) {
	runRubric(t, testSubtractEstimateMatchesWithdraw)
}

func testSubtractEstimateMatchesWithdraw(t *testing.T, segwit bool, walletType string) {
	wallet, node, shutdown := tNewWallet(segwit, walletType)
	defer shutdown()
	const feeRate = 20
	const balance uint64 = 1e8

	node.signFunc = func(tx *wire.MsgTx) {
		signFunc(tx, 0, wallet.segwit)
	}
	addr := btcAddr(segwit)
	node.setTxFee = true
	node.changeAddr = btcAddr(segwit).String()
	pkScript, _ := txscript.PayToAddrScript(addr)
	inputSize, outSize := uint64(dexbtc.RedeemP2PKHInputSize), uint64(dexbtc.P2PKHOutputSize)
	if segwit {
		inputSize, outSize = dexbtc.RedeemP2WPKHInputTotalSize, dexbtc.P2WPKHOutputSize
	}

	for _, tt := range []struct {
		name     string
		val      uint64
		legacy   bool // a P2PKH destination whatever the wallet
		change   bool
		leftover uint64 // dust that goes to the fee
	}{
		{name: "whole balance", val: balance},
		{name: "whole balance to P2PKH", val: balance, legacy: true},
		{name: "half, with change", val: balance / 2, change: true},
		{name: "dust left over", val: balance - 100, leftover: 100},
	} {
		tx := makeRawTx([]dex.Bytes{randBytes(5), pkScript}, []*wire.TxIn{dummyInput()})
		txHash := tx.TxHash()
		node.listUnspent = []*ListUnspentResult{{
			TxID:          txHash.String(),
			Address:       addr.String(),
			Amount:        toBTC(balance),
			Confirmations: 1,
			ScriptPubKey:  pkScript,
			SafePtr:       boolPtr(true),
			Spendable:     true,
		}}
		to, destSize := btcAddr(segwit && !tt.legacy).String(), outSize
		if tt.legacy {
			destSize = dexbtc.P2PKHOutputSize
		}
		// The fee an RPC wallet's node gives, for the outputs it funds.
		size := dexbtc.MinimumTxOverhead + destSize + inputSize
		if tt.change {
			size += outSize
		}
		node.txFee = size*feeRate + tt.leftover
		node.fundedChange = tt.change

		fee, _, err := wallet.EstimateSendTxFee(to, tt.val, feeRate, true, false)
		if err != nil {
			t.Fatalf("%s: estimate error: %v", tt.name, err)
		}
		coin, err := wallet.Withdraw(to, tt.val, feeRate)
		if err != nil {
			t.Fatalf("%s: withdraw error: %v", tt.name, err)
		}
		if taken := tt.val - coin.Value(); fee != taken+tt.leftover {
			t.Fatalf("%s: the estimate shows a fee of %d, Withdraw takes %d off the amount, with %d left over",
				tt.name, fee, taken, tt.leftover)
		}
	}
}

// TestSubtractEstimateRefusesWhatWithdrawRefuses checks the case where the fee
// Withdraw takes off is more than one change output above the transaction's: a
// legacy wallet's whole balance to a P2WPKH output, smaller than its change
// output. An amount Withdraw leaves nothing of must be refused as dust.
func TestSubtractEstimateRefusesWhatWithdrawRefuses(t *testing.T) {
	wallet, node, shutdown := tNewWallet(false, walletTypeRPC)
	defer shutdown()
	const feeRate = 1000 // the 3 bytes Withdraw charges above one change output are not dust

	addr := btcAddr(false)
	pkScript, _ := txscript.PayToAddrScript(addr)
	inputSize := uint64(dexbtc.RedeemP2PKHInputSize)
	withdrawFee := (dexbtc.MinimumTxOverhead + 2*dexbtc.P2PKHOutputSize + inputSize) * feeRate
	tx := makeRawTx([]dex.Bytes{randBytes(5), pkScript}, []*wire.TxIn{dummyInput()})
	txHash := tx.TxHash()
	node.listUnspent = []*ListUnspentResult{{
		TxID:          txHash.String(),
		Address:       addr.String(),
		Amount:        toBTC(withdrawFee),
		Confirmations: 1,
		ScriptPubKey:  pkScript,
		SafePtr:       boolPtr(true),
		Spendable:     true,
	}}
	node.txFee = (dexbtc.MinimumTxOverhead + dexbtc.P2WPKHOutputSize + inputSize) * feeRate

	to := btcAddr(true).String()
	if _, err := wallet.Withdraw(to, withdrawFee, feeRate); err == nil {
		t.Fatal("Withdraw sent an amount equal to its fee")
	}
	fee, _, err := wallet.EstimateSendTxFee(to, withdrawFee, feeRate, true, false)
	if err == nil || err.Error() != "output value is dust" {
		t.Fatalf("estimate: fee %d, error %v, expected the dust error", fee, err)
	}
}

// TestSubtractEstimateWithoutChangeReport checks that a whole balance is
// estimated as before when the wallet does not say whether the send keeps
// change: a node whose fundrawtransaction leaves changepos out, and a wallet
// whose estimator has only EstimateSendTxFee.
func TestSubtractEstimateWithoutChangeReport(t *testing.T) {
	runRubric(t, testSubtractEstimateWithoutChangeReport)
}

func testSubtractEstimateWithoutChangeReport(t *testing.T, segwit bool, walletType string) {
	const feeRate = 20
	const balance uint64 = 1e8
	addr := btcAddr(segwit)
	pkScript, _ := txscript.PayToAddrScript(addr)
	inputSize, outSize := uint64(dexbtc.RedeemP2PKHInputSize), uint64(dexbtc.P2PKHOutputSize)
	if segwit {
		inputSize, outSize = dexbtc.RedeemP2WPKHInputTotalSize, dexbtc.P2WPKHOutputSize
	}
	txFee := (dexbtc.MinimumTxOverhead + outSize + inputSize) * feeRate

	for _, tt := range []struct {
		name         string
		rpcOnly      bool
		noChangePos  bool
		hideEstimate bool
	}{
		{name: "no changepos", rpcOnly: true, noChangePos: true},
		{name: "estimator without change", hideEstimate: true},
	} {
		if tt.rpcOnly && walletType != walletTypeRPC {
			continue
		}
		wallet, node, shutdown := tNewWallet(segwit, walletType)
		tx := makeRawTx([]dex.Bytes{randBytes(5), pkScript}, []*wire.TxIn{dummyInput()})
		txHash := tx.TxHash()
		node.listUnspent = []*ListUnspentResult{{
			TxID:          txHash.String(),
			Address:       addr.String(),
			Amount:        toBTC(balance),
			Confirmations: 1,
			ScriptPubKey:  pkScript,
			SafePtr:       boolPtr(true),
			Spendable:     true,
		}}
		node.txFee = txFee
		node.omitChangePos = tt.noChangePos
		if tt.hideEstimate {
			wallet.txFeeEstimator = struct{ TxFeeEstimator }{wallet.txFeeEstimator}
		}
		fee, _, err := wallet.EstimateSendTxFee(addr.String(), balance, feeRate, true, false)
		shutdown()
		if err != nil {
			t.Fatalf("%s: estimate error: %v", tt.name, err)
		}
		if fee != txFee {
			t.Fatalf("%s: the estimate shows a fee of %d, expected the transaction's %d", tt.name, fee, txFee)
		}
	}
}
