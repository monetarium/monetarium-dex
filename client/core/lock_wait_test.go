//go:build !harness && !botlive

package core

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
)

const tLockWait = 10 * time.Second

// returnsInTime fails the test if f, which may wait for a lock for good, has
// not returned within tLockWait.
func returnsInTime(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(tLockWait):
		t.Fatalf("%s did not return", what)
	}
}

// tHookedWallet calls the hooks it is given in Connect and Unlock.
type tHookedWallet struct {
	*TXCWallet
	onConnect, onUnlock func()
}

func (w *tHookedWallet) Connect(ctx context.Context) (*sync.WaitGroup, error) {
	if w.onConnect != nil {
		w.onConnect()
	}
	return w.TXCWallet.Connect(ctx)
}

func (w *tHookedWallet) Unlock(pw []byte) error {
	if w.onUnlock != nil {
		w.onUnlock()
	}
	return w.TXCWallet.Unlock(pw)
}

// disconnectedWallet gives the asset a wallet that is synced once connected.
func disconnectedWallet(rig *testRig, assetID uint32, onConnect func()) (*xcWallet, *TXCWallet) {
	wallet, tWallet := newTWallet(assetID)
	wallet.hookedUp = false
	wallet.balance = &WalletBalance{Balance: new(db.Balance)} // as loadWallet sets it
	tWallet.bal = new(asset.Balance)
	wallet.connector = dex.NewConnectionMaster(&tHookedWallet{TXCWallet: tWallet, onConnect: onConnect})
	rig.core.wallets[assetID] = wallet
	return wallet, tWallet
}

// TestSetWalletPasswordConnects checks that the password of a wallet that is
// not connected can be set, and what happens when the wallet is disabled,
// removed or replaced while it connects.
func TestSetWalletPasswordConnects(t *testing.T) {
	const assetID = 0 // tUTXOAssetB
	oldPW, newPW := []byte{0x01}, []byte("def")
	for _, tt := range []struct {
		name          string
		onConnect     func(*Core, *xcWallet)
		wantErrCode   int // -1 for no error
		wantConnected bool
		wantPW        []byte
		wantOtherPW   []byte
	}{
		{"no change", func(*Core, *xcWallet) {}, -1, true, newPW, oldPW},
		{"disabled", func(c *Core, _ *xcWallet) {
			w, _ := c.wallet(assetID)
			w.setDisabled(true)
		}, connectionErr, false, oldPW, oldPW},
		{"removed", func(c *Core, _ *xcWallet) { c.removeWallet(assetID) }, missingWalletErr, false, oldPW, oldPW},
		{"replaced", func(c *Core, other *xcWallet) { c.updateWallet(assetID, other) }, -1, false, oldPW, newPW},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newTestRig()
			defer rig.shutdown()
			other, _ := newTWallet(assetID)
			wallet, _ := disconnectedWallet(rig, assetID, func() { tt.onConnect(rig.core, other) })
			defer wallet.Disconnect()

			var err error
			returnsInTime(t, "SetWalletPassword", func() { err = rig.core.SetWalletPassword(tPW, assetID, newPW) })
			if (tt.wantErrCode == -1 && err != nil) || (tt.wantErrCode != -1 && !errorHasCode(err, tt.wantErrCode)) {
				t.Fatalf("error %v, want code %d (-1 for none)", err, tt.wantErrCode)
			}
			if wallet.connected() != tt.wantConnected || !bytes.Equal(wallet.encPW(), tt.wantPW) || !bytes.Equal(other.encPW(), tt.wantOtherPW) {
				t.Fatalf("connected %t, password %q, the other wallet's %q; want %t, %q and %q",
					wallet.connected(), wallet.encPW(), other.encPW(), tt.wantConnected, tt.wantPW, tt.wantOtherPW)
			}
		})
	}
}

// TestSetWalletPasswordOneAtATime checks that two password changes at once do
// not try their passwords on the wallet at the same time.
func TestSetWalletPasswordOneAtATime(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	wallet, tWallet := disconnectedWallet(rig, tUTXOAssetB.ID, nil)
	defer wallet.Disconnect()
	var unlocking atomic.Int32
	wallet.Wallet = &tHookedWallet{TXCWallet: tWallet, onUnlock: func() {
		if unlocking.Add(1) > 1 {
			t.Error("two password changes at the same time")
		}
		time.Sleep(50 * time.Millisecond)
		unlocking.Add(-1)
	}}
	returnsInTime(t, "SetWalletPassword", func() {
		var wg sync.WaitGroup
		for _, pw := range []string{"abc", "def"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := rig.core.SetWalletPassword(tPW, tUTXOAssetB.ID, []byte(pw)); err != nil {
					t.Errorf("SetWalletPassword error: %v", err)
				}
			}()
		}
		wg.Wait()
	})
}
