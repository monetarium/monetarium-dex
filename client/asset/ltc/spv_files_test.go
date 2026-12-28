//go:build !harness

package ltc

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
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

// TestShortHeaderFiles checks that files of headers that end before their index
// does are refused before the chain service opens them, as it leaves them open.
func TestShortHeaderFiles(t *testing.T) {
	const tip, blockFile, filterFile = 10, "block_headers.bin", "reg_filter_headers.bin"
	net := repairTestNet(t)
	log := dex.StdOutLogger("T", dex.LevelDebug)
	for _, tt := range []struct {
		name, file string
		size       int64 // negative to remove the file
		ok         bool
	}{
		{"sound", blockFile, (tip + 1) * 80, true},
		{"block headers one longer", blockFile, (tip + 2) * 80, true},
		{"filter headers one longer", filterFile, (tip + 2) * 32, true},
		{"block headers one shorter", blockFile, tip * 80, false},
		{"filter headers one shorter", filterFile, tip * 32, false},
		{"no block headers", blockFile, -1, false},
		{"no filter headers", filterFile, -1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := createSPVWallet([]byte("pass"), encode.RandomBytes(32), time.Now(), dir, log, 0, 0, net); err != nil {
				t.Fatal(err)
			}
			writeChain(t, dir, net, tip)
			path := filepath.Join(dir, tt.file)
			var err error
			if tt.size < 0 {
				err = os.Remove(path)
			} else {
				err = os.Truncate(path, tt.size)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := btc.CheckSPVFiles(dir, time.Second); (err == nil) != tt.ok {
				t.Errorf("the check: %v", err)
			}
			w := openSPVWallet(dir, nil, dexltc.RegressionNetParams, log).(*ltcSPVWallet)
			w.chainParams = net
			if _, err := w.Start(); (err == nil) != tt.ok {
				t.Fatalf("start: %v", err)
			} else if err == nil {
				w.Stop()
			}
			// The chain service would have made the file.
			if _, err := os.Stat(path); !tt.ok && tt.size < 0 && !os.IsNotExist(err) {
				t.Errorf("%s was opened: %v", tt.file, err)
			}
		})
	}
}
