package btc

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
	"decred.org/dcrdex/dex"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btclog"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wallet/txauthor"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightninglabs/neutrino"
	"github.com/lightninglabs/neutrino/headerfs"
	"github.com/lightninglabs/neutrino/pushtx"
)

const (
	dbTimeout = 20 * time.Second
)

// keySearchGap is how many addresses past the last one known to the wallet
// PrivKeyForAddress tries. A variable for the tests.
var keySearchGap uint32 = 2000

// btcSPVWallet implements BTCWallet for Bitcoin.
type btcSPVWallet struct {
	*wallet.Wallet
	chainParams *chaincfg.Params
	log         dex.Logger
	dir         string

	// Below fields are populated in Start.
	walletDB    *openTxDB
	loader      *wallet.Loader
	chainClient *stoppableClient
	cl          *neutrino.ChainService
	headers     *stoppableHeaders // cl.BlockHeaders
	neutrinoDB  walletdb.DB

	// rescanStarting is set while reloading the wallet and dropping
	// transactions from the wallet db.
	rescanStarting uint32 // atomic

	peerManager *SPVPeerManager
}

var _ BTCWallet = (*btcSPVWallet)(nil)

// errStopping is what a stopped stoppableHeaders gives for a header by height.
var errStopping = errors.New("wallet is stopping")

// stoppableHeaders lets Stop end a running rescan. Until it reaches the tip,
// neutrino's rescan loop reads no quit signal, and btcwallet's shutdown waits
// for it, minutes on a chain walked from its first block.
// The loop reads each block's header by height, so an error there ends it with
// no block skipped. Not the tip: a new peer's handshake reads that, and a
// filter or block fetch, which the stop still waits for, may need a new peer.
// The chain service itself is stopped only after the wallet: a broadcast it
// cuts short could make the wallet delete the transaction. The block manager
// holds the wrapped store, so it does not see the stop.
type stoppableHeaders struct {
	headerfs.BlockHeaderStore
	stopped atomic.Bool
}

// FetchHeaderByHeight gives the store's header, or errStopping once stopped.
func (h *stoppableHeaders) FetchHeaderByHeight(height uint32) (*wire.BlockHeader, error) {
	if h.stopped.Load() {
		return nil, errStopping
	}
	return h.BlockHeaderStore.FetchHeaderByHeight(height)
}

// stoppableClient keeps an address requested before the wallet's own rescan for
// that rescan. A NeutrinoClient starts a rescan for the first such address, on a
// first sync from block 0. That one walks the whole chain while the wallet waits
// for it, and adds a second address to its watch list again for every block that
// syncs. The wallet's own rescan starts only after its address recovery, which
// covers the blocks before it. Each rescan of the wallet is also given every
// address requested since the last one, because the wallet may have listed its
// own before one was made, and the client ends the rescan that was told of it.
//
// It also keeps address requests and publishes that wait for a rescan safe from
// the stop. A NeutrinoClient whose Rescan fails, or is told to quit at the tip,
// is left with no rescan, and its next NotifyReceived panics. Here that call
// waits for Rescan on this mutex and then checks the stop, which is set before
// either can happen in Stop. It gives no error: the address is in the wallet,
// which watches it from the next start.
//
// And it keeps what the wallet has sent: that stays pending until a block has it,
// or has another spend of what it spends.
type stoppableClient struct {
	*chain.NeutrinoClient
	headers   *stoppableHeaders
	mtx       sync.Mutex
	early     []btcutil.Address // requested since the last rescan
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
	recovering atomic.Bool // from the client's start until the recovery is done
	log        dex.Logger

	mtx     sync.Mutex           // held by an Update
	tx      walletdb.ReadWriteTx // of the Update that runs, for code that it calls
	mgr     *waddrmgr.Manager    // set once the wallet is open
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
	err := db.DB.Update(func(tx walletdb.ReadWriteTx) error {
		db.tx = tx
		defer func() { db.tx = nil }()
		db.extends = false
		if db.behind {
			if err := db.catchUp(tx.ReadWriteBucket(wAddrMgrBkt)); err != nil {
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
	stored, err := waddrmgr.Open(ns, []byte(wallet.InsecurePubPassphrase), db.mgr.ChainParams())
	if err != nil {
		return err
	}
	defer stored.Close()
	const acct = waddrmgr.DefaultAccountNum // the only one that a recovery extends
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
func (db *openTxDB) putBack(synced *waddrmgr.BlockStamp) {
	done := errors.New("done")
	err := db.DB.Update(func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket(wAddrMgrBkt)
		// With a birthday block, SetSyncedTo wants the block before, which the first
		// block of a restored wallet does not have.
		if err := waddrmgr.DeleteBirthdayBlock(ns); err != nil {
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
	class := txscript.GetScriptClass(pkScript)
	return class == txscript.PubKeyTy || class == txscript.MultiSigTy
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
func hideRawKeys(recs []*wtxmgr.TxRecord) {
	for _, rec := range recs {
		outs := slices.Clone(rec.MsgTx.TxOut) // the block cache has these too
		for i, out := range outs {
			if paysRawKey(out.PkScript) {
				outs[i] = wire.NewTxOut(out.Value, nil)
			}
		}
		rec.MsgTx.TxOut = outs
	}
}

// Rescan is the client's Rescan, also for the addresses requested since the last
// one and the coins of pending transactions, one at a time with NotifyReceived.
func (c *stoppableClient) Rescan(start *chainhash.Hash, addrs []btcutil.Address, ops map[wire.OutPoint]btcutil.Address) error {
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
func (c *stoppableClient) NotifyReceived(addrs []btcutil.Address) error {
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

// NotifyBlocks does nothing. The wallet calls it just before its own rescan, which
// reports the blocks too, and after that the client ignores it. A rescan started
// here would report a new block without what it pays to an address it does not
// know, and a wallet closed before its own rescan reports that block again
// starts above it the next time.
func (c *stoppableClient) NotifyBlocks() error { return nil }

// FilterBlocks is the client's FilterBlocks, also for the coins of pending
// transactions. The wallet calls it inside an open write to its database. The reads
// here cannot block that, as each is closed before the next and before the write
// goes on. They see the database as before it, which has every pending transaction
// and its coins.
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
	if slices.ContainsFunc(resp.RelevantTxns, func(tx *wire.MsgTx) bool {
		return slices.ContainsFunc(tx.TxOut, func(out *wire.TxOut) bool { return paysRawKey(out.PkScript) })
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
	txNs, addrNs := c.db.tx.ReadWriteBucket(wTxMgrBkt), c.db.tx.ReadBucket(wAddrMgrBkt)
	for _, tx := range resp.RelevantTxns {
		rec, err := wtxmgr.NewTxRecordFromMsgTx(tx, resp.BlockMeta.Time)
		if err != nil {
			return err
		}
		if exists, err := c.wallet.TxStore.InsertTxCheckIfExists(txNs, rec, &resp.BlockMeta); err != nil {
			return err
		} else if exists {
			continue
		}
		for i, out := range tx.TxOut {
			_, addrs, _, err := txscript.ExtractPkScriptAddrs(out.PkScript, c.wallet.ChainParams())
			if err != nil || len(addrs) != 1 || paysRawKey(out.PkScript) {
				continue
			}
			// A restored wallet does not have the address yet.
			_, found := resp.FoundOutPoints[wire.OutPoint{Hash: rec.Hash, Index: uint32(i)}]
			internal := change[addrs[0].String()]
			if !found {
				ma, err := c.wallet.Manager.Address(addrNs, addrs[0])
				if waddrmgr.IsError(err, waddrmgr.ErrAddressNotFound) {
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

// withPendingCoins returns ops and what the wallet's pending transactions spend: its
// coins, and swap contracts and bonds. The wallet leaves those out, but without them
// a pending transaction that pays nothing back to the wallet is not found in its
// block, nor is a redemption that a pending refund has lost to. So an error must end
// the scan, which would not come back to a block it has passed.
func (c *stoppableClient) withPendingCoins(ops map[wire.OutPoint]btcutil.Address) (map[wire.OutPoint]btcutil.Address, error) {
	all := make(map[wire.OutPoint]btcutil.Address, len(ops))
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
			_, addrs, _, err := txscript.ExtractPkScriptAddrs(parent.MsgTx.TxOut[op.Index].PkScript, c.wallet.ChainParams())
			if err != nil || len(addrs) != 1 {
				return nil, fmt.Errorf("%d addresses of %s, which %s spends, error %v", len(addrs), op, tx.Hash, err)
			}
			all[op] = addrs[0]
		}
		for _, in := range tx.MsgTx.TxIn {
			if !SpendsDEXScript(in.Witness) {
				continue
			}
			addr, err := btcutil.NewAddressWitnessScriptHash(chainhash.HashB(in.Witness[len(in.Witness)-1]), c.wallet.ChainParams())
			if err != nil {
				return nil, fmt.Errorf("no address of the contract that %s spends: %w", tx.Hash, err)
			}
			all[in.PreviousOutPoint] = addr
		}
	}
	return all, nil
}

// pending returns the wallet's transactions that are not in a block, in the order
// of their hashes.
func (c *stoppableClient) pending() (txs []wtxmgr.TxDetails, err error) {
	err = wallet.UnstableAPI(c.wallet).RangeTransactions(-1, -1, func(details []wtxmgr.TxDetails) (bool, error) {
		txs = details
		return true, nil // not those in blocks
	})
	return txs, err
}

// MempoolExpiry is how long nodes keep a transaction that is not mined.
const MempoolExpiry = 14 * 24 * time.Hour

// LabelSwap stores the time until which the swap transaction is sent. It is called
// before the wallet has the transaction.
func (w *btcSPVWallet) LabelSwap(txHash *chainhash.Hash, until time.Time) error {
	return walletdb.Update(w.Database(), func(tx walletdb.ReadWriteTx) error {
		return w.TxStore.PutTxLabel(tx.ReadWriteBucket(wTxMgrBkt), *txHash, SwapLabel(until))
	})
}

// SendRawTransaction is the client's SendRawTransaction, but gives no error for a
// transaction that the wallet must not delete. It gives the error for one that the
// wallet does not have, and for a deletable one: core sees that its redemption is
// gone, and redeems again at the fee rate of that time.
//
// A swap past its lock time is not sent again. It stays pending while nodes may
// still have it. After that it gets an error too, or it would hold its coins for
// good. If the wallet cannot be read, a transaction that may be a swap is not sent.
func (c *stoppableClient) SendRawTransaction(tx *wire.MsgTx, allowHighFees bool) (*chainhash.Hash, error) {
	hash := tx.TxHash()
	details, dbErr := wallet.UnstableAPI(c.wallet).TxDetails(&hash)
	if dbErr != nil && slices.ContainsFunc(tx.TxOut, func(out *wire.TxOut) bool { return txscript.IsPayToWitnessScriptHash(out.PkScript) }) {
		c.log.Errorf("Transaction %s, which may be a late swap, is not sent: %v", hash, dbErr)
		return &hash, nil
	}
	if details != nil && LateSwap(details.Label, 0) {
		if LateSwap(details.Label, MempoolExpiry) && deletable(details) {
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

// deletable is whether the wallet may delete the transaction, as it may a redemption
// or a counterparty's contract: it is not in a block, spends no coin of the wallet,
// has no lock time, as a refund has, and no output of it that is the wallet's is
// spent, as that spend would be deleted too. It may also delete a swap past its lock
// time, if that has no such output.
func deletable(tx *wtxmgr.TxDetails) bool {
	return tx.Block.Height < 0 && (len(tx.Debits) == 0 && tx.MsgTx.LockTime == 0 || LateSwap(tx.Label, 0)) &&
		!slices.ContainsFunc(tx.Credits, func(c wtxmgr.CreditRecord) bool { return c.Spent })
}

// resendInterval is how often resendPending sends a transaction. A variable for
// the tests.
var resendInterval = pushtx.DefaultRebroadcastInterval

// recoveryWindow is how many addresses the wallet looks ahead for. A variable for
// the tests, as each start derives them.
var recoveryWindow uint32 = 250

// resendPending sends one of the wallet's own pending transactions at each
// interval, in turn, until the stop. One at a time, as a publish waits for it.
func (c *stoppableClient) resendPending(interval time.Duration) {
	var last chainhash.Hash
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

// nextPending returns the wallet's own pending transaction that follows the one
// with the hash, or the first. There is none before the wallet's first rescan:
// until then it may show one that is in a block as pending.
func (c *stoppableClient) nextPending(after chainhash.Hash) (next *wire.MsgTx) {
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
		if len(tx.Debits) == 0 && !SpendsDEXScript(tx.MsgTx.TxIn[0].Witness) {
			continue // only pays the wallet
		}
		if LateSwap(tx.Label, 0) {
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

// SpendsDEXScript is whether an input with the witness spends a swap contract or a
// bond: it is of a redemption or a refund.
func SpendsDEXScript(witness [][]byte) bool {
	if len(witness) == 0 {
		return false
	}
	script := witness[len(witness)-1]
	if _, _, _, _, err := dexbtc.ExtractSwapDetails(script, true, &chaincfg.MainNetParams); err == nil {
		return true
	}
	_, _, err := dexbtc.ExtractBondDetailsV0(0, script)
	return err == nil
}

// createSPVWallet creates a new SPV wallet.
func createSPVWallet(privPass []byte, seed []byte, bday time.Time, walletDir string, log dex.Logger, extIdx, intIdx uint32, net *chaincfg.Params) error {
	if err := logNeutrino(walletDir); err != nil {
		return fmt.Errorf("error initializing btcwallet+neutrino logging: %w", err)
	}
	defer func() {
		if err := neutrinoLog.Close(); err != nil {
			log.Errorf("error closing neutrino log: %v", err)
		}
	}()

	loader := wallet.NewLoader(net, walletDir, true, dbTimeout, recoveryWindow)

	pubPass := []byte(wallet.InsecurePubPassphrase)

	// CreateWallet adds a -48 hrs buffer on the bday during creation.
	btcw, err := loader.CreateNewWallet(pubPass, privPass, seed, bday)
	if err != nil {
		return fmt.Errorf("CreateNewWallet error: %w", err)
	}

	bailOnWallet := func() {
		if err := loader.UnloadWallet(); err != nil {
			log.Errorf("Error unloading wallet after createSPVWallet error: %v", err)
		}
	}

	if extIdx > 0 || intIdx > 0 {
		err = extendAddresses(extIdx, intIdx, btcw)
		if err != nil {
			bailOnWallet()
			return fmt.Errorf("failed to set starting address indexes: %w", err)
		}
	}

	// The chain service DB
	neutrinoDBPath := filepath.Join(walletDir, neutrinoDBName)
	db, err := walletdb.Create("bdb", neutrinoDBPath, true, dbTimeout)
	if err != nil {
		bailOnWallet()
		return fmt.Errorf("unable to create neutrino db at %q: %w", neutrinoDBPath, err)
	}
	if err = db.Close(); err != nil {
		bailOnWallet()
		return fmt.Errorf("error closing newly created wallet database: %w", err)
	}

	if err := loader.UnloadWallet(); err != nil {
		return fmt.Errorf("error unloading wallet: %w", err)
	}

	return nil
}

// openSPVWallet is the BTCWalletConstructor for Bitcoin.
func openSPVWallet(dir string, cfg *WalletConfig,
	chainParams *chaincfg.Params, log dex.Logger) BTCWallet {

	w := &btcSPVWallet{
		dir:         dir,
		chainParams: chainParams,
		log:         log,
	}
	return w
}

func (w *btcSPVWallet) Birthday() time.Time {
	return w.Manager.Birthday()
}

func (w *btcSPVWallet) updateDBBirthday(bday time.Time) error {
	btcw, isLoaded := w.loader.LoadedWallet()
	if !isLoaded {
		return fmt.Errorf("wallet not loaded")
	}
	return walletdb.Update(btcw.Database(), func(dbtx walletdb.ReadWriteTx) error {
		ns := dbtx.ReadWriteBucket(wAddrMgrBkt)
		return btcw.Manager.SetBirthday(ns, bday)
	})
}

// Start initializes the *btcwallet.Wallet and its supporting players and
// starts syncing.
func (w *btcSPVWallet) Start() (SPVService, error) {
	if err := logNeutrino(w.dir); err != nil {
		return nil, fmt.Errorf("error initializing btcwallet+neutrino logging: %v", err)
	}
	errCloser := dex.NewErrorCloser()
	defer errCloser.Done(w.log)
	errCloser.Add(neutrinoLog.Close)

	// timeout and recoverWindow arguments borrowed from btcwallet directly.
	walletExists := wallet.NewLoader(w.chainParams, w.dir, true, dbTimeout, recoveryWindow).WalletExists
	exists, err := walletExists()
	if err != nil {
		return nil, fmt.Errorf("error verifying wallet existence: %v", err)
	}
	if !exists {
		return nil, errors.New("wallet not found")
	}
	if err := CheckSPVFiles(w.dir, dbTimeout); err != nil {
		return nil, err
	}

	w.log.Debug("Starting native BTC wallet...")
	db, err := walletdb.Open("bdb", filepath.Join(w.dir, wallet.WalletDBName), true, dbTimeout)
	if err != nil {
		return nil, fmt.Errorf("couldn't open the wallet's database: %w", err)
	}
	w.walletDB = &openTxDB{DB: db, log: w.log}
	errCloser.Add(w.walletDB.Close)
	w.loader, err = wallet.NewLoaderWithDB(w.chainParams, recoveryWindow, w.walletDB, walletExists)
	if err != nil {
		return nil, err
	}
	btcw, err := w.loader.OpenExistingWallet([]byte(wallet.InsecurePubPassphrase), false)
	if err != nil {
		return nil, fmt.Errorf("couldn't load wallet: %w", err)
	}
	w.walletDB.mgr = btcw.Manager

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
		// AddPeers:      addPeers,
		// ConnectPeers:  connectPeers,
		// WARNING: PublishTransaction currently uses the entire duration
		// because if an external bug, but even if the resolved, a typical
		// inv/getdata round trip is ~4 seconds, so we set this so neutrino does
		// not cancel queries too readily.
		BroadcastTimeout: 6 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("couldn't create Neutrino ChainService: %w", err)
	}
	w.headers = &stoppableHeaders{BlockHeaderStore: w.cl.BlockHeaders}
	w.cl.BlockHeaders = w.headers
	errCloser.Add(w.stopChainService)

	var defaultPeers []string
	switch w.chainParams.Net {
	case wire.TestNet3:
		defaultPeers = []string{"dex-test.ssgen.io:18333"}
	case wire.TestNet, wire.SimNet: // plain "wire.TestNet" is regnet!
		defaultPeers = []string{"127.0.0.1:20575"}
	}
	peerManager := NewSPVPeerManager(&btcChainService{w.cl}, defaultPeers, w.dir, w.log, w.chainParams.DefaultPort)
	w.peerManager = peerManager

	w.chainClient = &stoppableClient{NeutrinoClient: chain.NewNeutrinoClient(w.chainParams, w.cl), headers: w.headers, wallet: btcw, db: w.walletDB, log: w.log}
	w.Wallet = btcw

	if err = w.chainClient.Start(); err != nil { // lazily starts connmgr
		return nil, fmt.Errorf("couldn't start Neutrino client: %v", err)
	}

	w.log.Info("Synchronizing wallet with network...")
	// SynchronizeRPC does this for a bare NeutrinoClient only; without it a
	// rescan matches filters from its start block, not from the birthday.
	w.chainClient.SetStartTime(w.Manager.Birthday())
	btcw.SynchronizeRPC(w.chainClient)

	errCloser.Success()

	go w.chainClient.resendPending(resendInterval)
	w.peerManager.ConnectToInitialWalletPeers()

	return &btcChainService{w.cl}, nil
}

// PrivKeyForAddress is the wallet's, but also finds the key of an external
// address that a wallet made again from its seed does not have. Its recovery
// stores the addresses up to the last one paid on chain, and those stored while
// the wallet is unlocked have no private key until a restart. A swap contract
// names an address that is never paid. Nothing is stored here either.
func (w *btcSPVWallet) PrivKeyForAddress(a btcutil.Address) (*btcec.PrivateKey, error) {
	key, walletErr := w.Wallet.PrivKeyForAddress(a)
	// Not w.Locked(), which never returns once the wallet has stopped.
	if walletErr == nil || w.Manager.IsLocked() {
		return key, walletErr
	}
	scope := waddrmgr.KeyScopeBIP0084
	mgr, err := w.Manager.FetchScopedKeyManager(scope)
	if err != nil {
		return nil, err
	}
	props, err := w.AccountProperties(scope, defaultAcctNum)
	if err != nil {
		return nil, err
	}
	// The search needs public keys only. One private key is derived, of the match.
	branch, err := props.AccountPubKey.Derive(waddrmgr.ExternalBranch)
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
		if !bytes.Equal(btcutil.Hash160(pubKey.SerializeCompressed()), a.ScriptAddress()) {
			continue
		}
		err = walletdb.View(w.Database(), func(dbtx walletdb.ReadTx) error {
			ma, err := mgr.DeriveFromKeyPath(dbtx.ReadBucket(wAddrMgrBkt), waddrmgr.DerivationPath{
				InternalAccount: defaultAcctNum,
				Branch:          waddrmgr.ExternalBranch,
				Index:           i,
			})
			if err != nil {
				return err
			}
			pkAddr, is := ma.(waddrmgr.ManagedPubKeyAddress)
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

// Stop stops the wallet and database threads.
func (w *btcSPVWallet) Stop() {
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

	// NOTE: Do we need w.Wallet.Stop()

	w.log.Info("SPV wallet closed")

	if err := neutrinoLog.Close(); err != nil {
		w.log.Errorf("error closing neutrino log: %v", err)
	}
}

// RescanAsync initiates a full wallet recovery (used address discovery
// and transaction scanning) by stopping the btcwallet, dropping the transaction
// history from the wallet db, resetting the synced-to height of the wallet
// manager, restarting the wallet and its chain client, and finally commanding
// the wallet to resynchronize, which starts asynchronous wallet recovery.
// Progress of the rescan should be monitored with syncStatus. During the rescan
// wallet balances and known transactions may not be reported accurately or
// located. The SPVService is not stopped, so most spvWallet methods will
// continue to work without error, but methods using the btcWallet will likely
// return incorrect results or errors.
func (w *btcSPVWallet) RescanAsync() error {
	if !atomic.CompareAndSwapUint32(&w.rescanStarting, 0, 1) {
		w.log.Error("rescan already in progress")
	}
	defer atomic.StoreUint32(&w.rescanStarting, 0)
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
func (w *btcSPVWallet) ForceRescan() {
	wdb := w.Wallet.Database()

	w.log.Info("Dropping transaction history to perform full rescan...")
	err := wallet.DropTransactionHistory(wdb, true) // with the labels: core may send an unsent swap again
	if err != nil {
		w.log.Errorf("Failed to drop wallet transaction history: %v", err)
		// Continue to attempt restarting the wallet anyway.
	}

	err = walletdb.Update(wdb, func(dbtx walletdb.ReadWriteTx) error {
		ns := dbtx.ReadWriteBucket(wAddrMgrBkt)      // it'll be fine
		return w.Wallet.Manager.SetSyncedTo(ns, nil) // never synced, forcing recover from birthday
	})
	if err != nil {
		w.log.Errorf("Failed to reset wallet manager sync height: %v", err)
	}
}

// WalletTransaction pulls the transaction from the database.
func (w *btcSPVWallet) WalletTransaction(txHash *chainhash.Hash) (*wtxmgr.TxDetails, error) {
	details, err := wallet.UnstableAPI(w.Wallet).TxDetails(txHash)
	if err != nil {
		return nil, err
	}
	if details == nil {
		return nil, WalletTransactionNotFound
	}

	return details, nil
}

func (w *btcSPVWallet) SyncedTo() waddrmgr.BlockStamp {
	return w.Wallet.Manager.SyncedTo()
}

// getWalletBirthdayBlock retrieves the wallet's birthday block.
//
// NOTE: The wallet birthday block hash is NOT SET until the chain service
// passes the birthday block and the wallet looks it up based on the birthday
// Time and the downloaded block headers.
// This is presently unused, but I have plans for it with a wallet rescan.
// func (w *btcSPVWallet) getWalletBirthdayBlock() (*waddrmgr.BlockStamp, error) {
// 	var birthdayBlock waddrmgr.BlockStamp
// 	err := walletdb.View(w.Database(), func(dbtx walletdb.ReadTx) error {
// 		ns := dbtx.ReadBucket([]byte("waddrmgr")) // it'll be fine
// 		var err error
// 		birthdayBlock, _, err = w.Manager.BirthdayBlock(ns)
// 		return err
// 	})
// 	if err != nil {
// 		return nil, err // sadly, waddrmgr.ErrBirthdayBlockNotSet is expected during most of the chain sync
// 	}
// 	return &birthdayBlock, nil
// }

// SignTx signs the transaction inputs.
func (w *btcSPVWallet) SignTx(tx *wire.MsgTx) error {
	var prevPkScripts [][]byte
	var inputValues []btcutil.Amount
	for _, txIn := range tx.TxIn {
		// NOTE: The BitcoinCash implementation of BTCWallet ONLY produces the
		// *wire.TxOut.
		_, txOut, _, _, err := w.Wallet.FetchInputInfo(&txIn.PreviousOutPoint)
		if err != nil {
			return err
		}
		inputValues = append(inputValues, btcutil.Amount(txOut.Value))
		prevPkScripts = append(prevPkScripts, txOut.PkScript)
		// Zero the previous witness and signature script or else
		// AddAllInputScripts does some weird stuff.
		txIn.SignatureScript = nil
		txIn.Witness = nil
	}
	return txauthor.AddAllInputScripts(tx, prevPkScripts, inputValues, &secretSource{w, w.chainParams})
}

func (w *btcSPVWallet) BlockNotifications(ctx context.Context) <-chan *BlockNotification {
	cl := w.Wallet.NtfnServer.TransactionNotifications()
	ch := make(chan *BlockNotification, 1)
	go func() {
		defer cl.Done()
		for {
			select {
			case note := <-cl.C:
				if len(note.AttachedBlocks) > 0 {
					lastBlock := note.AttachedBlocks[len(note.AttachedBlocks)-1]
					select {
					case ch <- &BlockNotification{
						Hash:   *lastBlock.Hash,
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

func (w *btcSPVWallet) AddPeer(addr string) error {
	return w.peerManager.AddPeer(addr)
}

func (w *btcSPVWallet) RemovePeer(addr string) error {
	return w.peerManager.RemovePeer(addr)
}

func (w *btcSPVWallet) Peers() ([]*asset.WalletPeer, error) {
	return w.peerManager.Peers()
}

func (w *btcSPVWallet) GetTransactions(startHeight, endHeight int32, accountName string, cancel <-chan struct{}) (*wallet.GetTransactionsResult, error) {
	startID := wallet.NewBlockIdentifierFromHeight(startHeight)
	endID := wallet.NewBlockIdentifierFromHeight(endHeight)
	return w.Wallet.GetTransactions(startID, endID, accountName, cancel)
}

// secretSource is used to locate keys and redemption scripts while signing a
// transaction. secretSource satisfies the txauthor.SecretsSource interface.
type secretSource struct {
	w           *btcSPVWallet
	chainParams *chaincfg.Params
}

// ChainParams returns the chain parameters.
func (s *secretSource) ChainParams() *chaincfg.Params {
	return s.chainParams
}

// GetKey fetches a private key for the specified address.
func (s *secretSource) GetKey(addr btcutil.Address) (*btcec.PrivateKey, bool, error) {
	ma, err := s.w.Wallet.AddressInfo(addr)
	if err != nil {
		return nil, false, err
	}

	mpka, ok := ma.(waddrmgr.ManagedPubKeyAddress)
	if !ok {
		e := fmt.Errorf("managed address type for %v is `%T` but "+
			"want waddrmgr.ManagedPubKeyAddress", addr, ma)
		return nil, false, e
	}

	privKey, err := mpka.PrivKey()
	if err != nil {
		return nil, false, err
	}
	return privKey, ma.Compressed(), nil
}

// GetScript fetches the redemption script for the specified p2sh/p2wsh address.
func (s *secretSource) GetScript(addr btcutil.Address) ([]byte, error) {
	ma, err := s.w.Wallet.AddressInfo(addr)
	if err != nil {
		return nil, err
	}

	msa, ok := ma.(waddrmgr.ManagedScriptAddress)
	if !ok {
		e := fmt.Errorf("managed address type for %v is `%T` but "+
			"want waddrmgr.ManagedScriptAddress", addr, ma)
		return nil, e
	}
	return msa.Script()
}

var (
	// neutrinoLog is the log file of the neutrino and btcwallet packages, open
	// while a wallet is created or runs.
	neutrinoLog     dex.LogFile
	neutrinoLogOnce sync.Once
)

// logNeutrino opens the neutrino log file in walletDir, and on its first call
// points the neutrino and btcwallet package loggers at it. Each call needs a
// neutrinoLog.Close. Upstream leaves the file open for the process's life
// because btcd and btcwallet have unsupervised goroutines that log after
// shutdown; neutrinoLog drops those writes instead, so the wallet folder can
// be moved once the wallet stops.
func logNeutrino(walletDir string) error {
	neutrinoLogOnce.Do(func() {
		backendLog := btclog.NewBackend(&neutrinoLog)

		logger := func(name string, lvl btclog.Level) btclog.Logger {
			l := backendLog.Logger(name)
			l.SetLevel(lvl)
			return l
		}

		neutrino.UseLogger(logger("NTRNO", btclog.LevelDebug))
		wallet.UseLogger(logger("BTCW", btclog.LevelInfo))
		wtxmgr.UseLogger(logger("TXMGR", btclog.LevelInfo))
		chain.UseLogger(logger("CHAIN", btclog.LevelInfo))
	})

	if err := neutrinoLog.Open(filepath.Join(walletDir, logDirName), logFileName); err != nil {
		return fmt.Errorf("error initializing log rotator: %w", err)
	}
	return nil
}

// stopChainService stops the neutrino chain service and closes its header
// files, which its Stop leaves open.
func (w *btcSPVWallet) stopChainService() error {
	return errors.Join(w.cl.Stop(), CloseHeaderFiles(w.headers.BlockHeaderStore, w.cl.RegFilterHeaders))
}
