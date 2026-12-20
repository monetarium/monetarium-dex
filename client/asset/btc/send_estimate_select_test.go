//go:build !spvlive && !harness

package btc

import (
	"errors"
	"fmt"
	"sort"
	"testing"

	"decred.org/dcrdex/client/asset"

	"decred.org/dcrdex/dex"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// TestSendEstimatePicksSendInputs checks that the send estimate prices the
// inputs the send spends, which keeps coins back for the bond reserves first.
// Coins of 1.0, 0.25 and 0.25 with reserves of 0.9: a send of 0.4 spends both
// 0.25 coins, not the 1.0 one. With only the 1.0 coin the send is refused, and
// so must the estimate be. The wallet's own estimator is not asked.
func TestSendEstimatePicksSendInputs(t *testing.T) {
	runRubric(t, testSendEstimatePicksSendInputs)
}

func testSendEstimatePicksSendInputs(t *testing.T, segwit bool, walletType string) {
	const feeRate = 20
	const reserves = 9e7
	const val = 4e7
	addr := btcAddr(segwit)
	pkScript, _ := txscript.PayToAddrScript(addr)
	to := btcAddr(segwit).String()

	for _, tt := range []struct {
		name     string
		coins    []uint64
		subtract bool
		failEst  bool   // the wallet's own estimator fails if asked
		addSize  uint64 // a clone's size calculator adds this at its version, as ZCL's does
	}{
		{name: "send", coins: []uint64{1e8, 25e6, 25e6}},
		{name: "send, the wallet's own estimator failing", coins: []uint64{1e8, 25e6, 25e6}, failEst: true},
		{name: "send, a clone's tx size", coins: []uint64{1e8, 25e6, 25e6}, addSize: 19},
		{name: "withdraw", coins: []uint64{1e8, 25e6, 25e6}, subtract: true},
		{name: "send, only the reserves coin", coins: []uint64{1e8}},
		{name: "withdraw, only the reserves coin", coins: []uint64{1e8}, subtract: true},
	} {
		wallet, node, shutdown := tNewWallet(segwit, walletType)
		node.signFunc = func(tx *wire.MsgTx) { signFunc(tx, 0, wallet.segwit) }
		node.changeAddr = btcAddr(segwit).String()
		wallet.bondReserves.Store(reserves)
		tx := makeRawTx([]dex.Bytes{randBytes(5), pkScript}, []*wire.TxIn{dummyInput()})
		txHash := tx.TxHash()
		values := make(map[wire.OutPoint]uint64)
		node.listUnspent = nil
		for i, v := range tt.coins {
			node.listUnspent = append(node.listUnspent, &ListUnspentResult{
				TxID:          txHash.String(),
				Vout:          uint32(i),
				Address:       addr.String(),
				Amount:        toBTC(v),
				Confirmations: 1,
				ScriptPubKey:  pkScript,
				SafePtr:       boolPtr(true),
				Spendable:     true,
			})
			values[wire.OutPoint{Hash: txHash, Index: uint32(i)}] = v
		}
		if tt.addSize > 0 {
			const cloneVersion = 4
			wallet.txVersion = func() int32 { return cloneVersion }
			wallet.calcTxSize = func(tx *wire.MsgTx) uint64 {
				if tx.Version != cloneVersion {
					return dexbtc.MsgTxVBytes(tx)
				}
				return dexbtc.MsgTxVBytes(tx) + tt.addSize
			}
		}
		if tt.failEst { // a custom wallet's, or the node's, is not asked
			wallet.txFeeEstimator = tFailingEstimator{}
		}

		fee, _, estErr := wallet.EstimateSendTxFee(to, val, feeRate, tt.subtract, false)
		node.sentRawTx = nil
		var sendErr error
		if tt.subtract {
			_, sendErr = wallet.Withdraw(to, val, feeRate)
		} else {
			_, sendErr = wallet.Send(to, val, feeRate)
		}
		shutdown()
		refused := len(tt.coins) == 1
		if refused != errors.Is(estErr, asset.ErrInsufficientBalance) || refused != errors.Is(sendErr, asset.ErrInsufficientBalance) {
			t.Fatalf("%s: estimate error %v, send error %v", tt.name, estErr, sendErr)
		}
		if sendErr != nil {
			continue
		}
		sent := node.sentRawTx
		var in, out uint64
		for _, txIn := range sent.TxIn {
			in += values[txIn.PreviousOutPoint]
		}
		for _, txOut := range sent.TxOut {
			out += uint64(txOut.Value)
		}
		paid, slack := in-out, uint64(0)
		if tt.subtract {
			paid = val - uint64(sent.TxOut[0].Value) // the fee Withdraw takes off
		} else {
			// Send pays its signed size; the estimate rounds each input's
			// worst-case witness up on its own.
			slack = feeRate * uint64(len(sent.TxIn))
		}
		if len(sent.TxIn) != 2 || fee < paid || fee > paid+slack {
			t.Fatalf("%s: the send spends %d inputs and its fee is %d, the estimate shows %d", tt.name, len(sent.TxIn), paid, fee)
		}
	}
}

type tFailingEstimator struct{}

func (tFailingEstimator) EstimateSendTxFee(*wire.MsgTx, uint64, bool) (uint64, error) {
	return 0, tErr
}

// TestSubtractEstimateAtChangeDustRule checks the estimate at the line where
// Withdraw keeps change or gives it up as fee: change one satoshi below the
// change output's dust rule at the fee rate and at it, to an output of the
// wallet's kind, a larger P2TR one and one of the other kind (P2PKH or P2WPKH). The estimate must
// show what Withdraw takes off the amount, plus all the rest when no change
// comes out.
func TestSubtractEstimateAtChangeDustRule(t *testing.T) {
	runRubric(t, testSubtractEstimateAtChangeDustRule)
}

func testSubtractEstimateAtChangeDustRule(t *testing.T, segwit bool, walletType string) {
	const feeRate = 20 // above every clone's dust rate, which the rule takes the larger of
	const balance uint64 = 1e8
	addr := btcAddr(segwit)
	pkScript, _ := txscript.PayToAddrScript(addr)
	changeScript := pkScript // the change address is of the wallet's kind
	trAddr, _ := btcutil.NewAddressTaproot(randBytes(32), &chaincfg.MainNetParams)
	for _, dest := range []btcutil.Address{btcAddr(segwit), trAddr, btcAddr(!segwit)} {
		destScript, _ := txscript.PayToAddrScript(dest)
		for _, below := range []bool{true, false} {
			wallet, node, shutdown := tNewWallet(segwit, walletType)
			node.signFunc = func(tx *wire.MsgTx) { signFunc(tx, 0, wallet.segwit) }
			node.changeAddr = addr.String()
			// The smallest change the rule keeps, and how Withdraw's fee, which
			// prices the destination as a change output, moves the change.
			edge := int64(sort.Search(1e7, func(v int) bool {
				return !wallet.IsDust(wire.NewTxOut(int64(v), changeScript), max(feeRate, wallet.dustRate))
			}))
			offset := int64(wire.NewTxOut(0, changeScript).SerializeSize()-wire.NewTxOut(0, destScript).SerializeSize()) * feeRate
			change := edge
			if below {
				change--
			}
			val := balance - uint64(change-offset)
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
			fee, _, estErr := wallet.EstimateSendTxFee(dest.String(), val, feeRate, true, false)
			_, sendErr := wallet.Withdraw(dest.String(), val, feeRate)
			shutdown()
			name := fmt.Sprintf("to %s, change %d (the rule keeps %d)", dest, change, edge)
			if estErr != nil || sendErr != nil {
				t.Fatalf("%s: estimate error %v, withdraw error %v", name, estErr, sendErr)
			}
			sent := node.sentRawTx
			kept := len(sent.TxOut) == 2
			if kept == below {
				t.Fatalf("%s: change kept %v", name, kept)
			}
			var out uint64
			for _, txOut := range sent.TxOut {
				out += uint64(txOut.Value)
			}
			// Without change, all the rest goes to the fee. With it, the fee is
			// what comes off the amount; a larger destination's network fee
			// comes out of the change.
			taken, givenUp := val-uint64(sent.TxOut[0].Value), uint64(0)
			if !kept {
				givenUp = balance - out - taken
			}
			if fee != taken+givenUp {
				t.Fatalf("%s: the estimate shows %d, Withdraw takes %d off and gives up %d", name, fee, taken, givenUp)
			}
		}
	}
}
