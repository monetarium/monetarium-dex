//go:build !spvlive && !harness

package btc

import (
	"errors"
	"testing"

	"decred.org/dcrdex/client/asset"
	"github.com/btcsuite/btcd/wire"
)

// TestBalanceBelowReserves checks that nothing is funded from a balance that is
// below the bond reserves, and that the same funding works at a balance that
// covers both. A coin that an order has locked is not part of the balance, also
// if the node lists it again.
func TestBalanceBelowReserves(t *testing.T) {
	runRubric(t, testBalanceBelowReserves)
}

func testBalanceBelowReserves(t *testing.T, segwit bool, walletType string) {
	wallet, node, shutdown := tNewWallet(segwit, walletType)
	defer shutdown()
	pkScript, addr := tP2PKH, tP2PKHAddr
	if segwit {
		pkScript, addr = tP2WPKH, tP2WPKHAddr
	}
	node.changeAddr, node.newAddress = addr, addr
	node.signFunc = func(tx *wire.MsgTx) { signFunc(tx, 0, segwit) }
	const bal = 5e7 // in two UTXOs, and a third that an order has locked
	lockedPt := NewOutPoint(tTxHash, 2)
	wallet.cm.lockedOutputs[lockedPt] = &UTxO{TxHash: tTxHash, Vout: 2, Amount: 1e8}
	for vout, amt := range []float64{0.1, 0.4, 1} {
		node.listUnspent = append(node.listUnspent, &ListUnspentResult{
			TxID: tTxID, Vout: uint32(vout), Address: addr, Amount: amt, Confirmations: 5,
			ScriptPubKey: pkScript, Spendable: true, Solvable: true, SafePtr: boolPtr(true),
		})
	}

	const lots = 1
	values := []*asset.MultiOrderValue{{Value: lots * tLotSize, MaxSwapCount: lots}}
	noSplit := map[string]string{"swapsplit": "false"}
	for name, fund := range map[string]func() error{
		"order": func() error {
			coins, _, _, err := wallet.FundOrder(&asset.Order{Version: version, Value: lots * tLotSize, MaxSwapCount: lots,
				MaxFeeRate: tBTC.MaxFeeRate, FeeSuggestion: feeSuggestion, Options: noSplit})
			if err != nil {
				return err
			}
			return wallet.ReturnCoins(coins)
		},
		"multi-order": func() error {
			coins, _, _, _, err := wallet.cm.FundMultiBestEffort(wallet.bondReserves.Load(), 0, values, tBTC.MaxFeeRate, false)
			if err == nil && len(coins) != len(values) {
				return errors.New("not funded")
			}
			return err
		},
		"swap estimate": func() error {
			utxos, _, _, err := wallet.cm.SpendableUTXOs(0)
			if err != nil {
				return err
			}
			_, _, _, err = wallet.estimateSwap(lots, tLotSize, feeSuggestion, tBTC.MaxFeeRate, utxos, false, 1)
			return err
		},
		"largest order": func() error {
			est, err := wallet.MaxOrder(&asset.MaxOrderForm{LotSize: tLotSize, FeeSuggestion: feeSuggestion, MaxFeeRate: tBTC.MaxFeeRate})
			if err == nil && est.Lots == 0 {
				return asset.ErrInsufficientBalance
			}
			return err
		},
		"send":     func() error { _, err := wallet.Send(addr, 1e6, 10); return err },
		"withdraw": func() error { _, err := wallet.Withdraw(addr, 1e6, 10); return err },
	} {
		for reserves, wantErr := range map[uint64]bool{bal + 1: true, 10 * bal: true, bal / 2: false} {
			wallet.bondReserves.Store(reserves)
			if err := fund(); wantErr != errors.Is(err, asset.ErrInsufficientBalance) || !wantErr && err != nil {
				t.Errorf("%s with a balance of %d and reserves of %d: error %v", name, uint64(bal), reserves, err)
			}
		}
	}

	// FundMultiOrder checks the node's balance itself, with the locked coin in it.
	node.getBalances = &GetBalancesResult{Mine: Balances{Trusted: 1.5}}
	for reserves, wantErr := range map[uint64]bool{bal + 1: true, bal / 2: false} {
		wallet.bondReserves.Store(reserves)
		_, _, _, err := wallet.FundMultiOrder(&asset.MultiOrder{Version: version, Values: values,
			MaxFeeRate: tBTC.MaxFeeRate, FeeSuggestion: feeSuggestion}, 0)
		if wantErr != errors.Is(err, asset.ErrInsufficientBalance) || !wantErr && err != nil {
			t.Errorf("FundMultiOrder with a balance of %d and reserves of %d: error %v", uint64(bal), reserves, err)
		}
	}
}
