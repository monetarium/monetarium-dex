//go:build !harness && !botlive

package core

import (
	"errors"
	"testing"

	"decred.org/dcrdex/client/asset"
)

// tNeverOpened panics as a built-in wallet does before its first connect.
type tNeverOpened struct{ *TXCWallet }

func (tNeverOpened) Balance() (*asset.Balance, error) {
	var w *TXCWallet
	return w.Balance()
}

// TestBalanceNotConnected checks that the balance of a wallet that never
// connected is an error and no panic.
func TestBalanceNotConnected(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	xc, w := newTWallet(tUTXOAssetA.ID)
	xc.Wallet, xc.hookedUp = tNeverOpened{w}, false
	if _, err := rig.core.updateWalletBalance(xc); !errors.Is(err, errWalletNotConnected) {
		t.Fatalf("wrong error: %v", err)
	}
}
