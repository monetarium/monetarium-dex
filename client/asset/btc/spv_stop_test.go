//go:build !spvlive && !harness

package btc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/dex/encode"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/snacl"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightninglabs/neutrino/headerfs"
)

// TestStopDuringRescan checks that Stop ends a rescan that is still walking
// the chain, which by itself reads no quit signal until it reaches the tip,
// and that the wallet starts again after it.
func TestStopDuringRescan(t *testing.T) {
	net := &chaincfg.RegressionNetParams
	// Default scrypt takes seconds per wallet, minutes under -race.
	fastKey := func(pass *[]byte, _ *waddrmgr.ScryptOptions) (*snacl.SecretKey, error) {
		o := waddrmgr.FastScryptOptions
		return snacl.NewSecretKey(pass, o.N, o.R, o.P)
	}
	defer waddrmgr.SetSecretKeyGen(waddrmgr.SetSecretKeyGen(fastKey))

	// With every block older than the birthday, which the wallet backdates by
	// 48 hours, the walk needs no filters.
	dir := t.TempDir()
	err := createSPVWallet([]byte("pass"), encode.RandomBytes(32), time.Now().Add(48*time.Hour), dir, tLogger, 0, 0, net)
	if err != nil {
		t.Fatal(err)
	}
	tip := writeChain(t, dir, net, 50_000)
	// Synced to the tip, the wallet has no blocks to recover addresses from.
	loader := wallet.NewLoader(net, dir, true, dbTimeout, 250)
	synced, err := loader.OpenExistingWallet([]byte(wallet.InsecurePubPassphrase), false)
	if err != nil {
		t.Fatal(err)
	}
	err = walletdb.Update(synced.Database(), func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket(wAddrMgrBkt)
		return errors.Join(synced.Manager.SetSyncedTo(ns, tip), synced.Manager.SetBirthdayBlock(ns, *tip, true))
	})
	if err = errors.Join(err, loader.UnloadWallet()); err != nil {
		t.Fatal(err)
	}

	readLog := func() string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, logDirName, logFileName))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	w := openSPVWallet(dir, nil, net, tLogger).(*btcSPVWallet)
	if _, err := w.Start(); err != nil {
		t.Fatal(err)
	}
	waitLogged := func(s string, n int) {
		t.Helper()
		for start := time.Now(); strings.Count(readLog(), s) < n; time.Sleep(time.Millisecond) {
			if time.Since(start) > time.Minute {
				t.Fatalf("%q not logged %d times", s, n)
			}
		}
	}
	waitRunning := func(fn string) {
		t.Helper()
		for start := time.Now(); ; time.Sleep(time.Millisecond) {
			var stacks strings.Builder
			if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(stacks.String(), fn+"(") {
				return
			}
			if time.Since(start) > time.Minute {
				t.Fatalf("no goroutine in %s", fn)
			}
		}
	}
	// The wallet's sync ends with a rescan at the tip.
	const atTip = "Rescan became current at"
	waitLogged(atTip, 1)
	// A walk from block 0. Another rescan of the wallet's then waits for it to
	// end, and an address request waits for that one.
	if err := w.chainClient.Rescan(net.GenesisHash, nil, nil); err != nil {
		t.Fatal(err)
	}
	// Only a walk that knows the birthday reports progress at this height. The
	// client may drop the report once the next rescan waits, so look before it.
	waitLogged("Catching up block hashes to height 10000,", 1)
	go w.Wallet.Rescan(nil, nil)
	waitRunning("(*Rescan).WaitForShutdown")
	addrErr := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				addrErr <- fmt.Errorf("panic: %v", r)
			}
		}()
		_, err := w.NewAddress(0, waddrmgr.KeyScopeBIP0084)
		addrErr <- err
	}()
	waitRunning(").NotifyReceived")
	// The handshake of a peer that a fetch may wait for reads the tip.
	stopped := &stoppableHeaders{BlockHeaderStore: w.headers.BlockHeaderStore}
	stopped.stopped.Store(true)
	if _, _, err := stopped.ChainTip(); err != nil {
		t.Fatalf("chain tip during the stop: %v", err)
	}

	w.Stop()
	if l := readLog(); strings.Count(l, "Starting rescan from known block") <= strings.Count(l, atTip) {
		t.Fatal("Stop waited for the rescan to reach the tip")
	}
	if err := <-addrErr; err != nil {
		t.Fatalf("address request during the stop: %v", err)
	}

	if _, err := w.Start(); err != nil {
		t.Fatalf("start after the stop: %v", err)
	}
	if _, err := w.cl.BestBlock(); err != nil {
		t.Errorf("best block after a new start: %v", err)
	}
	w.Stop()
}

// writeChain fills the wallet's neutrino stores with n blocks, recent enough
// for the chain service to count as current with no peers, and returns the tip.
func writeChain(t *testing.T, dir string, net *chaincfg.Params, n int) *waddrmgr.BlockStamp {
	t.Helper()
	stamp := time.Unix(time.Now().Add(-3*time.Hour).Unix(), 0)
	tip := *net.GenesisHash
	hdrs := make([]*wire.BlockHeader, n)
	for i := range hdrs {
		hdrs[i] = &wire.BlockHeader{Version: 1, PrevBlock: tip, Timestamp: stamp, Bits: net.PowLimitBits}
		tip = hdrs[i].BlockHash()
	}
	writeHeaders(t, dir, net, hdrs)
	return &waddrmgr.BlockStamp{Height: int32(n), Hash: tip, Timestamp: stamp}
}

// writeHeaders adds the headers after the genesis block to the wallet's
// neutrino stores.
func writeHeaders(t *testing.T, dir string, net *chaincfg.Params, blockHdrs []*wire.BlockHeader) {
	t.Helper()
	db, err := walletdb.Open("bdb", filepath.Join(dir, neutrinoDBName), true, dbTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	headers, err := headerfs.NewBlockHeaderStore(dir, db, net)
	if err != nil {
		t.Fatal(err)
	}
	filterHeaders, err := headerfs.NewFilterHeaderStore(dir, db, headerfs.RegularFilter, net, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer CloseHeaderFiles(headers, filterHeaders)
	_, tip, err := headers.ChainTip()
	if err != nil {
		t.Fatal(err)
	}
	hdrs := make([]headerfs.BlockHeader, len(blockHdrs))
	filterHdrs := make([]headerfs.FilterHeader, len(blockHdrs))
	for i, h := range blockHdrs {
		hdrs[i] = headerfs.BlockHeader{BlockHeader: h, Height: tip + uint32(i+1)}
		filterHdrs[i] = headerfs.FilterHeader{HeaderHash: h.BlockHash(), Height: tip + uint32(i+1)}
	}
	if err := headers.WriteHeaders(hdrs...); err != nil {
		t.Fatal(err)
	}
	if err := filterHeaders.WriteHeaders(filterHdrs...); err != nil {
		t.Fatal(err)
	}
}
