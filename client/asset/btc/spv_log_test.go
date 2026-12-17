//go:build !spvlive && !harness

package btc

import (
	"errors"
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
// closes it, that a wallet started again logs to its own dir, and that Stop
// closes the neutrino header files.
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

		// Stop closes the header files too: a second close finds each
		// closed, and a late read gets an error.
		cl := w.(*btcSPVWallet).cl
		for _, store := range []any{w.(*btcSPVWallet).headers.BlockHeaderStore, cl.RegFilterHeaders} {
			if err := CloseHeaderFiles(store); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("start %d: %T open after stop: %v", i+1, store, err)
			}
		}
		if _, err := cl.BlockHeaders.FetchHeaderByHeight(0); err == nil {
			t.Fatalf("start %d: block header read after stop succeeded", i+1)
		}
		if _, err := cl.RegFilterHeaders.FetchHeaderByHeight(0); err == nil {
			t.Fatalf("start %d: filter header read after stop succeeded", i+1)
		}
	}
}

// TestCloseHeaderFilesRefuses checks that a header store of another layout, as
// a neutrino version bump could bring, gets an error and not a panic in Stop.
func TestCloseHeaderFilesRefuses(t *testing.T) {
	type inner struct{ file *os.File }
	type embedsNil struct{ *inner }
	type noFile struct{ x int }
	type wrongType struct{ file string }
	var nilStore *inner
	for _, store := range []any{nil, 5, nilStore, &embedsNil{}, &noFile{}, &wrongType{"not a file"}, &inner{}, inner{}} {
		if err := CloseHeaderFiles(store); err == nil {
			t.Errorf("%T: closed with no error", store)
		}
	}
}
