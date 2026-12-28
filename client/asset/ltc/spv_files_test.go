//go:build !harness

package ltc

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	dexltc "decred.org/dcrdex/dex/networks/ltc"
	"github.com/dcrlabs/ltcwallet/wallet"
	"go.etcd.io/bbolt"
)

// TestDamagedWalletFiles checks that a wallet with a damaged database fails to
// start with an error, where opening it would end the program.
func TestDamagedWalletFiles(t *testing.T) {
	net := repairTestNet(t)
	log := dex.StdOutLogger("T", dex.LevelDebug)
	for _, file := range []string{wallet.WalletDBName, neutrinoDBName} {
		dir := t.TempDir()
		if err := createSPVWallet([]byte("pass"), encode.RandomBytes(32), time.Now(), dir, log, 0, 0, net); err != nil {
			t.Fatal(err)
		}
		start := func() error {
			w := openSPVWallet(dir, nil, dexltc.RegressionNetParams, log).(*ltcSPVWallet)
			w.chainParams = net
			_, err := w.Start()
			if err == nil {
				w.Stop()
			}
			return err
		}
		if err := start(); err != nil {
			t.Fatalf("a sound wallet: %v", err)
		}
		path := filepath.Join(dir, file)
		// A start waits for a program that is about to close the file.
		held, err := bbolt.Open(path, 0600, nil)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(time.Second, func() { held.Close() })
		if err := start(); err != nil {
			t.Fatalf("%s held for a second: %v", file, err)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, fi.Size()/2); err != nil {
			t.Fatal(err)
		}
		if err := start(); err == nil {
			t.Errorf("started with half of %s", file)
		}
	}
}
