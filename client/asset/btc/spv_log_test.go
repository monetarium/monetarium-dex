//go:build !spvlive && !harness

package btc

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"decred.org/dcrdex/dex/encode"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btclog"
	"github.com/btcsuite/btcwallet/snacl"
	"github.com/btcsuite/btcwallet/waddrmgr"
)

// TestNeutrinoLogClosed checks that each path that opens the neutrino log
// closes it, and that a wallet started again logs to its own dir.
func TestNeutrinoLogClosed(t *testing.T) {
	net := &chaincfg.RegressionNetParams
	// Default scrypt takes seconds per wallet, minutes under -race.
	fastKey := func(pass *[]byte, _ *waddrmgr.ScryptOptions) (*snacl.SecretKey, error) {
		o := waddrmgr.FastScryptOptions
		return snacl.NewSecretKey(pass, o.N, o.R, o.P)
	}
	defer waddrmgr.SetSecretKeyGen(waddrmgr.SetSecretKeyGen(fastKey))
	logSize := func(dir string) int64 {
		t.Helper()
		fi, err := os.Stat(filepath.Join(dir, logDirName, logFileName))
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	// The neutrino and btcwallet loggers write through a btclog backend on
	// neutrinoLog, from goroutines that may outlive the wallet.
	stray := btclog.NewBackend(&neutrinoLog).Logger("TEST")
	closed := func(when, dir string) {
		t.Helper()
		before := logSize(dir)
		done := make(chan struct{})
		go func() {
			defer close(done)
			stray.Errorf("logged after %s", when)
		}()
		<-done
		if after := logSize(dir); after != before {
			t.Fatalf("neutrino log still open after %s: %d bytes, then %d", when, before, after)
		}
	}
	newWallet := func() string {
		t.Helper()
		dir := t.TempDir()
		err := createSPVWallet([]byte("pass"), encode.RandomBytes(32), time.Now(), dir, tLogger, 0, 0, net)
		if err != nil {
			t.Fatal(err)
		}
		if logSize(dir) == 0 {
			t.Fatal("create logged nothing to its wallet's log")
		}
		return dir
	}

	dir1 := newWallet()
	closed("create", dir1)

	noWallet := t.TempDir()
	if _, err := openSPVWallet(noWallet, nil, net, tLogger).Start(); err == nil {
		t.Fatal("Start with no wallet succeeded")
	}
	closed("a failed start", noWallet)

	for i, dir := range []string{dir1, newWallet()} {
		w := openSPVWallet(dir, nil, net, tLogger)
		if _, err := w.Start(); err != nil {
			t.Fatal(err)
		}
		live := logSize(dir)
		stray.Errorf("logged while running")
		if logSize(dir) == live {
			t.Fatalf("start %d: its wallet's log is closed while it runs", i+1)
		}
		w.Stop()
		closed("stop", dir)
	}
}
