//go:build !spvlive && !harness

package btc

import (
	"maps"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/dex/encode"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/gcs/builder"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/snacl"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightninglabs/neutrino"
	"github.com/lightninglabs/neutrino/filterdb"
	"github.com/lightninglabs/neutrino/headerfs"
)

// TestEarlyAddresses checks that an address requested before the wallet's own
// rescan starts no rescan of its own, and that the wallet's rescan then finds
// what pays it, though the wallet does not list it: on a first start, after a
// rescan that failed, and after a restart of the client. One requested while the
// wallet's rescan runs is found by that rescan.
func TestEarlyAddresses(t *testing.T) {
	net := &chaincfg.RegressionNetParams
	newAddr := func() btcutil.Address {
		addr, err := btcutil.NewAddressWitnessPubKeyHash(encode.RandomBytes(20), net)
		if err != nil {
			t.Fatal(err)
		}
		return addr
	}
	listed, early, early2, late, restarted := newAddr(), newAddr(), newAddr(), newAddr(), newAddr()

	dir := t.TempDir()
	// As the wallet does it: the first call in a process sets the logger, and
	// races with a chain service that runs.
	if err := logNeutrino(dir); err != nil {
		t.Fatal(err)
	}
	defer neutrinoLog.Close()
	db, err := walletdb.Create("bdb", filepath.Join(dir, neutrinoDBName), true, dbTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	blocks := payingBlocks(t, dir, net, listed, early, early2, late, restarted)
	if db, err = walletdb.Open("bdb", filepath.Join(dir, neutrinoDBName), true, dbTimeout); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cl, err := neutrino.NewChainService(neutrino.Config{DataDir: dir, Database: db, ChainParams: *net})
	if err != nil {
		t.Fatal(err)
	}
	defer CloseHeaderFiles(cl.BlockHeaders, cl.RegFilterHeaders)
	defer cl.Stop()
	serveBlocks(t, cl, blocks)
	gate := make(chan struct{})
	cl.BlockHeaders = &gatedHeaders{cl.BlockHeaders, gate}

	c := &stoppableClient{NeutrinoClient: chain.NewNeutrinoClient(net, cl), headers: &stoppableHeaders{BlockHeaderStore: cl.BlockHeaders},
		wallet: tEmptyWallet(t, net), db: new(openTxDB), log: tLogger}
	request := func(addr btcutil.Address) {
		t.Helper()
		if err := c.NotifyReceived([]btcutil.Address{addr}); err != nil {
			t.Fatal(err)
		}
	}
	// waitPaid reads the client's notifications until each address is paid and
	// the rescan is done, which is when it reports the last block connected after
	// it reported its end. One that still runs at the client's Stop goes on, and
	// races with its next Start.
	waitPaid := func(addrs ...btcutil.Address) {
		t.Helper()
		want := make(map[string]string)
		for _, addr := range addrs {
			want[string(payTo(t, addr))] = addr.String()
		}
		timeout := time.After(20 * time.Second)
		for finished, done := false, false; len(want) > 0 || !done; {
			select {
			case n := <-c.Notifications():
				switch n := n.(type) {
				case chain.FilteredBlockConnected:
					for _, tx := range n.RelevantTxs {
						delete(want, string(tx.MsgTx.TxOut[0].PkScript))
					}
				case *chain.RescanFinished:
					finished = true
				case chain.BlockConnected:
					done = finished && n.Height == int32(len(blocks))
				}
			case <-timeout:
				t.Fatalf("payments to %v not found, rescan done: %v", slices.Collect(maps.Values(want)), done)
			}
		}
	}

	request(early)
	// The client is not started, so this one fails.
	if err := c.Rescan(net.GenesisHash, []btcutil.Address{listed}, nil); err == nil {
		t.Fatal("no error from a rescan before the start")
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	request(early2)
	// goroutines gives each goroutine's stack, its state in the first line.
	goroutines := func() []string {
		t.Helper()
		var stacks strings.Builder
		if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
			t.Fatal(err)
		}
		return strings.Split(stacks.String(), "\n\n")
	}
	running := func(fn string) bool {
		return slices.ContainsFunc(goroutines(), func(g string) bool { return strings.Contains(g, fn) })
	}
	waiting := func(fn string) bool {
		return slices.ContainsFunc(goroutines(), func(g string) bool {
			return strings.Contains(g, fn) && strings.Contains(g, " [select")
		})
	}
	if running("neutrino.(*Rescan).") {
		t.Fatal("an early address request started a rescan")
	}
	// The wallet's sync makes these two calls, in this order.
	if err := c.NotifyBlocks(); err != nil {
		t.Fatal(err)
	}
	if running("neutrino.(*Rescan).") {
		t.Fatal("the request for block reports started a rescan")
	}
	if err := c.Rescan(net.GenesisHash, []btcutil.Address{listed}, nil); err != nil {
		t.Fatal(err)
	}
	c.mtx.Lock()
	kept := len(c.early)
	c.mtx.Unlock()
	if kept != 0 {
		t.Fatalf("the rescan kept %d addresses it was given", kept)
	}
	// The rescan is held at the first block until it has this address to read.
	requested := make(chan error, 1)
	go func() { requested <- c.NotifyReceived([]btcutil.Address{late}) }()
	for start := time.Now(); len(requested) == 0 && !waiting("neutrino.(*Rescan).Update("); time.Sleep(time.Millisecond) {
		if time.Since(start) > 20*time.Second {
			t.Fatal("the address requested during the rescan did not reach it")
		}
	}
	close(gate)
	if err := <-requested; err != nil {
		t.Fatal(err)
	}
	waitPaid(listed, early, early2, late)

	// RescanAsync stops and starts the same client.
	c.Stop()
	c.WaitForShutdown()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	request(restarted)
	if err := c.Rescan(net.GenesisHash, nil, nil); err != nil {
		t.Fatal(err)
	}
	waitPaid(restarted)
	c.Stop()
	c.WaitForShutdown()
}

// TestEarlyAddressPaid checks that a wallet finds a payment to an address
// requested before its first sync, in a block older than its own rescan.
func TestEarlyAddressPaid(t *testing.T) {
	// Regtest with an id for which the driver has no peer of its own. Regtest's
	// is a harness that may run on this machine.
	regtest := chaincfg.RegressionNetParams
	regtest.Net = wire.MainNet
	net := &regtest
	// Default scrypt takes seconds per wallet, minutes under -race.
	fastKey := func(pass *[]byte, _ *waddrmgr.ScryptOptions) (*snacl.SecretKey, error) {
		o := waddrmgr.FastScryptOptions
		return snacl.NewSecretKey(pass, o.N, o.R, o.P)
	}
	defer waddrmgr.SetSecretKeyGen(waddrmgr.SetSecretKeyGen(fastKey))

	dir := t.TempDir()
	err := createSPVWallet([]byte("pass"), encode.RandomBytes(32), time.Now(), dir, tLogger, 0, 0, net)
	if err != nil {
		t.Fatal(err)
	}
	// The address the wallet will give first.
	loader := wallet.NewLoader(net, dir, true, dbTimeout, 250)
	w0, err := loader.OpenExistingWallet([]byte(wallet.InsecurePubPassphrase), false)
	if err != nil {
		t.Fatal(err)
	}
	var first btcutil.Address
	err = walletdb.View(w0.Database(), func(tx walletdb.ReadTx) error {
		mgr, err := w0.Manager.FetchScopedKeyManager(waddrmgr.KeyScopeBIP0084)
		if err != nil {
			return err
		}
		addr, err := mgr.DeriveFromKeyPath(tx.ReadBucket(wAddrMgrBkt), waddrmgr.DerivationPath{})
		if err != nil {
			return err
		}
		first = addr.Address()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = loader.UnloadWallet(); err != nil {
		t.Fatal(err)
	}
	blocks := payingBlocks(t, dir, net, first)

	w := openSPVWallet(dir, nil, net, tLogger).(*btcSPVWallet)
	if _, err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	serveBlocks(t, w.cl, blocks)
	// The sync polls the chain service only after a second, so this is early.
	addr, err := w.NewAddress(0, waddrmgr.KeyScopeBIP0084)
	if err != nil {
		t.Fatal(err)
	}
	if addr.String() != first.String() {
		t.Fatalf("address %s, expected %s", addr, first)
	}
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		bal, err := w.CalculateAccountBalances(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if bal.Total == 1e8 {
			return
		}
		if time.Since(start) > time.Minute {
			t.Fatalf("payment not found, balance %v", bal)
		}
	}
}

// gatedHeaders gives no header for the first block until gate is closed.
type gatedHeaders struct {
	headerfs.BlockHeaderStore
	gate chan struct{}
}

func (h *gatedHeaders) FetchHeaderByHeight(height uint32) (*wire.BlockHeader, error) {
	if height == 1 {
		<-h.gate
	}
	return h.BlockHeaderStore.FetchHeaderByHeight(height)
}

func payTo(t *testing.T, addr btcutil.Address) []byte {
	t.Helper()
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		t.Fatal(err)
	}
	return script
}

// payingBlocks writes the headers of a chain with one block for each address,
// which pays it, and returns the blocks.
func payingBlocks(t *testing.T, dir string, net *chaincfg.Params, addrs ...btcutil.Address) []*wire.MsgBlock {
	t.Helper()
	blocks := make([]*wire.MsgBlock, len(addrs))
	hdrs := make([]*wire.BlockHeader, len(addrs))
	prev := *net.GenesisHash
	for i, addr := range addrs {
		coinbase := wire.NewMsgTx(1)
		coinbase.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, encode.RandomBytes(8), nil))
		coinbase.AddTxOut(wire.NewTxOut(1e8, payTo(t, addr)))
		blocks[i] = wire.NewMsgBlock(&wire.BlockHeader{Version: 1, PrevBlock: prev, MerkleRoot: coinbase.TxHash(),
			Timestamp: time.Unix(time.Now().Add(-3*time.Hour).Unix(), 0), Bits: net.PowLimitBits})
		if err := blocks[i].AddTransaction(coinbase); err != nil {
			t.Fatal(err)
		}
		hdrs[i], prev = &blocks[i].Header, blocks[i].BlockHash()
	}
	writeHeaders(t, dir, net, hdrs)
	return blocks
}

// serveBlocks puts the blocks and their filters in the chain service's caches,
// so that it needs no peers for them.
func serveBlocks(t *testing.T, cl *neutrino.ChainService, blocks []*wire.MsgBlock) {
	t.Helper()
	for i, b := range blocks {
		filter, err := builder.BuildBasicFilter(b, nil)
		if err != nil {
			t.Fatal(err)
		}
		hash := b.BlockHash()
		if _, err = cl.FilterCache.Put(neutrino.FilterCacheKey{BlockHash: hash, FilterType: filterdb.RegularFilter}, &neutrino.CacheableFilter{Filter: filter}); err != nil {
			t.Fatal(err)
		}
		block := btcutil.NewBlock(b)
		block.SetHeight(int32(i + 1))
		for _, typ := range []wire.InvType{wire.InvTypeBlock, wire.InvTypeWitnessBlock} {
			if _, err = cl.BlockCache.Put(*wire.NewInvVect(typ, &hash), &neutrino.CacheableBlock{Block: block}); err != nil {
				t.Fatal(err)
			}
		}
	}
}
