//go:build !spvlive && !harness

package btc

import (
	"testing"
	"time"

	"decred.org/dcrdex/dex/encode"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcwallet/snacl"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
)

// repairTestNet is regtest, with fast key derivation for the wallets' passwords.
func repairTestNet(t *testing.T) *chaincfg.Params {
	net := chaincfg.RegressionNetParams
	fastKey := func(pass *[]byte, _ *waddrmgr.ScryptOptions) (*snacl.SecretKey, error) {
		o := waddrmgr.FastScryptOptions
		return snacl.NewSecretKey(pass, o.N, o.R, o.P)
	}
	old := waddrmgr.SetSecretKeyGen(fastKey)
	t.Cleanup(func() { waddrmgr.SetSecretKeyGen(old) })
	return &net
}

// TestRepairedWalletKeys checks that a wallet made again from its seed has the
// keys of the addresses the first one gave out, which swap contracts name and
// nothing pays: one below a later paid address, and those above it.
func TestRepairedWalletKeys(t *testing.T) {
	net := repairTestNet(t)
	seed, pass := encode.RandomBytes(32), []byte("pass")
	if keySearchGap != 2000 {
		t.Errorf("the search goes %d addresses past the last stored", keySearchGap)
	}
	defer func(gap uint32) { keySearchGap = gap }(keySearchGap)
	keySearchGap = 30 // -race makes a search slow
	const paid = 6
	// The search ends where the count of stored addresses, paid + 1, and the gap do.
	idxs := []uint32{3, paid, paid + 1, paid + keySearchGap}

	// The first wallet.
	oldDir := t.TempDir()
	if err := createSPVWallet(pass, seed, time.Now(), oldDir, tLogger, 0, 0, net); err != nil {
		t.Fatal(err)
	}
	loader := wallet.NewLoader(net, oldDir, true, dbTimeout, 250)
	old, err := loader.OpenExistingWallet([]byte(wallet.InsecurePubPassphrase), false)
	if err != nil {
		t.Fatal(err)
	}
	old.Start()
	defer loader.UnloadWallet()
	if err := old.Unlock(pass, nil); err != nil {
		t.Fatal(err)
	}
	addrs := make(map[uint32]btcutil.Address)
	keys := make(map[uint32]*btcec.PrivateKey)
	err = walletdb.View(old.Database(), func(tx walletdb.ReadTx) error {
		mgr, err := old.Manager.FetchScopedKeyManager(waddrmgr.KeyScopeBIP0084)
		if err != nil {
			return err
		}
		for _, i := range append(idxs, paid+keySearchGap+1) {
			a, err := mgr.DeriveFromKeyPath(tx.ReadBucket(wAddrMgrBkt), waddrmgr.DerivationPath{Index: i})
			if err != nil {
				return err
			}
			addrs[i] = a.Address()
			if keys[i], err = a.(waddrmgr.ManagedPubKeyAddress).PrivKey(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := createSPVWallet(pass, seed, time.Now(), dir, tLogger, 0, 0, net); err != nil {
		t.Fatal(err)
	}
	// Opened without the chain service, whose scan is slow under -race.
	w := openSPVWallet(dir, nil, net, tLogger).(*btcSPVWallet)
	newLoader := wallet.NewLoader(net, dir, true, dbTimeout, 250)
	if w.Wallet, err = newLoader.OpenExistingWallet([]byte(wallet.InsecurePubPassphrase), false); err != nil {
		t.Fatal(err)
	}
	defer newLoader.UnloadWallet()
	// A repair unlocks the wallet before the scan, which then stores the addresses
	// up to the last paid one with this call. They have no private key.
	if err := w.Unlock(pass, nil); err != nil {
		t.Fatal(err)
	}
	const change = 1 << 30 // in addrs, not an index
	err = walletdb.Update(w.Database(), func(tx walletdb.ReadWriteTx) error {
		mgr, err := w.Manager.FetchScopedKeyManager(waddrmgr.KeyScopeBIP0084)
		if err != nil {
			return err
		}
		if err := mgr.ExtendExternalAddresses(tx.ReadWriteBucket(wAddrMgrBkt), defaultAcctNum, paid); err != nil {
			return err
		}
		internal, err := mgr.NextInternalAddresses(tx.ReadWriteBucket(wAddrMgrBkt), defaultAcctNum, 1)
		if err != nil {
			return err
		}
		addrs[change] = internal[0].Address()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stored := func() uint32 {
		props, err := w.AccountProperties(waddrmgr.KeyScopeBIP0084, defaultAcctNum)
		if err != nil {
			t.Fatal(err)
		}
		return props.ExternalKeyCount
	}
	before := stored()
	if before != paid+1 {
		t.Fatalf("%d addresses stored, expected %d", before, paid+1)
	}
	for _, i := range idxs {
		key, err := w.PrivKeyForAddress(addrs[i])
		if err != nil {
			t.Errorf("address %d: %v", i, err)
		} else if !key.Key.Equals(&keys[i].Key) {
			t.Errorf("address %d: another key", i)
		}
	}
	if key, err := w.PrivKeyForAddress(addrs[change]); err != nil || key == nil {
		t.Errorf("no key of a change address: %v", err)
	}
	if _, err := w.PrivKeyForAddress(addrs[paid+keySearchGap+1]); err == nil {
		t.Error("a key past the search's end")
	}
	if after := stored(); after != before {
		t.Errorf("the search stored addresses: %d, then %d", before, after)
	}
	w.Lock()
	for !w.Manager.IsLocked() { // Lock does not wait
		time.Sleep(time.Millisecond)
	}
	if key, err := w.PrivKeyForAddress(addrs[3]); err == nil || key != nil {
		t.Error("a key from a locked wallet")
	}
	// A redeem or a refund can still ask while the wallet is closed.
	if err := newLoader.UnloadWallet(); err != nil {
		t.Fatal(err)
	}
	asked := make(chan error, 1)
	go func() {
		_, err := w.PrivKeyForAddress(addrs[3])
		asked <- err
	}()
	select {
	case err := <-asked:
		if err == nil {
			t.Error("a key from a closed wallet")
		}
	case <-time.After(20 * time.Second):
		t.Error("a closed wallet does not answer")
	}
}
