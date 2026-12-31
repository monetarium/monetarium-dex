//go:build !spvlive && !harness

package btc

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/dex/encode"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightninglabs/neutrino/headerfs"
)

// tRawKeyBlock is a block with an output that pays the wallet's raw public key.
type tRawKeyBlock struct {
	before, raw, after, spend, later *wire.MsgTx // after pays a new address, later is in the next block
}

func tPay(outs ...*wire.TxOut) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash(encode.RandomBytes(32))}, nil, nil))
	for _, out := range outs {
		tx.AddTxOut(out)
	}
	return tx
}

func (r *tKeptRig) rawKeyBlock(multisig bool) *tRawKeyBlock {
	r.Helper()
	ma, err := r.w.AddressInfo(r.addr)
	if err != nil {
		r.Fatal(err)
	}
	key := ma.(waddrmgr.ManagedPubKeyAddress).PubKey().SerializeCompressed()
	b := txscript.NewScriptBuilder()
	if multisig {
		b.AddOp(txscript.OP_1).AddData(key).AddOp(txscript.OP_1).AddOp(txscript.OP_CHECKMULTISIG)
	} else {
		b.AddData(key).AddOp(txscript.OP_CHECKSIG)
	}
	script, err := b.Script()
	if err != nil {
		r.Fatal(err)
	}
	pay := payTo(r.T, r.addr)
	sameHash, err := btcutil.NewAddressPubKeyHash(r.addr.ScriptAddress(), r.params)
	if err != nil {
		r.Fatal(err)
	}
	foreign, err := btcutil.NewAddressWitnessPubKeyHash(encode.RandomBytes(20), r.params)
	if err != nil {
		r.Fatal(err)
	}
	next, err := r.w.Wallet.NewAddress(0, waddrmgr.KeyScopeBIP0084)
	if err != nil {
		r.Fatal(err)
	}
	spend := wire.NewMsgTx(2) // of a coin of the wallet, to a raw key
	coins := r.coins.TxHash()
	spend.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&coins, 1), nil, nil))
	spend.AddTxOut(wire.NewTxOut(3000, script))
	return &tRawKeyBlock{
		before: tPay(wire.NewTxOut(6e7, payTo(r.T, foreign)), wire.NewTxOut(2e7, pay)),
		raw: tPay(wire.NewTxOut(5000, script), wire.NewTxOut(1000, pay), wire.NewTxOut(2000, payTo(r.T, sameHash)),
			wire.NewTxOut(0, []byte{txscript.OP_RETURN})),
		after: tPay(wire.NewTxOut(3e7, payTo(r.T, next))),
		spend: spend,
		later: tPay(wire.NewTxOut(4e7, pay)),
	}
}

// check waits for the last block and wants all of b in the wallet.
func (b *tRawKeyBlock) check(r *tKeptRig) {
	r.Helper()
	tip := int32(len(r.blocks))
	r.waitFor("the last block", func() bool { return r.height(b.later) == tip && r.w.SyncedTo().Height == tip })
	r.waitFor("the end of the recovery", func() bool { return !r.w.walletDB.recovering.Load() })
	for name, tx := range map[string]*wire.MsgTx{"before": b.before, "raw": b.raw, "after": b.after, "spend": b.spend} {
		if h := r.height(tx); h != tip-1 {
			r.Errorf("transaction %q at height %d, want %d", name, h, tip-1)
		}
	}
	r.checkSum(tCoins*1e8 - 1e8 + 2e7 + 1000 + 2000 + 3e7 + 4e7)
	hash := b.raw.TxHash()
	details, err := r.w.WalletTransaction(&hash)
	if err != nil {
		r.Fatal(err)
	}
	if len(details.Credits) != 2 || details.Credits[0].Index != 1 || details.Credits[1].Index != 2 {
		r.Errorf("credits %+v, want outputs 1 and 2", details.Credits)
	}
	if details.MsgTx.TxHash() != hash {
		r.Errorf("stored as %s, want %s", details.MsgTx.TxHash(), hash)
	}
}

func (r *tKeptRig) checkSum(want btcutil.Amount) {
	r.Helper()
	bal, err := r.w.CalculateAccountBalances(0, 0)
	if err != nil {
		r.Fatal(err)
	}
	if bal.Total != want {
		r.Errorf("balance %v, want %v", bal.Total, want)
	}
}

// recreate makes the wallet anew from its seed, with ext known addresses.
func (r *tKeptRig) recreate(ext uint32) {
	r.Helper()
	r.dir = r.TempDir()
	if err := createSPVWallet([]byte("pass"), r.seed, time.Unix(1, 0), r.dir, tLogger, ext, 0, r.params); err != nil {
		r.Fatal(err)
	}
	r.writeHeaders(r.dir, r.blocks)
}

// mineLive adds a block to the running wallet's chain.
func (r *tKeptRig) mineLive(txs ...*wire.MsgTx) {
	r.Helper()
	dir := r.dir
	r.dir = r.TempDir() // the wallet's files are open
	r.newDB(r.dir).Close()
	r.mine(txs...)
	r.dir = dir
	h, height := &r.blocks[len(r.blocks)-1].Header, uint32(len(r.blocks))
	if err := r.w.cl.RegFilterHeaders.WriteHeaders(headerfs.FilterHeader{HeaderHash: h.BlockHash(), Height: height}); err != nil {
		r.Fatal(err)
	}
	if err := r.w.cl.BlockHeaders.WriteHeaders(headerfs.BlockHeader{BlockHeader: h, Height: height}); err != nil {
		r.Fatal(err)
	}
}

// withhold takes a block back from the chain service, which has no peers to ask.
func (r *tKeptRig) withhold(height int) {
	hash := r.blocks[height-1].BlockHash()
	for _, typ := range []wire.InvType{wire.InvTypeBlock, wire.InvTypeWitnessBlock} {
		r.w.cl.BlockCache.Delete(*wire.NewInvVect(typ, &hash))
	}
}

func filterCalls() int {
	var b strings.Builder
	pprof.Lookup("goroutine").WriteTo(&b, 2)
	return strings.Count(b.String(), "(*stoppableClient).filterBlocks.func1(")
}

func forRawKeys(t *testing.T, f func(t *testing.T, multisig bool)) {
	t.Run("multisig", func(t *testing.T) { f(t, true) })
	t.Run("pubkey", func(t *testing.T) { f(t, false) })
}

func TestRawKeyOutputAtStart(t *testing.T) {
	forRawKeys(t, func(t *testing.T, multisig bool) {
		r := newKeptRig(t, tNever)
		b := r.rawKeyBlock(multisig)
		r.w.Stop()
		r.mine(b.before, b.raw, b.after, b.spend)
		r.mine(b.later)
		r.start()
		r.serve(r.w.cl)
		b.check(r)
	})
}

func TestRawKeyOutputWhileRunning(t *testing.T) {
	forRawKeys(t, func(t *testing.T, multisig bool) {
		r := newKeptRig(t, tNever)
		b := r.rawKeyBlock(multisig)
		r.mineLive(b.before, b.raw, b.after, b.spend)
		r.mineLive(b.later)
		r.serve(r.w.cl)
		coins := r.coins.TxHash()
		err := r.w.Wallet.Rescan([]btcutil.Address{r.addr}, []wtxmgr.Credit{{
			OutPoint: *wire.NewOutPoint(&coins, 1), PkScript: r.coins.TxOut[1].PkScript}})
		if err != nil {
			t.Fatal(err)
		}
		b.check(r)
		// The rescan has the block from the cache.
		if err := r.w.RescanAsync(); err != nil {
			t.Fatal(err)
		}
		b.check(r)
	})
}

func TestRawKeyOutputRescan(t *testing.T) {
	forRawKeys(t, func(t *testing.T, multisig bool) {
		r := newKeptRig(t, tNever)
		b := r.rawKeyBlock(multisig)
		r.w.Stop()
		r.mine(b.before, b.raw, b.after, b.spend)
		r.mine(b.later)
		r.start()
		r.serve(r.w.cl)
		b.check(r)
		if err := r.w.RescanAsync(); err != nil {
			t.Fatal(err)
		}
		b.check(r)
	})
}

func TestRawKeyOutputRepair(t *testing.T) {
	forRawKeys(t, func(t *testing.T, multisig bool) {
		r := newKeptRig(t, tNever)
		b := r.rawKeyBlock(multisig)
		r.w.Stop()
		r.mine(b.before, b.raw, b.after, b.spend)
		r.mine(b.later)
		r.recreate(1)
		r.start()
		r.serve(r.w.cl)
		b.check(r)
	})
}

// A wallet restored from its seed knows no address when it reads the block.
func TestRawKeyOutputRestore(t *testing.T) {
	forRawKeys(t, func(t *testing.T, multisig bool) {
		r := newKeptRig(t, tNever)
		b := r.rawKeyBlock(multisig)
		r.w.Stop()
		r.mine(b.before, b.raw, b.after, b.spend)
		r.mine(b.later)
		r.recreate(0)
		r.start()
		r.serve(r.w.cl)
		b.check(r)
	})
}

// TestRestoreLooksAhead restores a wallet with a payment behind two addresses that
// nobody paid.
func TestRestoreLooksAhead(t *testing.T) {
	r := newKeptRig(t, tNever)
	for range 2 {
		if _, err := r.w.Wallet.NewAddress(0, waddrmgr.KeyScopeBIP0084); err != nil {
			t.Fatal(err)
		}
	}
	addr, err := r.w.Wallet.NewAddress(0, waddrmgr.KeyScopeBIP0084)
	if err != nil {
		t.Fatal(err)
	}
	r.w.Stop()
	r.mine(tPay(wire.NewTxOut(7e7, payTo(t, addr))))
	r.recreate(0)
	r.start()
	r.sync()
	r.checkSum(tCoins*1e8 + 7e7)
}

func TestStoreWithoutWrite(t *testing.T) {
	c := &stoppableClient{db: new(openTxDB)}
	if err := c.store(new(chain.FilterBlocksRequest), new(chain.FilterBlocksResponse)); err == nil {
		t.Fatal("no error without an open write")
	}
}

// tNoCommitDB is a database whose commits fail.
type tNoCommitDB struct {
	walletdb.DB
	err error
}

func (db *tNoCommitDB) Update(f func(walletdb.ReadWriteTx) error, reset func()) error {
	return db.DB.Update(func(tx walletdb.ReadWriteTx) error {
		if err := f(tx); err != nil {
			return err
		}
		return db.err
	}, reset)
}

// TestFailedWrite fails a write of a recovery, in the write or in its commit. The
// height must go back, the next write that succeeds must store the addresses, and the
// wallet must unlock in between.
func TestFailedWrite(t *testing.T) {
	t.Run("write", func(t *testing.T) { tFailWrite(t, false) })
	t.Run("commit", func(t *testing.T) { tFailWrite(t, true) })
}

func tFailWrite(t *testing.T, inCommit bool) {
	r := newKeptRig(t, tNever)
	// A wrapper of its own, as the wallet reads the other one meanwhile.
	db, failure := &openTxDB{DB: r.w.walletDB.DB, mgr: r.w.Manager, log: tLogger}, errors.New("test")
	scope, err := r.w.Manager.FetchScopedKeyManager(waddrmgr.KeyScopeBIP0084)
	if err != nil {
		t.Fatal(err)
	}
	other, err := r.w.Manager.FetchScopedKeyManager(waddrmgr.KeyScopeBIP0049Plus)
	if err != nil {
		t.Fatal(err)
	}
	// want has the numbers of external and internal addresses, then other's.
	check := func(when string, wantHeight int32, want [4]uint32) {
		t.Helper()
		err := walletdb.View(db, func(tx walletdb.ReadTx) error {
			stored, err := waddrmgr.Open(tx.ReadBucket(wAddrMgrBkt), []byte(wallet.InsecurePubPassphrase), r.params)
			if err != nil {
				return err
			}
			defer stored.Close()
			var props [2]*waddrmgr.AccountProperties
			for i, id := range []waddrmgr.KeyScope{scope.Scope(), other.Scope()} {
				s, err := stored.FetchScopedKeyManager(id)
				if err != nil {
					return err
				}
				if props[i], err = s.AccountProperties(tx.ReadBucket(wAddrMgrBkt), 0); err != nil {
					return err
				}
			}
			have := [4]uint32{props[0].ExternalKeyCount, props[0].InternalKeyCount, props[1].ExternalKeyCount, props[1].InternalKeyCount}
			if h := r.w.Manager.SyncedTo().Height; h != wantHeight || have != want {
				t.Errorf("%s: height %d and addresses %d, want %d and %d", when, h, have, wantHeight, want)
			}
			_, err = waddrmgr.FetchBirthdayBlock(tx.ReadBucket(wAddrMgrBkt))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	const height = 100 // the birthday block's, so that the wallet does not have the one before
	err = walletdb.Update(db, func(tx walletdb.ReadWriteTx) error {
		ns, block := tx.ReadWriteBucket(wAddrMgrBkt), waddrmgr.BlockStamp{Height: height}
		if err := waddrmgr.DeleteBirthdayBlock(ns); err != nil {
			return err
		}
		if err := r.w.Manager.SetSyncedTo(ns, &block); err != nil {
			return err
		}
		return r.w.Manager.SetBirthdayBlock(ns, block, true)
	})
	if err != nil {
		t.Fatal(err)
	}
	check("before", height, [4]uint32{1, 0, 0, 0})

	db.recovering.Store(true)
	fail := func(when string, wantBehind bool) { // a write while behind derives the keys again
		t.Helper()
		if err := walletdb.Update(db, func(walletdb.ReadWriteTx) error { return failure }); !errors.Is(err, failure) {
			t.Fatalf("%s: error %v, want %v", when, err, failure)
		}
		if db.behind != wantBehind {
			t.Errorf("%s: behind %v after a failed write without new addresses", when, db.behind)
		}
	}
	fail("at first", false)
	inner := db.DB
	if inCommit {
		db.DB = &tNoCommitDB{inner, failure}
	}
	err = walletdb.Update(db, func(tx walletdb.ReadWriteTx) error {
		db.extends = true // as FilterBlocks
		ns := tx.ReadWriteBucket(wAddrMgrBkt)
		if err := errors.Join(scope.ExtendExternalAddresses(ns, 0, 5), scope.ExtendInternalAddresses(ns, 0, 2),
			other.ExtendExternalAddresses(ns, 0, 0), other.ExtendInternalAddresses(ns, 0, 0)); err != nil {
			t.Fatal(err)
		}
		if err := r.w.Manager.SetSyncedTo(ns, &waddrmgr.BlockStamp{Height: height + 1}); err != nil {
			t.Fatal(err)
		}
		if inCommit {
			return nil
		}
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("error %v, want %v", err, failure)
	}
	db.DB = inner
	check("after the failure", height, [4]uint32{1, 0, 0, 0})
	if err := r.w.Unlock([]byte("pass"), nil); err != nil {
		t.Fatal(err)
	}
	fail("after the failure", true)
	if err := walletdb.Update(db, func(walletdb.ReadWriteTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	check("after the next write", height, [4]uint32{6, 3, 1, 1})
	fail("after the next write", false)

	// Outside a recovery the height stays, as a rescan sets it before it starts.
	db.recovering.Store(false)
	err = walletdb.Update(db, func(tx walletdb.ReadWriteTx) error {
		if err := r.w.Manager.SetSyncedTo(tx.ReadWriteBucket(wAddrMgrBkt), &waddrmgr.BlockStamp{Height: height + 1}); err != nil {
			t.Fatal(err)
		}
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("error %v, want %v", err, failure)
	}
	check("outside a recovery", height+1, [4]uint32{6, 3, 1, 1})
}

// TestRescanEndsWait restores a wallet that waits for a block with no peer there. A
// rescan must end the wait, and then find all coins. One is paid to the key hash of
// an address that the wallet knows only from the scan that failed.
func TestRescanEndsWait(t *testing.T) {
	r := newKeptRig(t, tNever)
	next, err := r.w.Wallet.NewAddress(0, waddrmgr.KeyScopeBIP0084)
	if err != nil {
		t.Fatal(err)
	}
	sameHash, err := btcutil.NewAddressPubKeyHash(next.ScriptAddress(), r.params)
	if err != nil {
		t.Fatal(err)
	}
	later := tPay(wire.NewTxOut(4e7, payTo(t, r.addr)))
	r.w.Stop()
	r.mine(tPay(wire.NewTxOut(1000, payTo(t, r.addr)), wire.NewTxOut(2000, payTo(t, sameHash))))
	r.mine(tPay(wire.NewTxOut(3e7, payTo(t, next))))
	r.mine(later)
	r.mine()
	r.recreate(0)
	r.start()
	r.serve(r.w.cl)
	r.withhold(4)
	r.waitFor("the wait for the block", func() bool { return filterCalls() == 1 && r.waits() })
	if h := r.w.SyncedTo().Height; h != 0 {
		t.Errorf("height %d while the scan waits, want 0", h)
	}
	r.endsWait("the rescan to start", func() {
		if err := r.w.RescanAsync(); err != nil {
			t.Error(err)
		}
	})
	r.serve(r.w.cl)
	r.waitFor("the rescan", func() bool { return r.height(later) == 4 && r.w.SyncedTo().Height == 5 })
	r.checkSum(tCoins*1e8 + 1000 + 2000 + 3e7 + 4e7)
}

// endsWait wants f to end while the wallet waits for a block that nobody has.
func (r *tKeptRig) endsWait(what string, f func()) {
	r.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		r.w.cl.Stop() // ends the wait, or the test would hang
		<-done
		r.Fatalf("waited 10 s for %s", what)
	}
}

// waits is whether the chain service asks for a block.
func (r *tKeptRig) waits() bool {
	var b strings.Builder
	pprof.Lookup("goroutine").WriteTo(&b, 2)
	return strings.Contains(b.String(), "(*ChainService).GetBlock(")
}

// TestStopEndsWait stops a wallet that waits for a block with no peer there, moves
// its files, and opens them again.
func TestStopEndsWait(t *testing.T) {
	r := newKeptRig(t, tNever)
	later := tPay(wire.NewTxOut(4e7, payTo(t, r.addr)))
	r.w.Stop()
	r.mine(later)
	r.start()
	r.serve(r.w.cl)
	r.withhold(2)
	r.waitFor("the wait for the block", r.waits)
	if h := r.w.SyncedTo().Height; h != 1 {
		t.Errorf("height %d while the scan waits, want 1", h)
	}
	r.endsWait("the stop", r.w.Stop)
	r.waitFor("the end of the call left behind", func() bool { return filterCalls() == 0 })
	r.checkClosed()
	r.start()
	r.serve(r.w.cl)
	r.waitFor("the block", func() bool { return r.height(later) == 2 })
	r.checkSum(tCoins*1e8 + 4e7)
}

// checkClosed wants the stopped wallet's database closed and moves its files.
func (r *tKeptRig) checkClosed() {
	r.Helper()
	db, err := walletdb.Open("bdb", filepath.Join(r.dir, wallet.WalletDBName), true, time.Second)
	if err != nil {
		r.Fatalf("the wallet's database is still open: %v", err)
	}
	db.Close()
	moved := filepath.Join(r.TempDir(), "moved")
	if err := os.Rename(r.dir, moved); err != nil {
		r.Fatal(err)
	}
	r.dir = moved
}

// TestFailedStartClosesFiles makes a start fail after the wallet's database is open.
func TestFailedStartClosesFiles(t *testing.T) {
	r := newKeptRig(t, tNever)
	r.w.Stop()
	path := func(name string) string { return filepath.Join(r.dir, name) }
	files := []string{neutrinoDBName, "block_headers.bin", "reg_filter_headers.bin"} // without them all it is a first start
	for _, name := range files {
		if err := os.Rename(path(name), path(name+".kept")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(path("missing/db"), path(neutrinoDBName)); err != nil { // cannot be made
		t.Fatal(err)
	}
	w := openSPVWallet(r.dir, nil, r.params, tLogger).(*btcSPVWallet)
	if _, err := w.Start(); err == nil || w.walletDB == nil {
		t.Fatalf("error %v, wallet's database %v, want an error after it is open", err, w.walletDB)
	}
	for _, name := range files {
		if err := os.Rename(path(name+".kept"), path(name)); err != nil {
			t.Fatal(err)
		}
	}
	r.checkClosed()
	runtime.KeepAlive(w) // or the garbage collector may close the file
	r.start()
	r.sync()
}

// TestCatchUpOnlyIfBehind uses an empty database, from which no address can be read.
func TestCatchUpOnlyIfBehind(t *testing.T) {
	r := &tKeptRig{T: t}
	inner := r.newDB(t.TempDir())
	defer inner.Close()
	db := &openTxDB{DB: inner, mgr: tEmptyWallet(t, &chaincfg.RegressionNetParams).Manager, log: tLogger}
	write := func() error { return walletdb.Update(db, func(walletdb.ReadWriteTx) error { return nil }) }
	if err := write(); err != nil {
		t.Fatal(err)
	}
	db.behind = true
	if err := write(); err == nil || !db.behind {
		t.Fatalf("error %v, behind %v, with the addresses not stored", err, db.behind)
	}
}

// TestFilterBlocks checks what the client's FilterBlocks gives, and whether it
// sets extends, for one block at a time.
func TestFilterBlocks(t *testing.T) {
	r := newKeptRig(t, tNever)
	b, spend := r.rawKeyBlock(true), r.spend(0, 1e7)
	r.w.Stop()
	r.mine(b.raw)
	r.mine(b.later)
	r.mine(spend)
	r.start()
	r.sync()
	db := r.w.walletDB
	db.mtx.Lock() // as in a write, but there is none
	defer db.mtx.Unlock()
	addrs := map[waddrmgr.ScopedIndex]btcutil.Address{{Scope: waddrmgr.KeyScopeBIP0084}: r.addr}
	coin := spend.TxIn[0].PreviousOutPoint
	for name, tt := range map[string]struct {
		height           int32
		req              chain.FilterBlocksRequest
		wantErr, extends bool
	}{
		"raw key, no write": {2, chain.FilterBlocksRequest{ExternalAddrs: addrs}, true, true},
		"internal address":  {3, chain.FilterBlocksRequest{InternalAddrs: addrs}, false, true},
		"spend":             {4, chain.FilterBlocksRequest{WatchedOutPoints: map[wire.OutPoint]btcutil.Address{coin: r.addr}}, false, false},
		"no address":        {4, chain.FilterBlocksRequest{WatchedOutPoints: map[wire.OutPoint]btcutil.Address{coin: nil}}, true, false},
	} {
		db.extends = false
		tt.req.Blocks = []wtxmgr.BlockMeta{{Block: wtxmgr.Block{Hash: r.blocks[tt.height-1].BlockHash(), Height: tt.height}}}
		resp, err := r.w.chainClient.FilterBlocks(&tt.req)
		if (err != nil) != tt.wantErr || (resp == nil) != tt.wantErr || db.extends != tt.extends {
			t.Errorf("%s: response %v, error %v, extends %v", name, resp, err, db.extends)
		}
	}
}

// tNoStart is a chain service that does not start.
type tNoStart struct {
	chain.NeutrinoChainService
	err error
}

func (cs *tNoStart) Start() error { return cs.err }

func TestClientStartFails(t *testing.T) {
	cs := &tNoStart{err: errors.New("test")}
	c := &stoppableClient{NeutrinoClient: &chain.NeutrinoClient{CS: cs}}
	if err := c.Start(); !errors.Is(err, cs.err) {
		t.Fatalf("error %v, want %v", err, cs.err)
	}
}

func TestClientStartedTwice(t *testing.T) {
	r := newKeptRig(t, tNever)
	notes := r.w.chainClient.Notifications()
	if err := r.w.chainClient.Start(); err != nil {
		t.Fatal(err)
	}
	if r.w.chainClient.Notifications() != notes {
		t.Fatal("a second start replaced the notifications")
	}
}

// TestBalanceLeavesOutUnspendable checks that the balance is what can fund, with an
// output that the wallet lists as not spendable.
func TestBalanceLeavesOutUnspendable(t *testing.T) {
	r := newKeptRig(t, tNever)
	p2sh, err := btcutil.NewAddressScriptHashFromHash(r.addr.ScriptAddress(), r.params)
	if err != nil {
		t.Fatal(err)
	}
	tx := tPay(wire.NewTxOut(5e7, payTo(t, p2sh)), wire.NewTxOut(3e7, payTo(t, r.addr)))
	r.w.Stop()
	r.mine(tx)
	r.start()
	r.serve(r.w.cl)
	r.waitFor("the block", func() bool { return r.height(tx) == 2 })
	r.checkSum(tCoins*1e8 + 8e7) // the wallet itself counts it

	w := &spvWallet{wallet: r.w, acctName: "default", log: tLogger, chainParams: r.params}
	bals, err := w.Balances()
	if err != nil {
		t.Fatal(err)
	}
	unspents, err := w.ListUnspent()
	if err != nil {
		t.Fatal(err)
	}
	_, _, funds, err := ConvertUnspent(0, unspents, r.params)
	if err != nil {
		t.Fatal(err)
	}
	if want := uint64(tCoins*1e8 + 3e7); funds != want || toSatoshi(bals.Mine.Trusted) != want {
		t.Fatalf("balance %d and funds %d, want %d", toSatoshi(bals.Mine.Trusted), funds, want)
	}
}
