// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package ltc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex"
	dexltc "decred.org/dcrdex/dex/networks/ltc"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/gcs"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btclog"
	"github.com/btcsuite/btcwallet/waddrmgr"
	btcwallet "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/dcrlabs/ltcwallet/chain"
	neutrino "github.com/dcrlabs/ltcwallet/spv"
	ltcheaderfs "github.com/dcrlabs/ltcwallet/spv/headerfs"
	"github.com/dcrlabs/ltcwallet/spv/pushtx"
	ltcwaddrmgr "github.com/dcrlabs/ltcwallet/waddrmgr"
	"github.com/dcrlabs/ltcwallet/wallet"
	"github.com/dcrlabs/ltcwallet/wallet/txauthor"
	"github.com/dcrlabs/ltcwallet/walletdb"
	_ "github.com/dcrlabs/ltcwallet/walletdb/bdb"
	ltcwtxmgr "github.com/dcrlabs/ltcwallet/wtxmgr"
	"github.com/decred/slog"
	btcneutrino "github.com/lightninglabs/neutrino"
	"github.com/lightninglabs/neutrino/headerfs"
	ltcchaincfg "github.com/ltcsuite/ltcd/chaincfg"
	ltcchainhash "github.com/ltcsuite/ltcd/chaincfg/chainhash"
	"github.com/ltcsuite/ltcd/ltcutil"
	ltctxscript "github.com/ltcsuite/ltcd/txscript"
	ltcwire "github.com/ltcsuite/ltcd/wire"
)

const (
	DefaultM       uint64 = 784931 // From ltcutil. Used for gcs filters.
	logDirName            = "logs"
	neutrinoDBName        = "neutrino.db"
	defaultAcctNum        = 0
	dbTimeout             = 20 * time.Second
)

// keySearchGap is how many addresses past the last one known to the wallet
// PrivKeyForAddress tries. A variable for the tests.
var keySearchGap uint32 = 2000

var (
	waddrmgrNamespace = []byte("waddrmgr")
	wtxmgrNamespace   = []byte("wtxmgr")

	// Snapshot of valid peers. 10 May 2024
	testnet4Seeds = []string{
		"13.200.66.216:19335",
		"208.91.111.150:18333",
		"92.244.111.167:19335",
		"164.92.171.95:8333",
		"204.16.244.114:18333",
		"34.227.13.195:19335",
		"18.192.56.149:18333",
	}
)

// ltcSPVWallet is an implementation of btc.BTCWallet that runs a native
// Litecoin SPV Wallet. ltcSPVWallet mostly just translates types from the
// btcsuite types to ltcsuite and vice-versa. Startup and shutdown are notable
// exceptions, and have some critical code that needed to be duplicated (in
// order to avoid interface hell).
type ltcSPVWallet struct {
	// This section is populated in openSPVWallet.
	dir         string
	chainParams *ltcchaincfg.Params
	btcParams   *chaincfg.Params
	log         dex.Logger

	// This section is populated in Start.
	*wallet.Wallet
	chainClient *stoppableClient
	cl          *neutrino.ChainService
	headers     *stoppableHeaders // cl.BlockHeaders
	loader      *wallet.Loader
	walletDB    *openTxDB
	neutrinoDB  walletdb.DB

	peerManager *btc.SPVPeerManager
}

var _ btc.BTCWallet = (*ltcSPVWallet)(nil)

// errStopping is what a stopped stoppableHeaders gives for a header by height.
var errStopping = errors.New("wallet is stopping")

// stoppableHeaders is the LTC version of btc's type of the same name; the
// comment there says what it is for.
type stoppableHeaders struct {
	ltcheaderfs.BlockHeaderStore
	stopped atomic.Bool
}

// FetchHeaderByHeight gives the store's header, or errStopping once stopped.
func (h *stoppableHeaders) FetchHeaderByHeight(height uint32) (*ltcwire.BlockHeader, error) {
	if h.stopped.Load() {
		return nil, errStopping
	}
	return h.BlockHeaderStore.FetchHeaderByHeight(height)
}

// stoppableClient is the LTC version of btc's type of the same name; the
// comment there says what it is for.
type stoppableClient struct {
	*chain.NeutrinoClient
	headers   *stoppableHeaders
	mtx       sync.Mutex
	early     []ltcutil.Address // requested since the last rescan
	rescanned bool              // a rescan has started
	wallet    *wallet.Wallet
	db        *openTxDB // the wallet's
	log       dex.Logger

	notesMtx sync.Mutex
	notesIn  <-chan any      // the client's
	notes    chan any        // what Notifications gives
	ctx      context.Context // from Start until end
	end      context.CancelFunc
}

// openTxDB is a database that shows its open write transaction. A write that fails is
// rolled back, but what the wallet has in memory is not. In a recovery the height
// then goes back too, and the next write stores the addresses.
type openTxDB struct {
	walletdb.DB
	recovering atomic.Bool                            // from the client's start until the recovery is done
	stored     atomic.Pointer[ltcwaddrmgr.BlockStamp] // the synced height before a recovery's Update that runs
	log        dex.Logger

	mtx     sync.Mutex           // held by an Update
	tx      walletdb.ReadWriteTx // of the Update that runs, for code that it calls
	mgr     *ltcwaddrmgr.Manager // set once the wallet is open
	extends bool                 // the Update that runs may give mgr addresses at once, not at its commit
	behind  bool                 // the database lacks addresses that mgr has
}

func (db *openTxDB) Update(f func(walletdb.ReadWriteTx) error, reset func()) error {
	db.mtx.Lock()
	defer db.mtx.Unlock()
	if db.mgr == nil {
		return db.DB.Update(f, reset)
	}
	synced := db.mgr.SyncedTo()
	if db.recovering.Load() {
		db.stored.Store(&synced)
		defer db.stored.Store(nil)
	}
	err := db.DB.Update(func(tx walletdb.ReadWriteTx) error {
		db.tx = tx
		defer func() { db.tx = nil }()
		db.extends = false
		if db.behind {
			if err := db.catchUp(tx.ReadWriteBucket(waddrmgrNamespace)); err != nil {
				return fmt.Errorf("error storing the addresses of a failed write: %w", err)
			}
		}
		return f(tx)
	}, reset)
	if err == nil {
		db.behind = false
	} else if db.recovering.Load() {
		db.behind = db.behind || db.extends
		db.putBack(&synced)
	}
	return err
}

// catchUp stores the addresses that only the wallet's memory has. A second manager
// does it, as the wallet's own takes them for stored and Unlock needs its cache.
func (db *openTxDB) catchUp(ns walletdb.ReadWriteBucket) error {
	stored, err := ltcwaddrmgr.Open(ns, []byte(wallet.InsecurePubPassphrase), db.mgr.ChainParams())
	if err != nil {
		return err
	}
	defer stored.Close()
	const acct = ltcwaddrmgr.DefaultAccountNum // the only one that a recovery extends
	for _, scope := range db.mgr.ActiveScopedKeyManagers() {
		have, err := scope.AccountProperties(ns, acct)
		if err != nil {
			return err
		}
		to, err := stored.FetchScopedKeyManager(scope.Scope())
		if err != nil {
			return err
		}
		if n := have.ExternalKeyCount; n > 0 {
			if err := to.ExtendExternalAddresses(ns, acct, n-1); err != nil {
				return err
			}
		}
		if n := have.InternalKeyCount; n > 0 {
			if err := to.ExtendInternalAddresses(ns, acct, n-1); err != nil {
				return err
			}
		}
	}
	return nil
}

// putBack sets the height in the wallet's memory, in a write that is rolled back.
func (db *openTxDB) putBack(synced *ltcwaddrmgr.BlockStamp) {
	done := errors.New("done")
	err := db.DB.Update(func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket(waddrmgrNamespace)
		// With a birthday block, SetSyncedTo wants the block before, which the first
		// block of a restored wallet does not have.
		if err := ltcwaddrmgr.DeleteBirthdayBlock(ns); err != nil {
			return err
		}
		if err := db.mgr.SetSyncedTo(ns, synced); err != nil {
			return err
		}
		return done
	}, func() {})
	if !errors.Is(err, done) {
		db.log.Errorf("error putting the wallet's synced height back to %d: %v", synced.Height, err)
	}
}

// paysRawKey is whether the script is a P2PK or a bare multisig.
func paysRawKey(pkScript []byte) bool {
	class := ltctxscript.GetScriptClass(pkScript)
	return class == ltctxscript.PubKeyTy || class == ltctxscript.MultiSigTy
}

// Start is the client's Start, also for Notifications.
func (c *stoppableClient) Start() error {
	if err := c.NeutrinoClient.Start(); err != nil {
		return err
	}
	c.notesMtx.Lock()
	defer c.notesMtx.Unlock()
	in := c.NeutrinoClient.Notifications()
	if in == c.notesIn {
		return nil // was started already
	}
	c.db.recovering.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan any)
	c.notesIn, c.notes, c.ctx, c.end = in, out, ctx, cancel
	go func() {
		defer close(out)
		for {
			select {
			case n, ok := <-in:
				if !ok {
					return
				}
				if block, is := n.(chain.FilteredBlockConnected); is {
					hideRawKeys(block.RelevantTxs)
				}
				select {
				case out <- n:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return nil
}

// stopping ends Start's goroutine and a FilterBlocks that waits, until the next Start.
// The wallet waits for a FilterBlocks before it stops the client, and without peers
// that one waits for good.
func (c *stoppableClient) stopping() {
	c.notesMtx.Lock()
	defer c.notesMtx.Unlock()
	if c.end != nil {
		c.end()
	}
}

// Notifications is the client's Notifications, with a block's transactions as the
// wallet can take them.
func (c *stoppableClient) Notifications() <-chan any {
	c.notesMtx.Lock()
	defer c.notesMtx.Unlock()
	return c.notes
}

// hideRawKeys empties the scripts that pay a raw public key, so that the wallet reads
// the transaction by its other outputs and its inputs. It stores SerializedTx, which
// stays whole.
func hideRawKeys(recs []*ltcwtxmgr.TxRecord) {
	for _, rec := range recs {
		outs := slices.Clone(rec.MsgTx.TxOut) // the block cache has these too
		for i, out := range outs {
			if paysRawKey(out.PkScript) {
				outs[i] = ltcwire.NewTxOut(out.Value, nil)
			}
		}
		rec.MsgTx.TxOut = outs
	}
}

// Rescan is the client's Rescan, also for the addresses requested since the last
// one and the coins of pending transactions, one at a time with NotifyReceived.
func (c *stoppableClient) Rescan(start *ltcchainhash.Hash, addrs []ltcutil.Address, ops map[ltcwire.OutPoint]ltcutil.Address) error {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	ops, err := c.withPendingCoins(ops)
	if err != nil {
		return err
	}
	if err := c.NeutrinoClient.Rescan(start, slices.Concat(addrs, c.early), ops); err != nil {
		return err
	}
	c.early, c.rescanned = nil, true
	c.db.recovering.Store(false) // the wallet asks for this after its recovery
	return nil
}

// NotifyReceived keeps the addresses for the next rescan. If one has started, it
// is also the client's NotifyReceived. Once stopped it does nothing.
func (c *stoppableClient) NotifyReceived(addrs []ltcutil.Address) error {
	c.mtx.Lock()
	defer c.mtx.Unlock()
	if c.headers.stopped.Load() {
		return nil
	}
	c.early = append(c.early, addrs...)
	if !c.rescanned {
		return nil
	}
	return c.NeutrinoClient.NotifyReceived(addrs)
}

// NotifyBlocks does nothing. The comment on btc's says why.
func (c *stoppableClient) NotifyBlocks() error { return nil }

// FilterBlocks is the LTC version of btc's.
func (c *stoppableClient) FilterBlocks(req *chain.FilterBlocksRequest) (*chain.FilterBlocksResponse, error) {
	ops, err := c.withPendingCoins(req.WatchedOutPoints)
	if err != nil {
		return nil, err
	}
	withPending := *req
	withPending.WatchedOutPoints = ops
	resp, err := c.filterBlocks(&withPending)
	if err != nil || resp == nil {
		return nil, err
	}
	if len(resp.FoundExternalAddrs)+len(resp.FoundInternalAddrs) > 0 {
		c.db.extends = true
	}
	if slices.ContainsFunc(resp.RelevantTxns, func(tx *ltcwire.MsgTx) bool {
		return slices.ContainsFunc(tx.TxOut, func(out *ltcwire.TxOut) bool { return paysRawKey(out.PkScript) })
	}) {
		if err := c.store(req, resp); err != nil {
			return nil, fmt.Errorf("error storing the transactions of block %d: %w", resp.BlockMeta.Height, err)
		}
	}
	return resp, nil
}

// filterBlocks is the client's FilterBlocks, or errStopping once stopping. The call
// left behind ends with its block or with the chain service.
func (c *stoppableClient) filterBlocks(req *chain.FilterBlocksRequest) (*chain.FilterBlocksResponse, error) {
	c.notesMtx.Lock()
	ctx := c.ctx
	c.notesMtx.Unlock()
	type result struct {
		resp *chain.FilterBlocksResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := c.NeutrinoClient.FilterBlocks(req)
		done <- result{resp, err}
	}()
	select {
	case r := <-done:
		return r.resp, r.err
	case <-ctx.Done():
		return nil, errStopping
	}
}

// store puts the found transactions of a block in the wallet's database, in the
// write that the wallet has open. The wallet does nothing more for one that is
// there, so it does not come to the outputs that pay a raw public key.
func (c *stoppableClient) store(req *chain.FilterBlocksRequest, resp *chain.FilterBlocksResponse) error {
	if c.db.tx == nil {
		return errors.New("the wallet has no open write")
	}
	change := make(map[string]bool, len(req.InternalAddrs))
	for _, addr := range req.InternalAddrs {
		change[addr.String()] = true
	}
	txNs, addrNs := c.db.tx.ReadWriteBucket(wtxmgrNamespace), c.db.tx.ReadBucket(waddrmgrNamespace)
	for _, tx := range resp.RelevantTxns {
		rec, err := ltcwtxmgr.NewTxRecordFromMsgTx(tx, resp.BlockMeta.Time)
		if err != nil {
			return err
		}
		if exists, err := c.wallet.TxStore.InsertTxCheckIfExists(txNs, rec, &resp.BlockMeta); err != nil {
			return err
		} else if exists {
			continue
		}
		for i, out := range tx.TxOut {
			_, addrs, _, err := ltctxscript.ExtractPkScriptAddrs(out.PkScript, c.wallet.ChainParams())
			if err != nil || len(addrs) != 1 || paysRawKey(out.PkScript) {
				continue
			}
			// A restored wallet does not have the address yet.
			_, found := resp.FoundOutPoints[ltcwire.OutPoint{Hash: rec.Hash, Index: uint32(i)}]
			internal := change[addrs[0].String()]
			if !found {
				ma, err := c.wallet.Manager.Address(addrNs, addrs[0])
				if ltcwaddrmgr.IsError(err, ltcwaddrmgr.ErrAddressNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				internal = ma.Internal()
			}
			if err := c.wallet.TxStore.AddCredit(txNs, rec, &resp.BlockMeta, uint32(i), internal); err != nil {
				return err
			}
		}
	}
	return nil
}

// withPendingCoins is the LTC version of btc's.
func (c *stoppableClient) withPendingCoins(ops map[ltcwire.OutPoint]ltcutil.Address) (map[ltcwire.OutPoint]ltcutil.Address, error) {
	all := make(map[ltcwire.OutPoint]ltcutil.Address, len(ops))
	maps.Copy(all, ops)
	pending, err := c.pending()
	if err != nil {
		return nil, fmt.Errorf("error reading the pending transactions: %w", err)
	}
	for _, tx := range pending {
		for _, debit := range tx.Debits {
			op := tx.MsgTx.TxIn[debit.Index].PreviousOutPoint
			parent, err := wallet.UnstableAPI(c.wallet).TxDetails(&op.Hash)
			if err != nil || parent == nil {
				return nil, fmt.Errorf("error reading %s, which %s spends: %v", op, tx.Hash, err)
			}
			_, addrs, _, err := ltctxscript.ExtractPkScriptAddrs(parent.MsgTx.TxOut[op.Index].PkScript, c.wallet.ChainParams())
			if err != nil || len(addrs) != 1 {
				return nil, fmt.Errorf("%d addresses of %s, which %s spends, error %v", len(addrs), op, tx.Hash, err)
			}
			all[op] = addrs[0]
		}
		for _, in := range tx.MsgTx.TxIn {
			if !btc.SpendsDEXScript(in.Witness) {
				continue
			}
			addr, err := ltcutil.NewAddressWitnessScriptHash(ltcchainhash.HashB(in.Witness[len(in.Witness)-1]), c.wallet.ChainParams())
			if err != nil {
				return nil, fmt.Errorf("no address of the contract that %s spends: %w", tx.Hash, err)
			}
			all[in.PreviousOutPoint] = addr
		}
	}
	return all, nil
}

// pending is the LTC version of btc's.
func (c *stoppableClient) pending() (txs []ltcwtxmgr.TxDetails, err error) {
	err = wallet.UnstableAPI(c.wallet).RangeTransactions(-1, -1, func(details []ltcwtxmgr.TxDetails) (bool, error) {
		txs = details
		return true, nil // not those in blocks
	})
	return txs, err
}

// LabelSwap is the LTC version of btc's.
func (w *ltcSPVWallet) LabelSwap(txHash *chainhash.Hash, until time.Time) error {
	return walletdb.Update(w.Database(), func(tx walletdb.ReadWriteTx) error {
		return w.TxStore.PutTxLabel(tx.ReadWriteBucket(wtxmgrNamespace), ltcchainhash.Hash(*txHash), btc.SwapLabel(until))
	})
}

// SendRawTransaction is the LTC version of btc's.
func (c *stoppableClient) SendRawTransaction(tx *ltcwire.MsgTx, allowHighFees bool) (*ltcchainhash.Hash, error) {
	hash := tx.TxHash()
	details, dbErr := wallet.UnstableAPI(c.wallet).TxDetails(&hash)
	if dbErr != nil && slices.ContainsFunc(tx.TxOut, func(out *ltcwire.TxOut) bool { return ltctxscript.IsPayToWitnessScriptHash(out.PkScript) }) {
		c.log.Errorf("Transaction %s, which may be a late swap, is not sent: %v", hash, dbErr)
		return &hash, nil
	}
	if details != nil && btc.LateSwap(details.Label, 0) {
		if btc.LateSwap(details.Label, btc.MempoolExpiry) && deletable(details) {
			return nil, fmt.Errorf("swap %s is out of time", hash)
		}
		c.log.Infof("Swap %s is not sent again after its lock time", hash)
		return &hash, nil
	}
	txHash, err := c.NeutrinoClient.SendRawTransaction(tx, allowHighFees)
	if err == nil {
		return txHash, nil
	}
	details, dbErr = wallet.UnstableAPI(c.wallet).TxDetails(&hash)
	if dbErr == nil && (details == nil || deletable(details)) {
		return nil, err
	}
	c.log.Warnf("Transaction %s stays pending: %.200q", hash, err)
	return &hash, nil
}

// deletable is the LTC version of btc's.
func deletable(tx *ltcwtxmgr.TxDetails) bool {
	return tx.Block.Height < 0 && (len(tx.Debits) == 0 && tx.MsgTx.LockTime == 0 || btc.LateSwap(tx.Label, 0)) &&
		!slices.ContainsFunc(tx.Credits, func(c ltcwtxmgr.CreditRecord) bool { return c.Spent })
}

// Variables for the tests, as in btc.
var (
	resendInterval        = pushtx.DefaultRebroadcastInterval
	recoveryWindow uint32 = 250
)

// resendPending is the LTC version of btc's.
func (c *stoppableClient) resendPending(interval time.Duration) {
	var last ltcchainhash.Hash
	for {
		time.Sleep(interval)
		if c.headers.stopped.Load() {
			return
		}
		tx := c.nextPending(last)
		if tx == nil {
			continue
		}
		last = tx.TxHash()
		if _, err := c.NeutrinoClient.SendRawTransaction(tx, false); err != nil {
			c.log.Warnf("Pending transaction %s was not taken, and will be sent again: %.200q", last, err)
		}
	}
}

// nextPending is the LTC version of btc's.
func (c *stoppableClient) nextPending(after ltcchainhash.Hash) (next *ltcwire.MsgTx) {
	c.mtx.Lock()
	rescanned := c.rescanned
	c.mtx.Unlock()
	if !rescanned {
		return nil
	}
	pending, err := c.pending()
	if err != nil {
		c.log.Errorf("Error reading the pending transactions: %v", err)
	}
	for i := range pending {
		tx := &pending[i]
		if len(tx.Debits) == 0 && !btc.SpendsDEXScript(tx.MsgTx.TxIn[0].Witness) {
			continue // only pays the wallet
		}
		if btc.LateSwap(tx.Label, 0) {
			continue
		}
		if bytes.Compare(tx.Hash[:], after[:]) > 0 {
			return &tx.MsgTx
		}
		if next == nil {
			next = &tx.MsgTx
		}
	}
	return next
}

// openSPVWallet creates a ltcSPVWallet, but does not Start.
func openSPVWallet(dir string, cfg *btc.WalletConfig, btcParams *chaincfg.Params, log dex.Logger) btc.BTCWallet {
	var ltcParams *ltcchaincfg.Params
	switch btcParams.Name {
	case dexltc.MainNetParams.Name:
		ltcParams = &ltcchaincfg.MainNetParams
	case dexltc.TestNet4Params.Name:
		ltcParams = &ltcchaincfg.TestNet4Params
	case dexltc.RegressionNetParams.Name:
		ltcParams = &ltcchaincfg.RegressionNetParams
	}
	w := &ltcSPVWallet{
		dir:         dir,
		chainParams: ltcParams,
		btcParams:   btcParams,
		log:         log,
	}
	return w
}

// createSPVWallet creates a new SPV wallet.
func createSPVWallet(privPass []byte, seed []byte, bday time.Time, walletDir string, log dex.Logger, extIdx, intIdx uint32, net *ltcchaincfg.Params) error {
	if err := logNeutrino(walletDir, log); err != nil {
		return fmt.Errorf("error initializing dcrwallet+neutrino logging: %w", err)
	}
	defer func() {
		if err := neutrinoLog.Close(); err != nil {
			log.Errorf("error closing neutrino log: %v", err)
		}
	}()

	// timeout and recoverWindow arguments borrowed from btcwallet directly.
	loader := wallet.NewLoader(net, walletDir, true, dbTimeout, recoveryWindow)

	pubPass := []byte(wallet.InsecurePubPassphrase)

	btcw, err := loader.CreateNewWallet(pubPass, privPass, seed, bday)
	if err != nil {
		return fmt.Errorf("CreateNewWallet error: %w", err)
	}

	errCloser := dex.NewErrorCloser()
	defer errCloser.Done(log)
	errCloser.Add(loader.UnloadWallet)

	if extIdx > 0 || intIdx > 0 {
		err = extendAddresses(extIdx, intIdx, btcw)
		if err != nil {
			return fmt.Errorf("failed to set starting address indexes: %w", err)
		}
	}

	// The chain service DB
	neutrinoDBPath := filepath.Join(walletDir, neutrinoDBName)
	db, err := walletdb.Create("bdb", neutrinoDBPath, true, dbTimeout)
	if err != nil {
		return fmt.Errorf("unable to create neutrino db at %q: %w", neutrinoDBPath, err)
	}
	if err = db.Close(); err != nil {
		return fmt.Errorf("error closing newly created wallet database: %w", err)
	}

	if err := loader.UnloadWallet(); err != nil {
		return fmt.Errorf("error unloading wallet: %w", err)
	}

	errCloser.Success()
	return nil
}

// walletParams works around a bug in ltcwallet that doesn't recognize
// wire.TestNet4 in (*ScopedKeyManager).cloneKeyWithVersion which is called from
// AccountProperties. Only do this for the *wallet.Wallet, not the
// *neutrino.ChainService.
func (w *ltcSPVWallet) walletParams() *ltcchaincfg.Params {
	if w.chainParams.Name != ltcchaincfg.TestNet4Params.Name {
		return w.chainParams
	}
	spoofParams := *w.chainParams
	spoofParams.Net = ltcwire.TestNet4
	return &spoofParams
}

// Start initializes the *ltcwallet.Wallet and its supporting players and starts
// syncing.
func (w *ltcSPVWallet) Start() (btc.SPVService, error) {
	if err := logNeutrino(w.dir, w.log); err != nil {
		return nil, fmt.Errorf("error initializing dcrwallet+neutrino logging: %v", err)
	}
	errCloser := dex.NewErrorCloser()
	defer errCloser.Done(w.log)
	errCloser.Add(neutrinoLog.Close)

	// recoverWindow arguments borrowed from ltcwallet directly.

	walletExists := wallet.NewLoader(w.walletParams(), w.dir, true, dbTimeout, recoveryWindow).WalletExists
	exists, err := walletExists()
	if err != nil {
		return nil, fmt.Errorf("error verifying wallet existence: %v", err)
	}
	if !exists {
		return nil, errors.New("wallet not found")
	}
	if err := btc.CheckSPVFiles(w.dir, dbTimeout); err != nil {
		return nil, err
	}

	w.log.Debug("Starting native LTC wallet...")
	db, err := walletdb.Open("bdb", filepath.Join(w.dir, wallet.WalletDBName), true, dbTimeout)
	if err != nil {
		return nil, fmt.Errorf("couldn't open the wallet's database: %w", err)
	}
	w.walletDB = &openTxDB{DB: db, log: w.log}
	errCloser.Add(w.walletDB.Close)
	w.loader, err = wallet.NewLoaderWithDB(w.walletParams(), recoveryWindow, w.walletDB, walletExists)
	if err != nil {
		return nil, err
	}
	w.Wallet, err = w.loader.OpenExistingWallet([]byte(wallet.InsecurePubPassphrase), false)
	if err != nil {
		return nil, fmt.Errorf("couldn't load wallet: %w", err)
	}
	w.walletDB.mgr = w.Manager
	errCloser.Add(w.loader.UnloadWallet)

	neutrinoDBPath := filepath.Join(w.dir, neutrinoDBName)
	w.neutrinoDB, err = walletdb.Create("bdb", neutrinoDBPath, true, dbTimeout)
	if err != nil {
		return nil, fmt.Errorf("unable to create wallet db at %q: %v", neutrinoDBPath, err)
	}
	errCloser.Add(w.neutrinoDB.Close)

	w.log.Debug("Starting neutrino chain service...")
	w.cl, err = neutrino.NewChainService(neutrino.Config{
		DataDir:       w.dir,
		Database:      w.neutrinoDB,
		ChainParams:   *w.chainParams,
		PersistToDisk: true, // keep cfilter headers on disk for efficient rescanning
		// WARNING: PublishTransaction currently uses the entire duration
		// because if an external bug, but even if the resolved, a typical
		// inv/getdata round trip is ~4 seconds, so we set this so neutrino does
		// not cancel queries too readily.
		BroadcastTimeout: 6 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't create Neutrino ChainService: %v", err)
	}
	w.headers = &stoppableHeaders{BlockHeaderStore: w.cl.BlockHeaders}
	w.cl.BlockHeaders = w.headers
	errCloser.Add(w.stopChainService)

	w.chainClient = &stoppableClient{NeutrinoClient: chain.NewNeutrinoClient(w.chainParams, w.cl), headers: w.headers, wallet: w.Wallet, db: w.walletDB, log: w.log}

	var defaultPeers []string
	switch w.chainParams.Net {
	case ltcwire.TestNet4:
		defaultPeers = append([]string{"127.0.0.1:19335"}, testnet4Seeds...)
	case ltcwire.TestNet, ltcwire.SimNet: // plain "wire.TestNet" is regnet!
		defaultPeers = []string{"127.0.0.1:20585"}
	}
	peerManager := btc.NewSPVPeerManager(&spvService{w.cl}, defaultPeers, w.dir, w.log, w.chainParams.DefaultPort)
	w.peerManager = peerManager

	if err = w.chainClient.Start(); err != nil { // lazily starts connmgr
		return nil, fmt.Errorf("couldn't start Neutrino client: %v", err)
	}

	w.log.Info("Synchronizing wallet with network...")
	// SynchronizeRPC does this for a bare NeutrinoClient only; without it a
	// rescan matches filters from its start block, not from the birthday.
	w.chainClient.SetStartTime(w.Manager.Birthday())
	w.SynchronizeRPC(w.chainClient)

	errCloser.Success()

	go w.chainClient.resendPending(resendInterval)
	w.peerManager.ConnectToInitialWalletPeers()

	return &spvService{w.cl}, nil
}

func (w *ltcSPVWallet) Birthday() time.Time {
	return w.Manager.Birthday()
}

func (w *ltcSPVWallet) updateDBBirthday(bday time.Time) error {
	btcw, isLoaded := w.loader.LoadedWallet()
	if !isLoaded {
		return fmt.Errorf("wallet not loaded")
	}
	return walletdb.Update(btcw.Database(), func(dbtx walletdb.ReadWriteTx) error {
		ns := dbtx.ReadWriteBucket(waddrmgrNamespace)
		return btcw.Manager.SetBirthday(ns, bday)
	})
}

func (w *ltcSPVWallet) txDetails(txHash *ltcchainhash.Hash) (*ltcwtxmgr.TxDetails, error) {
	details, err := wallet.UnstableAPI(w.Wallet).TxDetails(txHash)
	if err != nil {
		return nil, err
	}
	if details == nil {
		return nil, btc.WalletTransactionNotFound
	}

	return details, nil
}

func (w *ltcSPVWallet) addrLTC2BTC(addr ltcutil.Address) (btcutil.Address, error) {
	return btcutil.DecodeAddress(addr.String(), w.btcParams)
}

func (w *ltcSPVWallet) addrBTC2LTC(addr btcutil.Address) (ltcutil.Address, error) {
	return ltcutil.DecodeAddress(addr.String(), w.chainParams)
}

func (w *ltcSPVWallet) PublishTransaction(btcTx *wire.MsgTx, label string) error {
	ltcTx, err := convertMsgTxToLTC(btcTx)
	if err != nil {
		return err
	}

	return w.Wallet.PublishTransaction(ltcTx, label)
}

func (w *ltcSPVWallet) CalculateAccountBalances(account uint32, confirms int32) (btcwallet.Balances, error) {
	bals, err := w.Wallet.CalculateAccountBalances(account, confirms)
	if err != nil {
		return btcwallet.Balances{}, err
	}
	return btcwallet.Balances{
		Total:          btcutil.Amount(bals.Total),
		Spendable:      btcutil.Amount(bals.Spendable),
		ImmatureReward: btcutil.Amount(bals.ImmatureReward),
	}, nil
}

func (w *ltcSPVWallet) ListSinceBlock(start, end, syncHeight int32) ([]btcjson.ListTransactionsResult, error) {
	res, err := w.Wallet.ListSinceBlock(start, end, syncHeight)
	if err != nil {
		return nil, err
	}

	btcRes := make([]btcjson.ListTransactionsResult, len(res))
	for i, r := range res {
		btcRes[i] = btcjson.ListTransactionsResult{
			Abandoned:         r.Abandoned,
			Account:           r.Account,
			Address:           r.Address,
			Amount:            r.Amount,
			BIP125Replaceable: r.BIP125Replaceable,
			BlockHash:         r.BlockHash,
			BlockHeight:       r.BlockHeight,
			BlockIndex:        r.BlockIndex,
			BlockTime:         r.BlockTime,
			Category:          r.Category,
			Confirmations:     r.Confirmations,
			Fee:               r.Fee,
			Generated:         r.Generated,
			InvolvesWatchOnly: r.InvolvesWatchOnly,
			Label:             r.Label,
			Time:              r.Time,
			TimeReceived:      r.TimeReceived,
			Trusted:           r.Trusted,
			TxID:              r.TxID,
			Vout:              r.Vout,
			WalletConflicts:   r.WalletConflicts,
			Comment:           r.Comment,
			OtherAccount:      r.OtherAccount,
		}
	}

	return btcRes, nil
}

func (w *ltcSPVWallet) GetTransactions(startBlock, endBlock int32, accountName string, cancel <-chan struct{}) (*btcwallet.GetTransactionsResult, error) {
	startID := wallet.NewBlockIdentifierFromHeight(startBlock)
	endID := wallet.NewBlockIdentifierFromHeight(endBlock)
	ltcGTR, err := w.Wallet.GetTransactions(startID, endID, accountName, cancel)
	if err != nil {
		return nil, err
	}

	convertTxs := func(txs []wallet.TransactionSummary) []btcwallet.TransactionSummary {
		transactions := make([]btcwallet.TransactionSummary, len(txs))
		for i, tx := range txs {
			txHash := chainhash.Hash(*tx.Hash)
			inputs := make([]btcwallet.TransactionSummaryInput, len(tx.MyInputs))
			for k, in := range tx.MyInputs {
				inputs[k] = btcwallet.TransactionSummaryInput{
					Index:           in.Index,
					PreviousAccount: in.PreviousAccount,
					PreviousAmount:  btcutil.Amount(in.PreviousAmount),
				}
			}
			outputs := make([]btcwallet.TransactionSummaryOutput, len(tx.MyOutputs))
			for k, out := range tx.MyOutputs {
				outputs[k] = btcwallet.TransactionSummaryOutput{
					Index:    out.Index,
					Account:  out.Account,
					Internal: out.Internal,
				}
			}
			transactions[i] = btcwallet.TransactionSummary{
				Hash:        &txHash,
				Transaction: tx.Transaction,
				MyInputs:    inputs,
				MyOutputs:   outputs,
				Fee:         btcutil.Amount(tx.Fee),
				Timestamp:   tx.Timestamp,
				Label:       tx.Label,
			}
		}
		return transactions
	}

	btcGTR := &btcwallet.GetTransactionsResult{
		MinedTransactions:   make([]btcwallet.Block, len(ltcGTR.MinedTransactions)),
		UnminedTransactions: convertTxs(ltcGTR.UnminedTransactions),
	}

	for i, block := range ltcGTR.MinedTransactions {
		blockHash := chainhash.Hash(*block.Hash)
		btcGTR.MinedTransactions[i] = btcwallet.Block{
			Hash:         &blockHash,
			Height:       block.Height,
			Timestamp:    block.Timestamp,
			Transactions: convertTxs(block.Transactions),
		}
	}

	return btcGTR, nil
}

func (w *ltcSPVWallet) ListUnspent(minconf, maxconf int32, acctName string) ([]*btcjson.ListUnspentResult, error) {
	// ltcwallet's ListUnspent takes either a list of addresses, or else returns
	// all non-locked unspent outputs for all accounts. We need to iterate the
	// results anyway to convert type.
	uns, err := w.Wallet.ListUnspent(minconf, maxconf, acctName)
	if err != nil {
		return nil, err
	}

	outs := make([]*btcjson.ListUnspentResult, len(uns))
	for i, u := range uns {
		if u.Account != acctName {
			continue
		}
		outs[i] = &btcjson.ListUnspentResult{
			TxID:          u.TxID,
			Vout:          u.Vout,
			Address:       u.Address,
			Account:       u.Account,
			ScriptPubKey:  u.ScriptPubKey,
			RedeemScript:  u.RedeemScript,
			Amount:        u.Amount,
			Confirmations: u.Confirmations,
			Spendable:     u.Spendable,
		}
	}

	return outs, nil
}

// FetchInputInfo is not actually implemented in ltcwallet. This is based on the
// btcwallet implementation. As this is used by btc.spvWallet, we really only
// need the TxOut, and to show ownership.
func (w *ltcSPVWallet) FetchInputInfo(prevOut *wire.OutPoint) (*wire.MsgTx, *wire.TxOut, *psbt.Bip32Derivation, int64, error) {

	td, err := w.txDetails((*ltcchainhash.Hash)(&prevOut.Hash))
	if err != nil {
		return nil, nil, nil, 0, err
	}

	if prevOut.Index >= uint32(len(td.TxRecord.MsgTx.TxOut)) {
		return nil, nil, nil, 0, fmt.Errorf("not enough outputs")
	}

	ltcTxOut := td.TxRecord.MsgTx.TxOut[prevOut.Index]

	// Verify we own at least one parsed address.
	_, addrs, _, err := ltctxscript.ExtractPkScriptAddrs(ltcTxOut.PkScript, w.chainParams)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	notOurs := true
	for i := 0; notOurs && i < len(addrs); i++ {
		_, err := w.Wallet.AddressInfo(addrs[i])
		notOurs = err != nil
	}
	if notOurs {
		return nil, nil, nil, 0, btcwallet.ErrNotMine
	}

	btcTxOut := &wire.TxOut{
		Value:    ltcTxOut.Value,
		PkScript: ltcTxOut.PkScript,
	}

	return nil, btcTxOut, nil, 0, nil
}

func (w *ltcSPVWallet) LockOutpoint(op wire.OutPoint) {
	w.Wallet.LockOutpoint(ltcwire.OutPoint{
		Hash:  ltcchainhash.Hash(op.Hash),
		Index: op.Index,
	})
}

func (w *ltcSPVWallet) UnlockOutpoint(op wire.OutPoint) {
	w.Wallet.UnlockOutpoint(ltcwire.OutPoint{
		Hash:  ltcchainhash.Hash(op.Hash),
		Index: op.Index,
	})
}

func (w *ltcSPVWallet) LockedOutpoints() []btcjson.TransactionInput {
	locks := w.Wallet.LockedOutpoints()
	locked := make([]btcjson.TransactionInput, len(locks))
	for i, lock := range locks {
		locked[i] = btcjson.TransactionInput{
			Txid: lock.Txid,
			Vout: lock.Vout,
		}
	}
	return locked
}

func (w *ltcSPVWallet) NewChangeAddress(account uint32, _ waddrmgr.KeyScope) (btcutil.Address, error) {
	ltcAddr, err := w.Wallet.NewChangeAddress(account, ltcwaddrmgr.KeyScopeBIP0084WithBitcoinCoinID)
	if err != nil {
		return nil, err
	}
	return w.addrLTC2BTC(ltcAddr)
}

func (w *ltcSPVWallet) NewAddress(account uint32, _ waddrmgr.KeyScope) (btcutil.Address, error) {
	ltcAddr, err := w.Wallet.NewAddress(account, ltcwaddrmgr.KeyScopeBIP0084WithBitcoinCoinID)
	if err != nil {
		return nil, err
	}
	return w.addrLTC2BTC(ltcAddr)
}

// privKeyForAddress is the wallet's PrivKeyForAddress, but also finds the key of
// an external address that a wallet made again from its seed does not have. Its
// recovery stores the addresses up to the last one paid on chain, and those
// stored while the wallet is unlocked have no private key until a restart. A
// swap contract names an address that is never paid. Nothing is stored here
// either.
func (w *ltcSPVWallet) privKeyForAddress(a ltcutil.Address) (*btcec.PrivateKey, error) {
	key, walletErr := w.Wallet.PrivKeyForAddress(a)
	// Not w.Locked(), which never returns once the wallet has stopped.
	if walletErr == nil || w.Manager.IsLocked() {
		return key, walletErr
	}
	scope := ltcwaddrmgr.KeyScopeBIP0084WithBitcoinCoinID
	mgr, err := w.Manager.FetchScopedKeyManager(scope)
	if err != nil {
		return nil, err
	}
	props, err := w.Wallet.AccountProperties(scope, defaultAcctNum)
	if err != nil {
		return nil, err
	}
	// The search needs public keys only. One private key is derived, of the match.
	branch, err := props.AccountPubKey.Derive(ltcwaddrmgr.ExternalBranch)
	if err != nil {
		return nil, err
	}
	for i := range props.ExternalKeyCount + keySearchGap {
		child, err := branch.Derive(i)
		if err != nil {
			return nil, err
		}
		pubKey, err := child.ECPubKey()
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(ltcutil.Hash160(pubKey.SerializeCompressed()), a.ScriptAddress()) {
			continue
		}
		err = walletdb.View(w.Database(), func(dbtx walletdb.ReadTx) error {
			ma, err := mgr.DeriveFromKeyPath(dbtx.ReadBucket(waddrmgrNamespace), ltcwaddrmgr.DerivationPath{
				InternalAccount: defaultAcctNum,
				Branch:          ltcwaddrmgr.ExternalBranch,
				Index:           i,
			})
			if err != nil {
				return err
			}
			pkAddr, is := ma.(ltcwaddrmgr.ManagedPubKeyAddress)
			if !is {
				return walletErr
			}
			key, err = pkAddr.PrivKey()
			return err
		})
		return key, err
	}
	return nil, walletErr
}

func (w *ltcSPVWallet) PrivKeyForAddress(a btcutil.Address) (*btcec.PrivateKey, error) {
	ltcAddr, err := w.addrBTC2LTC(a)
	if err != nil {
		return nil, err
	}

	ltcKey, err := w.privKeyForAddress(ltcAddr)
	if err != nil {
		return nil, err
	}

	priv, _ /* pub */ := btcec.PrivKeyFromBytes(ltcKey.Serialize())
	return priv, nil
}

func (w *ltcSPVWallet) SendOutputs(outputs []*wire.TxOut, _ *waddrmgr.KeyScope, account uint32, minconf int32,
	satPerKb btcutil.Amount, _ btcwallet.CoinSelectionStrategy, label string) (*wire.MsgTx, error) {

	ltcOuts := make([]*ltcwire.TxOut, len(outputs))
	for i, op := range outputs {
		ltcOuts[i] = &ltcwire.TxOut{
			Value:    op.Value,
			PkScript: op.PkScript,
		}
	}

	ltcTx, err := w.Wallet.SendOutputs(ltcOuts, &ltcwaddrmgr.KeyScopeBIP0084WithBitcoinCoinID, account,
		minconf, ltcutil.Amount(satPerKb), &wallet.RandomCoinSelector{}, label)
	if err != nil {
		return nil, err
	}

	btcTx, err := convertMsgTxToBTC(ltcTx)
	if err != nil {
		return nil, err
	}

	return btcTx, nil
}

func (w *ltcSPVWallet) HaveAddress(a btcutil.Address) (bool, error) {
	ltcAddr, err := w.addrBTC2LTC(a)
	if err != nil {
		return false, err
	}

	return w.Wallet.HaveAddress(ltcAddr)
}

func (w *ltcSPVWallet) Stop() {
	w.log.Info("Unloading wallet")
	w.headers.stopped.Store(true) // or UnloadWallet waits for a running rescan
	w.chainClient.stopping()
	if err := w.loader.UnloadWallet(); err != nil {
		w.log.Errorf("UnloadWallet error: %v", err)
	}
	if err := w.walletDB.Close(); err != nil {
		w.log.Errorf("error closing the wallet's database: %v", err)
	}
	if w.chainClient != nil {
		w.log.Trace("Stopping neutrino client chain interface")
		w.chainClient.Stop()
		w.chainClient.WaitForShutdown()
	}
	w.log.Trace("Stopping neutrino chain sync service")
	if err := w.stopChainService(); err != nil {
		w.log.Errorf("error stopping neutrino chain service: %v", err)
	}
	w.log.Trace("Stopping neutrino DB.")
	if err := w.neutrinoDB.Close(); err != nil {
		w.log.Errorf("wallet db close error: %v", err)
	}

	w.log.Info("SPV wallet closed")

	if err := neutrinoLog.Close(); err != nil {
		w.log.Errorf("error closing neutrino log: %v", err)
	}
}

func (w *ltcSPVWallet) AccountProperties(_ waddrmgr.KeyScope, acct uint32) (*waddrmgr.AccountProperties, error) {
	scope := ltcwaddrmgr.KeyScopeBIP0084WithBitcoinCoinID
	props, err := w.Wallet.AccountProperties(scope, acct)
	if err != nil {
		return nil, err
	}
	return &waddrmgr.AccountProperties{
		AccountNumber:        props.AccountNumber,
		AccountName:          props.AccountName,
		ExternalKeyCount:     props.ExternalKeyCount,
		InternalKeyCount:     props.InternalKeyCount,
		ImportedKeyCount:     props.ImportedKeyCount,
		MasterKeyFingerprint: props.MasterKeyFingerprint,
		KeyScope: waddrmgr.KeyScope{
			Purpose: scope.Purpose,
			Coin:    scope.Coin,
		},
		IsWatchOnly: props.IsWatchOnly,
		// The last two would need conversion but aren't currently used.
		// AccountPubKey:        props.AccountPubKey,
		// AddrSchema:           props.AddrSchema,
	}, nil
}

func (w *ltcSPVWallet) RescanAsync() error {
	w.log.Info("Stopping wallet and chain client...")
	w.chainClient.stopping()
	w.Wallet.Stop() // stops Wallet and chainClient (not chainService)
	w.Wallet.WaitForShutdown()
	w.chainClient.WaitForShutdown()
	w.walletDB.recovering.Store(false) // a height that ForceRescan resets stays reset

	w.ForceRescan()

	w.log.Info("Starting wallet...")
	w.Wallet.Start()

	if err := w.chainClient.Start(); err != nil {
		return fmt.Errorf("couldn't start Neutrino client: %v", err)
	}

	w.log.Info("Synchronizing wallet with network...")
	w.chainClient.SetStartTime(w.Manager.Birthday())
	w.Wallet.SynchronizeRPC(w.chainClient)
	return nil
}

// ForceRescan forces a full rescan with active address discovery on wallet
// restart by dropping the complete transaction history and setting the
// "synced to" field to nil. See the btcwallet/cmd/dropwtxmgr app for more
// information.
func (w *ltcSPVWallet) ForceRescan() {
	w.log.Info("Dropping transaction history to perform full rescan...")
	err := wallet.DropTransactionHistory(w.Database(), true) // the comment on btc's says why the labels stay
	if err != nil {
		w.log.Errorf("Failed to drop wallet transaction history: %v", err)
		// Continue to attempt restarting the wallet anyway.
	}

	err = walletdb.Update(w.Database(), func(dbtx walletdb.ReadWriteTx) error {
		ns := dbtx.ReadWriteBucket(waddrmgrNamespace) // it'll be fine
		return w.Manager.SetSyncedTo(ns, nil)         // never synced, forcing recover from birthday
	})
	if err != nil {
		w.log.Errorf("Failed to reset wallet manager sync height: %v", err)
	}
}

func (w *ltcSPVWallet) WalletTransaction(txHash *chainhash.Hash) (*wtxmgr.TxDetails, error) {
	txDetails, err := w.txDetails((*ltcchainhash.Hash)(txHash))
	if err != nil {
		return nil, err
	}

	btcTx, err := convertMsgTxToBTC(&txDetails.MsgTx)
	if err != nil {
		return nil, err
	}

	credits := make([]wtxmgr.CreditRecord, len(txDetails.Credits))
	for i, c := range txDetails.Credits {
		credits[i] = wtxmgr.CreditRecord{
			Amount: btcutil.Amount(c.Amount),
			Index:  c.Index,
			Spent:  c.Spent,
			Change: c.Change,
		}
	}

	debits := make([]wtxmgr.DebitRecord, len(txDetails.Debits))
	for i, d := range txDetails.Debits {
		debits[i] = wtxmgr.DebitRecord{
			Amount: btcutil.Amount(d.Amount),
			Index:  d.Index,
		}
	}

	return &wtxmgr.TxDetails{
		TxRecord: wtxmgr.TxRecord{
			MsgTx:        *btcTx,
			Hash:         chainhash.Hash(txDetails.TxRecord.Hash),
			Received:     txDetails.TxRecord.Received,
			SerializedTx: txDetails.TxRecord.SerializedTx,
		},
		Block: wtxmgr.BlockMeta{
			Block: wtxmgr.Block{
				Hash:   chainhash.Hash(txDetails.Block.Hash),
				Height: txDetails.Block.Height,
			},
			Time: txDetails.Block.Time,
		},
		Credits: credits,
		Debits:  debits,
		Label:   txDetails.Label,
	}, nil
}

func (w *ltcSPVWallet) SyncedTo() waddrmgr.BlockStamp {
	bs := w.Manager.SyncedTo()
	// A recovery raises the height before it scans the blocks, in the same write.
	if stored := w.walletDB.stored.Load(); stored != nil {
		bs = *stored
	}
	return waddrmgr.BlockStamp{
		Height:    bs.Height,
		Hash:      chainhash.Hash(bs.Hash),
		Timestamp: bs.Timestamp,
	}
}

func (w *ltcSPVWallet) SignTx(btcTx *wire.MsgTx) error {
	ltcTx, err := convertMsgTxToLTC(btcTx)
	if err != nil {
		return err
	}

	var prevPkScripts [][]byte
	var inputValues []ltcutil.Amount
	for _, txIn := range btcTx.TxIn {
		_, txOut, _, _, err := w.FetchInputInfo(&txIn.PreviousOutPoint)
		if err != nil {
			return err
		}
		inputValues = append(inputValues, ltcutil.Amount(txOut.Value))
		prevPkScripts = append(prevPkScripts, txOut.PkScript)
		// Zero the previous witness and signature script or else
		// AddAllInputScripts does some weird stuff.
		txIn.SignatureScript = nil
		txIn.Witness = nil
	}

	err = txauthor.AddAllInputScripts(ltcTx, prevPkScripts, inputValues, &secretSource{w.Wallet, w.chainParams})
	if err != nil {
		return err
	}
	if len(ltcTx.TxIn) != len(btcTx.TxIn) {
		return fmt.Errorf("txin count mismatch")
	}
	for i, txIn := range btcTx.TxIn {
		ltcIn := ltcTx.TxIn[i]
		txIn.SignatureScript = ltcIn.SignatureScript
		txIn.Witness = make(wire.TxWitness, len(ltcIn.Witness))
		copy(txIn.Witness, ltcIn.Witness)
	}
	return nil
}

// BlockNotifications returns a channel on which to receive notifications of
// newly processed blocks. The caller should only call BlockNotificaitons once.
func (w *ltcSPVWallet) BlockNotifications(ctx context.Context) <-chan *btc.BlockNotification {
	cl := w.NtfnServer.TransactionNotifications()
	ch := make(chan *btc.BlockNotification, 1)
	go func() {
		defer cl.Done()
		for {
			select {
			case note := <-cl.C:
				if len(note.AttachedBlocks) > 0 {
					lastBlock := note.AttachedBlocks[len(note.AttachedBlocks)-1]
					select {
					case ch <- &btc.BlockNotification{
						Hash:   chainhash.Hash(*lastBlock.Hash),
						Height: lastBlock.Height,
					}:
					default:
					}
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

func (w *ltcSPVWallet) Peers() ([]*asset.WalletPeer, error) {
	return w.peerManager.Peers()
}

func (w *ltcSPVWallet) AddPeer(addr string) error {
	return w.peerManager.AddPeer(addr)
}

func (w *ltcSPVWallet) RemovePeer(addr string) error {
	return w.peerManager.RemovePeer(addr)
}

func (w *ltcSPVWallet) TotalReceivedForAddr(btcAddr btcutil.Address, minConf int32) (btcutil.Amount, error) {
	ltcAddr, err := w.addrBTC2LTC(btcAddr)
	if err != nil {
		return 0, err
	}
	amt, err := w.Wallet.TotalReceivedForAddr(ltcAddr, 0)
	if err != nil {
		return 0, err
	}
	return btcutil.Amount(amt), nil
}

// secretSource is used to locate keys and redemption scripts while signing a
// transaction. secretSource satisfies the txauthor.SecretsSource interface.
type secretSource struct {
	w           *wallet.Wallet
	chainParams *ltcchaincfg.Params
}

// ChainParams returns the chain parameters.
func (s *secretSource) ChainParams() *ltcchaincfg.Params {
	return s.chainParams
}

// GetKey fetches a private key for the specified address.
func (s *secretSource) GetKey(addr ltcutil.Address) (*btcec.PrivateKey, bool, error) {
	ma, err := s.w.AddressInfo(addr)
	if err != nil {
		return nil, false, err
	}

	mpka, ok := ma.(ltcwaddrmgr.ManagedPubKeyAddress)
	if !ok {
		e := fmt.Errorf("managed address type for %v is `%T` but "+
			"want waddrmgr.ManagedPubKeyAddress", addr, ma)
		return nil, false, e
	}

	privKey, err := mpka.PrivKey()
	if err != nil {
		return nil, false, err
	}

	k, _ /* pub */ := btcec.PrivKeyFromBytes(privKey.Serialize())

	return k, ma.Compressed(), nil
}

// GetScript fetches the redemption script for the specified p2sh/p2wsh address.
func (s *secretSource) GetScript(addr ltcutil.Address) ([]byte, error) {
	ma, err := s.w.AddressInfo(addr)
	if err != nil {
		return nil, err
	}

	msa, ok := ma.(ltcwaddrmgr.ManagedScriptAddress)
	if !ok {
		e := fmt.Errorf("managed address type for %v is `%T` but "+
			"want waddrmgr.ManagedScriptAddress", addr, ma)
		return nil, e
	}
	return msa.Script()
}

// spvService embeds ltcsuite neutrino.ChainService and translates types.
type spvService struct {
	*neutrino.ChainService
}

var _ btc.SPVService = (*spvService)(nil)

func (s *spvService) GetBlockHash(height int64) (*chainhash.Hash, error) {
	ltcHash, err := s.ChainService.GetBlockHash(height)
	if err != nil {
		return nil, err
	}
	return (*chainhash.Hash)(ltcHash), nil
}

func (s *spvService) BestBlock() (*headerfs.BlockStamp, error) {
	bs, err := s.ChainService.BestBlock()
	if err != nil {
		return nil, err
	}
	return &headerfs.BlockStamp{
		Height:    bs.Height,
		Hash:      chainhash.Hash(bs.Hash),
		Timestamp: bs.Timestamp,
	}, nil
}

func (s *spvService) Peers() []btc.SPVPeer {
	rawPeers := s.ChainService.Peers()
	peers := make([]btc.SPVPeer, len(rawPeers))
	for i, p := range rawPeers {
		peers[i] = p
	}
	return peers
}

func (s *spvService) AddPeer(addr string) error {
	return s.ChainService.ConnectNode(addr, true)
}

func (s *spvService) RemovePeer(addr string) error {
	return s.ChainService.RemoveNodeByAddr(addr)
}

func (s *spvService) GetBlockHeight(h *chainhash.Hash) (int32, error) {
	return s.ChainService.GetBlockHeight((*ltcchainhash.Hash)(h))
}

func (s *spvService) GetBlockHeader(h *chainhash.Hash) (*wire.BlockHeader, error) {
	hdr, err := s.ChainService.GetBlockHeader((*ltcchainhash.Hash)(h))
	if err != nil {
		return nil, err
	}
	return &wire.BlockHeader{
		Version:    hdr.Version,
		PrevBlock:  chainhash.Hash(hdr.PrevBlock),
		MerkleRoot: chainhash.Hash(hdr.MerkleRoot),
		Timestamp:  hdr.Timestamp,
		Bits:       hdr.Bits,
		Nonce:      hdr.Nonce,
	}, nil
}

func (s *spvService) GetCFilter(blockHash chainhash.Hash, filterType wire.FilterType, _ ...btcneutrino.QueryOption) (*gcs.Filter, error) {
	f, err := s.ChainService.GetCFilter(ltcchainhash.Hash(blockHash), ltcwire.GCSFilterRegular)
	if err != nil {
		return nil, err
	}

	b, err := f.Bytes()
	if err != nil {
		return nil, err
	}

	return gcs.FromBytes(f.N(), f.P(), DefaultM, b)
}

func (s *spvService) GetBlock(blockHash chainhash.Hash, _ ...btcneutrino.QueryOption) (*btcutil.Block, error) {
	blk, err := s.ChainService.GetBlock(ltcchainhash.Hash(blockHash))
	if err != nil {
		return nil, err
	}

	b, err := blk.Bytes()
	if err != nil {
		return nil, err
	}

	return btcutil.NewBlockFromBytes(b)
}

func convertMsgTxToBTC(tx *ltcwire.MsgTx) (*wire.MsgTx, error) {
	buf := new(bytes.Buffer)
	if err := tx.Serialize(buf); err != nil {
		return nil, err
	}

	btcTx := new(wire.MsgTx)
	if err := btcTx.Deserialize(buf); err != nil {
		return nil, err
	}
	return btcTx, nil
}

func convertMsgTxToLTC(tx *wire.MsgTx) (*ltcwire.MsgTx, error) {
	buf := new(bytes.Buffer)
	if err := tx.Serialize(buf); err != nil {
		return nil, err
	}
	ltcTx := new(ltcwire.MsgTx)
	if err := ltcTx.Deserialize(buf); err != nil {
		return nil, err
	}

	return ltcTx, nil
}

func extendAddresses(extIdx, intIdx uint32, ltcw *wallet.Wallet) error {
	scopedKeyManager, err := ltcw.Manager.FetchScopedKeyManager(ltcwaddrmgr.KeyScopeBIP0084WithBitcoinCoinID)
	if err != nil {
		return err
	}

	return walletdb.Update(ltcw.Database(), func(dbtx walletdb.ReadWriteTx) error {
		ns := dbtx.ReadWriteBucket(waddrmgrNamespace)
		if extIdx > 0 {
			scopedKeyManager.ExtendExternalAddresses(ns, defaultAcctNum, extIdx)
		}
		if intIdx > 0 {
			scopedKeyManager.ExtendInternalAddresses(ns, defaultAcctNum, intIdx)
		}
		return nil
	})
}

var (
	logFileName = "neutrino.log"
	// neutrinoLog is the log file of the neutrino and ltcwallet packages, open
	// while a wallet is created or runs.
	neutrinoLog     dex.LogFile
	neutrinoLogOnce sync.Once
)

// logNeutrino opens the neutrino log file in walletDir, and on its first call
// points the neutrino and ltcwallet package loggers at it and at baseLogger.
// Each call needs a neutrinoLog.Close. Upstream leaves the file open for the
// process's life because btcd and btcwallet have unsupervised goroutines that
// log after shutdown; neutrinoLog drops those writes instead, so the wallet
// folder can be moved once the wallet stops.
func logNeutrino(walletDir string, baseLogger dex.Logger) error {
	neutrinoLogOnce.Do(func() {
		fileLogger := baseLogger.FileLogger(&neutrinoLog)
		log := newFileLoggerPlus(baseLogger, fileLogger)

		neutrino.UseLogGenerator(log)
		wallet.UseLogger(log)
	})

	if err := neutrinoLog.Open(filepath.Join(walletDir, logDirName), logFileName); err != nil {
		return fmt.Errorf("error initializing log rotator: %w", err)
	}
	return nil
}

// logAdapter adapts dex.Logger to the btclog.Logger interface.
type logAdapter struct {
	dex.Logger
}

var _ btclog.Logger = (*logAdapter)(nil)

func (a *logAdapter) Level() btclog.Level {
	return btclog.Level(a.Logger.Level())
}

func (a *logAdapter) SetLevel(lvl btclog.Level) {
	a.Logger.SetLevel(slog.Level(lvl))
}

// fileLoggerPlus logs everything to a file, and everything with level >= warn
// to both file and a specified dex.Logger.
type fileLoggerPlus struct {
	btclog.Logger
	fileLogger dex.Logger
	baseLogger dex.Logger
}

func newFileLoggerPlus(baseLogger, fileLogger dex.Logger) *fileLoggerPlus {
	return &fileLoggerPlus{
		Logger:     &logAdapter{fileLogger},
		fileLogger: fileLogger,
		baseLogger: baseLogger,
	}
}

// NewLogger satisfies LogGenerator interface.
func (f *fileLoggerPlus) NewLogger(name string) btclog.Logger {
	fileLogger := f.fileLogger.SubLogger(name)
	return newFileLoggerPlus(f.baseLogger.SubLogger(name), fileLogger)
}

func (f *fileLoggerPlus) Warnf(format string, params ...any) {
	f.baseLogger.Warnf(format, params...)
	f.fileLogger.Warnf(format, params...)
}

func (f *fileLoggerPlus) Errorf(format string, params ...any) {
	f.baseLogger.Errorf(format, params...)
	f.fileLogger.Errorf(format, params...)
}

func (f *fileLoggerPlus) Criticalf(format string, params ...any) {
	f.baseLogger.Criticalf(format, params...)
	f.fileLogger.Criticalf(format, params...)
}

func (f *fileLoggerPlus) Warn(v ...any) {
	f.baseLogger.Warn(v...)
	f.fileLogger.Warn(v...)
}

func (f *fileLoggerPlus) Error(v ...any) {
	f.baseLogger.Error(v...)
	f.fileLogger.Error(v...)
}

func (f *fileLoggerPlus) Critical(v ...any) {
	f.baseLogger.Critical(v...)
	f.fileLogger.Critical(v...)
}

// stopChainService stops the neutrino chain service and closes its header
// files, which its Stop leaves open.
func (w *ltcSPVWallet) stopChainService() error {
	return errors.Join(w.cl.Stop(), btc.CloseHeaderFiles(w.headers.BlockHeaderStore, w.cl.RegFilterHeaders))
}
