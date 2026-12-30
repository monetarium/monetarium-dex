//go:build !spvlive && !harness

package ltc

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"decred.org/dcrdex/dex/encode"
	dexltc "decred.org/dcrdex/dex/networks/ltc"
	"github.com/btcsuite/btcd/btcutil"
	btcchainhash "github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/dcrlabs/ltcwallet/chain"
	"github.com/dcrlabs/ltcwallet/spv/headerfs"
	"github.com/dcrlabs/ltcwallet/waddrmgr"
	"github.com/dcrlabs/ltcwallet/wallet"
	"github.com/dcrlabs/ltcwallet/walletdb"
	"github.com/dcrlabs/ltcwallet/wtxmgr"
	"github.com/ltcsuite/ltcd/chaincfg/chainhash"
	"github.com/ltcsuite/ltcd/ltcutil"
	"github.com/ltcsuite/ltcd/txscript"
	"github.com/ltcsuite/ltcd/wire"
)

// tRawKeyBlock is a block with an output that pays the wallet's raw public key.
type tRawKeyBlock struct {
	before, raw, after, spend, later *wire.MsgTx // later is in the next block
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
	sameHash, err := ltcutil.NewAddressPubKeyHash(r.addr.ScriptAddress(), r.params)
	if err != nil {
		r.Fatal(err)
	}
	foreign, err := ltcutil.NewAddressWitnessPubKeyHash(encode.RandomBytes(20), r.params)
	if err != nil {
		r.Fatal(err)
	}
	spend := wire.NewMsgTx(2) // of a coin of the wallet, to a raw key
	coins := r.coins.TxHash()
	spend.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&coins, 1), nil, nil))
	spend.AddTxOut(wire.NewTxOut(3000, script))
	return &tRawKeyBlock{
		before: tPay(wire.NewTxOut(6e7, payTo(r.T, foreign)), wire.NewTxOut(2e7, pay)),
		raw:    tPay(wire.NewTxOut(5000, script), wire.NewTxOut(1000, pay), wire.NewTxOut(2000, payTo(r.T, sameHash))),
		after:  tPay(wire.NewTxOut(3e7, pay)),
		spend:  spend,
		later:  tPay(wire.NewTxOut(4e7, pay)),
	}
}

// check waits for the last block and wants all of b in the wallet.
func (b *tRawKeyBlock) check(r *tKeptRig) {
	r.Helper()
	tip := int32(len(r.blocks))
	r.waitFor("the last block", func() bool { return r.height(b.later) == tip && r.w.SyncedTo().Height == tip })
	for name, tx := range map[string]*wire.MsgTx{"before": b.before, "raw": b.raw, "after": b.after, "spend": b.spend} {
		if h := r.height(tx); h != tip-1 {
			r.Errorf("transaction %q at height %d, want %d", name, h, tip-1)
		}
	}
	r.checkSum(tCoins*1e8 - 1e8 + 2e7 + 1000 + 2000 + 3e7 + 4e7)
	hash := btcchainhash.Hash(b.raw.TxHash())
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
		err := r.w.Wallet.Rescan([]ltcutil.Address{r.addr}, []wtxmgr.Credit{{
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
// height must go back, the next write must store the addresses, and the wallet must
// unlock in between.
func TestFailedWrite(t *testing.T) {
	t.Run("write", func(t *testing.T) { tFailWrite(t, false) })
	t.Run("commit", func(t *testing.T) { tFailWrite(t, true) })
}

func tFailWrite(t *testing.T, inCommit bool) {
	r := newKeptRig(t, tNever)
	// A wrapper of its own, as the wallet reads the other one meanwhile.
	db, failure := &openTxDB{DB: r.w.walletDB.DB, mgr: r.w.Manager, log: tLogger}, errors.New("test")
	scope, err := r.w.Manager.FetchScopedKeyManager(waddrmgr.KeyScopeBIP0084WithBitcoinCoinID)
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string, wantHeight int32, wantAddrs uint32) {
		t.Helper()
		err := walletdb.View(db, func(tx walletdb.ReadTx) error {
			stored, err := waddrmgr.Open(tx.ReadBucket(waddrmgrNamespace), []byte(wallet.InsecurePubPassphrase), r.params)
			if err != nil {
				return err
			}
			defer stored.Close()
			s, err := stored.FetchScopedKeyManager(scope.Scope())
			if err != nil {
				return err
			}
			p, err := s.AccountProperties(tx.ReadBucket(waddrmgrNamespace), 0)
			if err != nil {
				return err
			}
			if h := r.w.Manager.SyncedTo().Height; h != wantHeight || p.ExternalKeyCount != wantAddrs {
				t.Errorf("%s: height %d and %d addresses, want %d and %d", when, h, p.ExternalKeyCount, wantHeight, wantAddrs)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	height := r.w.Manager.SyncedTo().Height
	check("before", height, 1)

	db.recovering.Store(true)
	if err := walletdb.Update(db, func(walletdb.ReadWriteTx) error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("error %v, want %v", err, failure)
	}
	if db.behind { // the next write would derive the keys again for nothing
		t.Error("behind after a write without new addresses")
	}
	inner := db.DB
	if inCommit {
		db.DB = &tNoCommitDB{inner, failure}
	}
	err = walletdb.Update(db, func(tx walletdb.ReadWriteTx) error {
		db.extends = true // as FilterBlocks
		ns := tx.ReadWriteBucket(waddrmgrNamespace)
		if err := scope.ExtendExternalAddresses(ns, 0, 5); err != nil {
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
	check("after the failure", height, 1)
	if err := r.w.Unlock([]byte("pass"), nil); err != nil {
		t.Fatal(err)
	}
	if err := walletdb.Update(db, func(walletdb.ReadWriteTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	check("after the next write", height, 6)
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
	w := openSPVWallet(r.dir, nil, dexltc.RegressionNetParams, tLogger).(*ltcSPVWallet)
	w.chainParams = r.params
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
