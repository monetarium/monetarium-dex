//go:build !spvlive && !harness

package btc

import (
	"errors"
	"strconv"
	"testing"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex/calc"
	"github.com/btcsuite/btcd/wire"
)

// TestForcedSplitSpendsOnlyItsInputs checks the split FundOrder forces when an
// order without one fails on the bond reserves: the split pays the order and an
// output that keeps the reserves, so its inputs must cover both, and it must
// not send more than they hold. Coins of 0.2 and 0.4, reserves of 0.3 and an
// order of 0.25: no coin leaves 0.3 untouched, and the 0.4 alone cannot pay the
// order and the reserves. An order of 0.35 leaves too little for the reserves
// in both coins, so it is refused and nothing is sent. At the edge, coins that
// pay the order, the reserves output and the split's fees are funded, and one
// satoshi less is refused, also with a fee bump. The split may spend only
// coins the wallet has locked.
func TestForcedSplitSpendsOnlyItsInputs(t *testing.T) {
	runRubric(t, testForcedSplitSpendsOnlyItsInputs)
}

func testForcedSplitSpendsOnlyItsInputs(t *testing.T, segwit bool, walletType string) {
	wallet, node, shutdown := tNewWallet(segwit, walletType)
	defer shutdown()
	pkScript, addr := tP2PKH, tP2PKHAddr
	if segwit {
		pkScript, addr = tP2WPKH, tP2WPKHAddr
	}
	node.changeAddr, node.newAddress = addr, addr
	var unlockedInput bool // the split spends a coin the wallet has not locked
	node.signFunc = func(tx *wire.MsgTx) {
		for _, txIn := range tx.TxIn {
			if _, ok := wallet.cm.lockedOutputs[NewOutPoint(&txIn.PreviousOutPoint.Hash, txIn.PreviousOutPoint.Index)]; !ok {
				unlockedInput = true
			}
		}
		signFunc(tx, 0, segwit)
	}
	amounts := []float64{0.2, 0.4}
	for vout, amt := range amounts {
		node.listUnspent = append(node.listUnspent, &ListUnspentResult{
			TxID: tTxID, Vout: uint32(vout), Address: addr, Amount: amt, Confirmations: 5,
			ScriptPubKey: pkScript, Spendable: true, Solvable: true, SafePtr: boolPtr(true),
		})
	}
	const reserves = 3e7
	wallet.bondReserves.Store(reserves)

	fundBumped := func(value, feeRate uint64, bump string) (asset.Coins, error) {
		node.sentRawTx, unlockedInput = nil, false
		coins, _, _, err := wallet.FundOrder(&asset.Order{Version: version, Value: value, MaxSwapCount: 1,
			MaxFeeRate: tBTC.MaxFeeRate, FeeSuggestion: feeRate, Options: map[string]string{splitKey: "false", swapFeeBumpKey: bump}})
		if unlockedInput {
			t.Fatal("the split spends a coin the wallet has not locked")
		}
		return coins, err
	}
	fund := func(value, feeRate uint64) (asset.Coins, error) { return fundBumped(value, feeRate, "1") }
	if _, err := fund(35e6, feeSuggestion); !errors.Is(err, asset.ErrInsufficientBalance) || node.sentRawTx != nil {
		t.Fatalf("an order the coins cannot pay with the reserves: error %v, sent %v", err, node.sentRawTx != nil)
	}

	coins, err := fund(25e6, feeSuggestion)
	if err != nil {
		t.Fatalf("FundOrder error: %v", err)
	}
	tx := node.sentRawTx
	if tx == nil {
		t.Fatal("no split sent")
	}
	var in, out int64
	for _, txIn := range tx.TxIn {
		in += int64(amounts[txIn.PreviousOutPoint.Index] * 1e8)
	}
	for _, txOut := range tx.TxOut {
		out += txOut.Value
	}
	if out >= in {
		t.Fatalf("the split spends inputs of %d and sends %d", in, out)
	}
	if len(tx.TxOut) < 2 || tx.TxOut[1].Value != int64(reserves+wallet.BondsFeeBuffer(feeSuggestion)) {
		t.Fatalf("the split keeps no output of the reserves: outputs %v", tx.TxOut)
	}
	wallet.ReturnCoins(coins)

	// The edge: the second coin brings the two to exactly what the split needs,
	// also with the split paying the order's maximum rate, where a legacy split
	// has no room to spare, and with a fee bump, which raises both.
	utxos, _, _, err := wallet.cm.SpendableUTXOs(0)
	if err != nil {
		t.Fatal(err)
	}
	var inputsSize uint64
	for _, u := range utxos {
		inputsSize += uint64(u.Input.VBytes())
	}
	const value = 25e6
	for _, tt := range []struct {
		feeRate uint64
		bump    float64
	}{{feeSuggestion, 1}, {tBTC.MaxFeeRate, 1}, {tBTC.MaxFeeRate, 1.5}} {
		feeRate := tt.feeRate
		bumpedMaxRate, _ := calcBumpedRate(tBTC.MaxFeeRate, &tt.bump)
		_, baggage := wallet.splitBaggageFees(bumpedMaxRate, true)
		need := calc.RequiredOrderFunds(value, inputsSize, 1, wallet.initTxSizeBase, wallet.initTxSize, bumpedMaxRate) +
			reserves + wallet.BondsFeeBuffer(feeRate) + baggage
		for _, short := range []uint64{1, 0} {
			amounts[1] = toBTC(need - short - 2e7)
			node.listUnspent[1].Amount = amounts[1]
			coins, err := fundBumped(value, feeRate, strconv.FormatFloat(tt.bump, 'f', -1, 64))
			if short > 0 {
				if !errors.Is(err, asset.ErrInsufficientBalance) || node.sentRawTx != nil {
					t.Fatalf("rate %d, bump %v, coins %d short of the split: error %v, sent %v", feeRate, tt.bump, short, err, node.sentRawTx != nil)
				}
				continue
			}
			if err != nil || node.sentRawTx == nil {
				t.Fatalf("rate %d, bump %v, coins that pay the split: error %v, sent %v", feeRate, tt.bump, err, node.sentRawTx != nil)
			}
			wallet.ReturnCoins(coins)
		}
	}
}
