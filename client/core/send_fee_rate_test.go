//go:build !harness && !botlive

package core

import (
	"testing"

	"decred.org/dcrdex/dex/encode"
)

// TestSendAtEstimatedFeeRate checks that a send given the rate its estimate
// returned pays that rate, though the fee source has moved since.
func TestSendAtEstimatedFeeRate(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	tCore := rig.core
	wallet, tWallet := newTWallet(tUTXOAssetA.ID)
	tCore.wallets[tUTXOAssetA.ID] = wallet
	tWallet.sendCoin = &tCoin{id: encode.RandomBytes(36)}
	feeRater := &TFeeRater{TXCWallet: tWallet}
	wallet.Wallet = feeRater

	for i, subtract := range []bool{false, true} {
		estRate := uint64(20 + i) // a rate of its own per pass, so none is left from the last
		feeRater.feeRate = estRate
		_, rate, valid, err := tCore.EstimateSendTxFeeAndRate("addr", tUTXOAssetA.ID, 1e8, subtract, false)
		if err != nil || !valid {
			t.Fatalf("subtract %v: estimate error %v, valid address %v", subtract, err, valid)
		}
		if rate != estRate || tWallet.estFeeRate != estRate {
			t.Fatalf("subtract %v: the estimate used rate %d and returned %d, want %d", subtract, tWallet.estFeeRate, rate, estRate)
		}
		if _, valid, err := tCore.EstimateSendTxFee("addr", tUTXOAssetA.ID, 1e8, subtract, false); err != nil || !valid {
			t.Fatalf("subtract %v: EstimateSendTxFee error %v, valid address %v", subtract, err, valid)
		}
		feeRater.feeRate = 90 // the source moves before the send
		tWallet.sendCoin.val = 0
		if _, err := tCore.SendAtFeeRate(tPW, tUTXOAssetA.ID, 1e8, "addr", subtract, rate); err != nil {
			t.Fatalf("subtract %v: send error: %v", subtract, err)
		}
		if tWallet.sendFeeSuggestion != estRate {
			t.Fatalf("subtract %v: the send paid rate %d, want the estimate's %d", subtract, tWallet.sendFeeSuggestion, estRate)
		}
		if sent := tWallet.sendCoin.val != 0; sent == subtract { // Withdraw leaves it
			t.Fatalf("subtract %v: the fee is not paid as asked", subtract)
		}
	}
}

// TestSendRateAfterConnect checks that Send reads the fee rate after it has
// connected the wallet: feeSuggestionAny skips a disconnected wallet's rate, so
// a read before connecting would miss it.
func TestSendRateAfterConnect(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	tCore := rig.core
	wallet, tWallet := newTWallet(tUTXOAssetA.ID)
	tCore.wallets[tUTXOAssetA.ID] = wallet
	tWallet.sendCoin = &tCoin{id: encode.RandomBytes(36)}
	wallet.Wallet = &TFeeRater{TXCWallet: tWallet, feeRate: 33}
	wallet.hookedUp = false

	if _, err := tCore.Send(tPW, tUTXOAssetA.ID, 1e8, "addr", false); err != nil {
		t.Fatalf("send error: %v", err)
	}
	if tWallet.sendFeeSuggestion != 33 {
		t.Fatalf("the send paid rate %d, want the wallet's 33", tWallet.sendFeeSuggestion)
	}
}
