//go:build !spvlive && !harness

package ltc

import (
	"bytes"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	dexltc "decred.org/dcrdex/dex/networks/ltc"
	"github.com/btcsuite/btcd/btcutil"
	btcchainhash "github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/dcrlabs/ltcwallet/chain"
	"github.com/dcrlabs/ltcwallet/snacl"
	neutrino "github.com/dcrlabs/ltcwallet/spv"
	"github.com/dcrlabs/ltcwallet/spv/filterdb"
	"github.com/dcrlabs/ltcwallet/waddrmgr"
	"github.com/dcrlabs/ltcwallet/wallet"
	"github.com/dcrlabs/ltcwallet/walletdb"
	"github.com/dcrlabs/ltcwallet/wtxmgr"
	"github.com/ltcsuite/ltcd/chaincfg"
	"github.com/ltcsuite/ltcd/chaincfg/chainhash"
	"github.com/ltcsuite/ltcd/ltcutil"
	"github.com/ltcsuite/ltcd/ltcutil/gcs/builder"
	"github.com/ltcsuite/ltcd/wire"
)

// The first wallet of the run sets the level of the log file, which TestStopDuringRescan
// reads debug lines of.
var tLogger = dex.StdOutLogger("T", dex.LevelDebug)

// The answers of a peer that does not take a transaction.
var (
	tInvalid   = &wire.MsgReject{Code: wire.RejectInvalid, Reason: "bad"}
	tKnown     = &wire.MsgReject{Code: wire.RejectDuplicate, Reason: "txn-already-known"}
	tConfirmed = &wire.MsgReject{Code: wire.RejectDuplicate, Reason: "transaction already exists"}
)

func refusing(answer *wire.MsgReject, asks bool) *tPeer {
	p := &tPeer{asks: asks}
	p.refuse.Store(answer)
	return p
}

// tPeer is a peer that answers the wallet's announcement of a transaction.
type tPeer struct {
	asks   bool                           // for the transaction
	refuse atomic.Pointer[wire.MsgReject] // sent once announced, or once taken if it asks
	taken  chan *wire.MsgTx               // each transaction it was given
	height int32                          // of its best block
}

// listen accepts the wallet's connections and returns the address.
func (p *tPeer) listen(t *testing.T, params *chaincfg.Params) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	p.taken = make(chan *wire.MsgTx, 100)
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go p.serve(conn, params)
		}
	}()
	return l.Addr().String()
}

func (p *tPeer) serve(conn net.Conn, params *chaincfg.Params) {
	defer conn.Close()
	send := func(msg wire.Message) {
		wire.WriteMessageWithEncodingN(conn, msg, wire.AddrV2Version, params.Net, wire.LatestEncoding)
	}
	refuse := func(hash chainhash.Hash) {
		if answer := p.refuse.Load(); answer != nil {
			r := *answer
			r.Cmd, r.Hash = wire.CmdTx, hash
			send(&r)
		}
	}
	for {
		_, msg, _, err := wire.ReadMessageWithEncodingN(conn, wire.AddrV2Version, params.Net, wire.LatestEncoding)
		if err == wire.ErrUnknownMessage {
			continue
		}
		if err != nil {
			return
		}
		switch msg := msg.(type) {
		case *wire.MsgVersion:
			na := wire.NewNetAddressIPPort(net.IPv4(127, 0, 0, 1), 0, neutrino.RequiredServices)
			v := wire.NewMsgVersion(na, na, msg.Nonce+1, p.height)
			v.Services, v.ProtocolVersion = neutrino.RequiredServices, int32(wire.AddrV2Version)
			send(v)
			send(wire.NewMsgVerAck())
		case *wire.MsgPing:
			send(wire.NewMsgPong(msg.Nonce))
		case *wire.MsgInv:
			for _, inv := range msg.InvList {
				if p.asks {
					get := wire.NewMsgGetData()
					get.AddInvVect(inv)
					send(get)
				} else {
					refuse(inv.Hash)
				}
			}
		case *wire.MsgTx:
			p.taken <- msg
			refuse(msg.TxHash())
		}
	}
}

// tKeptRig is a wallet on a chain of its own, whose first block pays it tCoins coins
// of 1 BTC. The later blocks are given to the wallet at a start.
type tKeptRig struct {
	*testing.T
	params *chaincfg.Params
	dir    string
	seed   []byte
	w      *ltcSPVWallet
	addr   ltcutil.Address
	coins  *wire.MsgTx
	blocks []*wire.MsgBlock
	spent  [][]byte // scripts of what the blocks spend, if not the wallet's coins
}

func newKeptRig(t *testing.T, resend time.Duration) *tKeptRig {
	t.Helper()
	params := chaincfg.RegressionNetParams
	params.Net = wire.MainNet // as in TestEarlyAddressPaid
	tFastKeys(t)
	oldInterval, oldWindow := resendInterval, recoveryWindow
	if oldInterval != time.Minute || oldWindow != 250 {
		t.Errorf("the wallet sends each %s and looks %d addresses ahead", oldInterval, oldWindow)
	}
	resendInterval, recoveryWindow = resend, 5
	t.Cleanup(func() { resendInterval, recoveryWindow = oldInterval, oldWindow })
	r := &tKeptRig{T: t, params: &params, dir: t.TempDir(), seed: encode.RandomBytes(32)}
	if err := createSPVWallet([]byte("pass"), r.seed, time.Now(), r.dir, tLogger, 0, 0, r.params); err != nil {
		t.Fatal(err)
	}
	r.start()
	var err error
	if r.addr, err = r.w.Wallet.NewAddress(0, waddrmgr.KeyScopeBIP0084WithBitcoinCoinID); err != nil {
		t.Fatal(err)
	}
	r.w.Stop()
	r.coins = wire.NewMsgTx(2)
	r.coins.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{1}}, nil, nil))
	r.coins.AddTxOut(wire.NewTxOut(1e8, []byte{0x51})) // not the wallet's
	for range tCoins {
		r.coins.AddTxOut(wire.NewTxOut(1e8, payTo(t, r.addr)))
	}
	r.mine(r.coins)
	r.start()
	t.Cleanup(func() { r.w.Stop() })
	r.sync()
	return r
}

// tFastKeys spares the default scrypt, which takes seconds per wallet, and minutes
// under -race.
func tFastKeys(t *testing.T) {
	old := waddrmgr.SetSecretKeyGen(func(pass *[]byte, _ *waddrmgr.ScryptOptions) (*snacl.SecretKey, error) {
		o := waddrmgr.FastScryptOptions
		return snacl.NewSecretKey(pass, o.N, o.R, o.P)
	})
	t.Cleanup(func() { waddrmgr.SetSecretKeyGen(old) })
}

// tEmptyWallet is a wallet with no transactions.
func tEmptyWallet(t *testing.T, params *chaincfg.Params) *wallet.Wallet {
	t.Helper()
	tFastKeys(t)
	loader := wallet.NewLoader(params, t.TempDir(), true, dbTimeout, 250)
	w, err := loader.CreateNewWallet([]byte(wallet.InsecurePubPassphrase), []byte("pass"), encode.RandomBytes(32), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { loader.UnloadWallet() })
	return w
}

func (r *tKeptRig) start() {
	r.Helper()
	r.w = openSPVWallet(r.dir, nil, dexltc.RegressionNetParams, tLogger).(*ltcSPVWallet)
	r.w.chainParams = r.params
	if _, err := r.w.Start(); err != nil {
		r.Fatal(err)
	}
}

// mine adds a block, while the wallet is stopped.
func (r *tKeptRig) mine(txs ...*wire.MsgTx) {
	r.Helper()
	prev := *r.params.GenesisHash
	if len(r.blocks) > 0 {
		prev = r.blocks[len(r.blocks)-1].BlockHash()
	}
	b := wire.NewMsgBlock(&wire.BlockHeader{Version: 1, PrevBlock: prev, Bits: r.params.PowLimitBits,
		Timestamp: time.Unix(time.Now().Add(-time.Hour).Unix(), 0)})
	coinbase := wire.NewMsgTx(1)
	coinbase.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, encode.RandomBytes(8), nil))
	coinbase.AddTxOut(wire.NewTxOut(1e8, []byte{0x51}))
	for _, tx := range append([]*wire.MsgTx{coinbase}, txs...) {
		if err := b.AddTransaction(tx); err != nil {
			r.Fatal(err)
		}
	}
	r.blocks = append(r.blocks, b)
	r.writeHeaders(r.dir, r.blocks[len(r.blocks)-1:])
}

func (r *tKeptRig) writeHeaders(dir string, blocks []*wire.MsgBlock) {
	r.Helper()
	headers := make([]*wire.BlockHeader, len(blocks))
	for i, b := range blocks {
		headers[i] = &b.Header
	}
	writeHeaders(r.T, dir, r.params, headers)
}

// serve gives the chain service the blocks, so that it asks no peer for them.
func (r *tKeptRig) serve(cl *neutrino.ChainService) {
	r.Helper()
	for i, b := range r.blocks {
		spent := r.spent // as if each block spends them all
		if spent == nil {
			spent = [][]byte{r.coins.TxOut[1].PkScript}
		}
		filter, err := builder.BuildBasicFilter(b, spent)
		if err != nil {
			r.Fatal(err)
		}
		hash := b.BlockHash()
		if _, err = cl.FilterCache.Put(neutrino.FilterCacheKey{BlockHash: hash, FilterType: filterdb.RegularFilter}, &neutrino.CacheableFilter{Filter: filter}); err != nil {
			r.Fatal(err)
		}
		block := ltcutil.NewBlock(b)
		block.SetHeight(int32(i + 1))
		for _, typ := range []wire.InvType{wire.InvTypeBlock, wire.InvTypeWitnessBlock} {
			if _, err = cl.BlockCache.Put(*wire.NewInvVect(typ, &hash), &neutrino.CacheableBlock{Block: block}); err != nil {
				r.Fatal(err)
			}
		}
	}
}

// sync waits until the wallet has read all blocks and has started its rescan.
func (r *tKeptRig) sync() {
	r.Helper()
	r.serve(r.w.cl)
	r.waitFor("the sync", func() bool {
		r.w.chainClient.mtx.Lock()
		defer r.w.chainClient.mtx.Unlock()
		return r.w.chainClient.rescanned && r.w.SyncedTo().Height == int32(len(r.blocks))
	})
}

func (r *tKeptRig) waitFor(what string, done func() bool) {
	r.Helper()
	for start := time.Now(); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > 40*time.Second {
			r.Fatalf("no end of the wait for %s", what)
		}
	}
}

func (r *tKeptRig) connect(peers ...*tPeer) {
	r.Helper()
	want := int(r.w.cl.ConnectedCount()) + len(peers)
	for _, peer := range peers {
		if err := r.w.cl.ConnectNode(peer.listen(r.T, r.params), true); err != nil {
			r.Fatal(err)
		}
	}
	r.waitFor("the peers", func() bool { return int(r.w.cl.ConnectedCount()) >= want })
}

// spend makes a transaction that spends a coin and pays the wallet nothing.
func (r *tKeptRig) spend(coin uint32, value int64) *wire.MsgTx {
	hash := r.coins.TxHash()
	return tKeptTx(wire.NewOutPoint(&hash, coin+1), nil, value, []byte{0x51})
}

func tKeptTx(spends *wire.OutPoint, witness [][]byte, value int64, pkScript []byte) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(spends, nil, witness))
	tx.AddTxOut(wire.NewTxOut(value, pkScript))
	return tx
}

// send sends the transaction as a trade or a user does.
func (r *tKeptRig) send(tx *wire.MsgTx) error {
	done := make(chan error, 1)
	go func() { done <- r.w.Wallet.PublishTransaction(tx, "") }()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second): // as the driver does
		return nil
	}
}

// height returns the height of the transaction's block, -1 while it is pending,
// or -2 if the wallet does not have it.
func (r *tKeptRig) height(tx *wire.MsgTx) int32 {
	hash := btcchainhash.Hash(tx.TxHash())
	details, err := r.w.WalletTransaction(&hash)
	if err != nil {
		return -2
	}
	return details.Block.Height
}

// checkPending checks that the transaction is pending, and that the balance is
// without the coins which are spent.
func (r *tKeptRig) checkPending(tx *wire.MsgTx, spent int) {
	r.Helper()
	if h := r.height(tx); h != -1 {
		r.Fatalf("height %d of a transaction that should be pending", h)
	}
	r.checkBalance(spent)
}

func (r *tKeptRig) checkBalance(spent int) {
	r.Helper()
	bal, err := r.w.CalculateAccountBalances(0, 0)
	if want := btcutil.Amount(tCoins-spent) * 1e8; err != nil || bal.Total != want {
		r.Fatalf("balance %v, want %v, error %v", bal.Total, want, err)
	}
}

const (
	tCoins = 4
	tNever = time.Hour // no pending transaction is sent again
)

// TestSentTxStaysPending checks that a transaction which spends the wallet's coin
// stays pending whatever a peer answers, at once or after the send has returned.
func TestSentTxStaysPending(t *testing.T) {
	r := newKeptRig(t, tNever)
	other := refusing(tInvalid, false)
	r.connect(&tPeer{asks: true}, other)
	for i, answer := range []*wire.MsgReject{tInvalid, tKnown, tConfirmed} {
		other.refuse.Store(answer)
		tx := r.spend(uint32(i), 5e7)
		if err := r.send(tx); err != nil {
			t.Fatalf("%q: %v", answer.Reason, err)
		}
		r.checkPending(tx, i+1)
	}
	// Also after the send has returned.
	other.refuse.Store(tInvalid)
	r.connect(&tPeer{})
	tx := r.spend(3, 5e7)
	if err := r.send(tx); err != nil {
		t.Fatal(err)
	}
	r.checkPending(tx, 4) // here the record of an unsent swap ends
	time.Sleep(5 * time.Second)
	r.checkPending(tx, 4)
}

// TestPendingTxSentAgain checks that refused transactions are sent again in turn, to
// a peer that the wallet connects to later.
func TestPendingTxSentAgain(t *testing.T) {
	r := newKeptRig(t, time.Second)
	first, later := refusing(tInvalid, true), &tPeer{asks: true}
	r.connect(first)
	txs := []*wire.MsgTx{r.spend(0, 5e7), r.spend(1, 5e7)}
	for _, tx := range txs {
		if err := r.send(tx); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(peer *tPeer, times int) {
		t.Helper()
		taken := make(map[chainhash.Hash]int)
		for timeout := time.After(40 * time.Second); taken[txs[0].TxHash()] < times || taken[txs[1].TxHash()] < times; {
			select {
			case got := <-peer.taken:
				taken[got.TxHash()]++
			case <-timeout:
				t.Fatalf("not sent %d times each: %v", times, taken)
			}
		}
		for _, tx := range txs {
			r.checkPending(tx, 2)
		}
	}
	wait(first, 2) // though it has refused each
	r.connect(later)
	wait(later, 1)
}

// TestPendingTxAtStart checks that a transaction which is still pending at the
// wallet's next start stays so, whatever a peer answers then, until a block has it
// or has another spend of its coin, though the wallet was stopped when the block
// came.
func TestPendingTxAtStart(t *testing.T) {
	r := newKeptRig(t, tNever)
	r.connect(&tPeer{asks: true})
	txs := []*wire.MsgTx{r.spend(0, 5e7), r.spend(1, 5e7)}
	txs[1].AddTxIn(r.spend(2, 0).TxIn[0])
	for _, tx := range txs {
		if err := r.send(tx); err != nil {
			t.Fatal(err)
		}
	}
	r.w.Stop()
	r.start()
	peer := &tPeer{asks: true}
	r.connect(peer, refusing(tInvalid, false))
	r.sync()
	for range txs {
		select {
		case <-peer.taken:
		case <-time.After(20 * time.Second):
			t.Fatal("not sent at the start")
		}
	}
	time.Sleep(3 * time.Second)
	for _, tx := range txs {
		r.checkPending(tx, 3)
	}

	r.w.Stop()
	other := r.spend(2, 4e7)
	r.mine(txs[0], other, r.spend(3, 5e7)) // the last by another copy of the wallet
	r.start()
	r.sync()
	if h := r.height(txs[0]); h != 2 {
		t.Errorf("height %d of the transaction in block 2", h)
	}
	if h := r.height(other); h != 2 {
		t.Errorf("height %d of the other spend in block 2", h)
	}
	if h := r.height(txs[1]); h != -2 {
		t.Errorf("height %d of a transaction whose coin is spent", h)
	}
	r.checkBalance(3)
}

// TestLostRefundAtStart checks that a pending refund, and a pending redemption of two
// contracts, end at the wallet's next start if a block has another spend of a contract.
func TestLostRefundAtStart(t *testing.T) {
	r := newKeptRig(t, tNever)
	r.connect(&tPeer{asks: true})
	redeem, refund, _ := r.tDEXTxs()
	second, _, _ := r.tDEXTxs()
	second.TxIn[0].PreviousOutPoint.Index = 1
	redeem.AddTxIn(second.TxIn[0])
	pending := []*wire.MsgTx{redeem, refund}
	var won []*wire.MsgTx
	for _, tx := range pending {
		if err := r.send(tx); err != nil {
			t.Fatal(err)
		}
		in := tx.TxIn[len(tx.TxIn)-1]
		script := chainhash.HashB(in.Witness[len(in.Witness)-1])
		if tx == redeem { // its script alone must make the wallet fetch the block
			r.spent = [][]byte{append([]byte{0, 32}, script...)} // P2WSH
		}
		won = append(won, tKeptTx(&in.PreviousOutPoint, nil, 1e6, []byte{0x51}))
	}
	r.w.Stop()
	r.mine(won...)
	r.start()
	r.sync()
	for i, tx := range pending {
		if got, lost := r.height(won[i]), r.height(tx); got != 2 || lost != -2 {
			t.Errorf("%d: the other spend at height %d, ours at %d", i, got, lost)
		}
	}
	r.checkBalance(0)
}

// TestRescanFindsPendingTx checks that a rescan which is told of no address and no
// coin reports the block of a pending transaction, as when that block comes after
// the wallet's start.
func TestRescanFindsPendingTx(t *testing.T) {
	r := newKeptRig(t, tNever)
	tx := r.spend(0, 5e7)
	if err := r.send(tx); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	hash := r.blocks[0].BlockHash()
	b := wire.NewMsgBlock(&wire.BlockHeader{Version: 1, PrevBlock: hash, Bits: r.params.PowLimitBits,
		Timestamp: time.Unix(time.Now().Add(-time.Hour).Unix(), 0)})
	if err := b.AddTransaction(tx); err != nil {
		t.Fatal(err)
	}
	r.blocks = append(r.blocks, b)
	r.newDB(dir).Close()
	r.writeHeaders(dir, r.blocks)
	db := r.newDB(dir)
	defer db.Close()
	cl, err := neutrino.NewChainService(neutrino.Config{DataDir: dir, Database: db, ChainParams: *r.params})
	if err != nil {
		t.Fatal(err)
	}
	defer btc.CloseHeaderFiles(cl.BlockHeaders, cl.RegFilterHeaders)
	defer cl.Stop()
	r.serve(cl)
	c := &stoppableClient{NeutrinoClient: chain.NewNeutrinoClient(r.params, cl), headers: &stoppableHeaders{BlockHeaderStore: cl.BlockHeaders},
		wallet: r.w.Wallet, db: new(openTxDB), log: tLogger}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer c.Stop()
	if err := c.Rescan(r.params.GenesisHash, nil, nil); err != nil {
		t.Fatal(err)
	}
	for timeout := time.After(20 * time.Second); ; {
		select {
		case n := <-c.Notifications():
			if n, is := n.(chain.FilteredBlockConnected); is && len(n.RelevantTxs) > 0 {
				if got := n.RelevantTxs[0].Hash; got != tx.TxHash() || n.Block.Height != 2 {
					t.Fatalf("found %s in block %d", got, n.Block.Height)
				}
				return
			}
		case <-timeout:
			t.Fatal("not found")
		}
	}
}

func (r *tKeptRig) newDB(dir string) walletdb.DB {
	r.Helper()
	db, err := walletdb.Create("bdb", filepath.Join(dir, neutrinoDBName), true, dbTimeout)
	if err != nil {
		r.Fatal(err)
	}
	return db
}

// tDEXTxs are a redemption and the refunds of a swap and of a bond, which spend
// no coin of the wallet and pay it.
func (r *tKeptRig) tDEXTxs() (redeem, refund, bondRefund *wire.MsgTx) {
	r.Helper()
	pkScript := payTo(r.T, r.addr)
	sig, pubkey := encode.RandomBytes(73), encode.RandomBytes(33)
	secret, lockTime := encode.RandomBytes(32), time.Now().Add(-time.Hour)
	addr, err := btcutil.NewAddressWitnessPubKeyHash(encode.RandomBytes(20), dexltc.RegressionNetParams)
	if err != nil {
		r.Fatal(err)
	}
	contract, err := dexbtc.MakeContract(addr, addr, encode.RandomBytes(32), lockTime.Unix(), true, dexltc.RegressionNetParams)
	if err != nil {
		r.Fatal(err)
	}
	bond, err := dexbtc.MakeBondScript(0, uint32(lockTime.Unix()), encode.RandomBytes(20))
	if err != nil {
		r.Fatal(err)
	}
	redeem = tKeptTx(&wire.OutPoint{Hash: chainhash.Hash{2}}, dexbtc.RedeemP2WSHContract(contract, sig, pubkey, secret), 1e6, pkScript)
	refund = tKeptTx(&wire.OutPoint{Hash: chainhash.Hash{3}}, dexbtc.RefundP2WSHContract(contract, sig, pubkey), 1e6, pkScript)
	bondRefund = tKeptTx(&wire.OutPoint{Hash: chainhash.Hash{4}}, dexbtc.RefundBondScriptSegwit(bond, sig, pubkey), 1e6, pkScript)
	refund.LockTime, bondRefund.LockTime = uint32(lockTime.Unix()), uint32(lockTime.Unix())
	return redeem, refund, bondRefund
}

// TestRefusedDEXTxs checks that a refused refund stays pending, as a maker's or a
// bond's is made only once, and that a refused redemption does not, as another one is then made.
func TestRefusedDEXTxs(t *testing.T) {
	r := newKeptRig(t, tNever)
	r.connect(refusing(tInvalid, true))
	redeem, refund, bondRefund := r.tDEXTxs()
	if err := r.send(redeem); err == nil || r.height(redeem) != -2 {
		t.Fatalf("redemption: error %v, height %d", err, r.height(redeem))
	}
	if err := r.send(refund); err != nil || r.height(refund) != -1 {
		t.Fatalf("refund: error %v, height %d", err, r.height(refund))
	}
	if err := r.send(bondRefund); err != nil || r.height(bondRefund) != -1 {
		t.Fatalf("bond refund: error %v, height %d", err, r.height(bondRefund))
	}
	// One that the wallet does not have is not told as sent.
	if _, err := r.w.chainClient.SendRawTransaction(tKeptTx(&wire.OutPoint{Hash: chainhash.Hash{5}}, nil, 1e6, []byte{0x51}), false); err == nil {
		t.Fatal("no error for a refused transaction that the wallet does not have")
	}
}

// TestRedeemSpentMeanwhile checks that a refused redemption stays pending if its
// output was spent before the refusal came, as that spend would go too.
func TestRedeemSpentMeanwhile(t *testing.T) {
	r := newKeptRig(t, tNever)
	r.connect(&tPeer{}, refusing(tInvalid, true)) // the silent one delays the answer
	redeem, _, _ := r.tDEXTxs()
	if err := r.send(redeem); err != nil {
		t.Fatal(err)
	}
	hash := redeem.TxHash()
	spend := tKeptTx(wire.NewOutPoint(&hash, 0), nil, 5e5, []byte{0x51})
	if err := r.send(spend); err != nil {
		t.Fatal(err)
	}
	time.Sleep(11 * time.Second) // both answers
	if got, spent := r.height(redeem), r.height(spend); got != -1 || spent != -1 {
		t.Fatalf("redemption at height %d, the spend of its output at %d", got, spent)
	}
}

// tFirst changes the transaction until its hash sorts before those of the others.
func tFirst(tx *wire.MsgTx, others ...*wire.MsgTx) {
	for slices.ContainsFunc(others, func(other *wire.MsgTx) bool {
		a, b := tx.TxHash(), other.TxHash()
		return bytes.Compare(a[:], b[:]) >= 0
	}) {
		tx.TxOut[0].Value--
	}
}

// TestNextPending checks that the pending transactions which the wallet or a trade
// has sent get their turns, and that one which only pays the wallet does not.
func TestNextPending(t *testing.T) {
	r := newKeptRig(t, tNever)
	c := r.w.chainClient
	if tx := c.nextPending(chainhash.Hash{}); tx != nil {
		t.Fatalf("%s is next with none pending", tx.TxHash())
	}
	redeem, refund, bondRefund := r.tDEXTxs()
	payment := tKeptTx(&wire.OutPoint{Hash: chainhash.Hash{6}}, [][]byte{encode.RandomBytes(72), encode.RandomBytes(33)}, 1e6, payTo(t, r.addr))
	payment.LockTime = 1
	want := make(map[chainhash.Hash]bool)
	send := r.spend(0, 5e7)
	tFirst(payment, send, redeem, refund, bondRefund)
	for _, tx := range []*wire.MsgTx{send, redeem, refund, bondRefund, payment} {
		if err := r.w.Wallet.PublishTransaction(tx, ""); err != nil {
			t.Fatal(err)
		}
		if tx != payment {
			want[tx.TxHash()] = true
		}
	}
	var last chainhash.Hash
	for range 2 { // rounds
		got := make(map[chainhash.Hash]bool)
		for range want {
			last = c.nextPending(last).TxHash()
			if !want[last] || got[last] {
				t.Fatalf("%s is next, after %v", last, got)
			}
			got[last] = true
		}
	}
	c.rescanned = false
	if tx := c.nextPending(last); tx != nil {
		t.Fatalf("%s is next before the first rescan", tx.TxHash())
	}
}

// TestPendingReadError checks that no block is scanned without the coins of the
// pending transactions, if those cannot be read.
func TestPendingReadError(t *testing.T) {
	w := tEmptyWallet(t, &chaincfg.RegressionNetParams)
	c := &stoppableClient{wallet: w, log: tLogger}
	cs := &tSender{err: errors.New("refused")}
	c.NeutrinoClient = &chain.NeutrinoClient{CS: cs}
	// What pays to a script hash may be a late swap. A redemption or a refund does not.
	swap := tKeptTx(&wire.OutPoint{}, nil, 1e8, append([]byte{0, 32}, make([]byte, 32)...))
	swap.AddTxOut(wire.NewTxOut(1e7, append([]byte{0, 20}, make([]byte, 20)...))) // its change
	refund := tKeptTx(&wire.OutPoint{}, nil, 1e8, append([]byte{0, 20}, make([]byte, 20)...))
	if _, err := c.SendRawTransaction(swap, false); err == nil || cs.sent != 1 {
		t.Errorf("%d sent while the wallet can be read, error %v", cs.sent, err)
	}
	cs.sent = 0
	label := func() error { return (&ltcSPVWallet{Wallet: w}).LabelSwap(&btcchainhash.Hash{}, time.Now()) }
	if err := walletdb.Update(w.Database(), func(tx walletdb.ReadWriteTx) error {
		return tx.ReadWriteBucket([]byte("wtxmgr")).Put([]byte("l"), []byte{1}) // in the place of the labels
	}); err != nil {
		t.Fatal(err)
	}
	if err := label(); err == nil {
		t.Error("no error for a label that is not stored")
	}
	if err := w.Database().Close(); err != nil {
		t.Fatal(err)
	}
	for i, tx := range []*wire.MsgTx{swap, refund} {
		if hash, err := c.SendRawTransaction(tx, false); err != nil || *hash != tx.TxHash() || cs.sent != i {
			t.Errorf("%d: %v, %d sent, error %v", i, hash, cs.sent, err)
		}
	}
	c.NeutrinoClient = nil // no client to scan with
	if _, err := c.FilterBlocks(&chain.FilterBlocksRequest{}); err == nil {
		t.Error("no error from FilterBlocks")
	}
	if err := c.Rescan(chaincfg.RegressionNetParams.GenesisHash, nil, nil); err == nil || c.rescanned {
		t.Errorf("rescanned %t, error %v", c.rescanned, err)
	}
	if err := label(); err == nil {
		t.Error("no error from LabelSwap")
	}
}

// tSender is a chain service that can only send.
type tSender struct {
	chain.NeutrinoChainService
	sent int
	err  error
}

func (cs *tSender) SendTransaction(*wire.MsgTx) error {
	cs.sent++
	return cs.err
}

// TestResendPendingEnds checks that nothing is sent again after the stop.
func TestResendPendingEnds(t *testing.T) {
	c := &stoppableClient{headers: new(stoppableHeaders)}
	ended := make(chan struct{})
	go func() {
		c.resendPending(time.Millisecond)
		close(ended)
	}()
	c.headers.stopped.Store(true)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("goes on after the stop")
	}
}

// TestDeletable checks which pending transactions the wallet may delete.
func TestDeletable(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*wtxmgr.TxDetails)
		want   bool
	}{
		{"redemption", func(*wtxmgr.TxDetails) {}, true},
		{"in a block", func(tx *wtxmgr.TxDetails) { tx.Block.Height = 0 }, false},
		{"spends a coin", func(tx *wtxmgr.TxDetails) { tx.Debits = make([]wtxmgr.DebitRecord, 1) }, false},
		{"refund", func(tx *wtxmgr.TxDetails) { tx.MsgTx.LockTime = 1 }, false},
		{"late swap", func(tx *wtxmgr.TxDetails) {
			tx.Debits, tx.Label = make([]wtxmgr.DebitRecord, 1), btc.SwapLabel(time.Now().Add(-time.Minute))
		}, true},
		{"late swap in a block", func(tx *wtxmgr.TxDetails) { tx.Block.Height, tx.Label = 0, btc.SwapLabel(time.Now().Add(-time.Minute)) }, false},
		{"late swap, its change is spent", func(tx *wtxmgr.TxDetails) {
			tx.Credits[0].Spent, tx.Label = true, btc.SwapLabel(time.Now().Add(-time.Minute))
		}, false},
		{"its output is spent", func(tx *wtxmgr.TxDetails) { tx.Credits[1].Spent = true }, false},
		{"a user's label", func(tx *wtxmgr.TxDetails) { tx.Debits, tx.Label = make([]wtxmgr.DebitRecord, 1), "1700000000" }, false},
		{"a label with no time", func(tx *wtxmgr.TxDetails) {
			tx.Debits, tx.Label = make([]wtxmgr.DebitRecord, 1), strings.TrimRight(btc.SwapLabel(time.Now()), "0123456789")
		}, false},
	} {
		tx := &wtxmgr.TxDetails{Credits: make([]wtxmgr.CreditRecord, 2)}
		tx.Block.Height = -1
		tt.change(tx)
		if got := deletable(tx); got != tt.want {
			t.Errorf("%s: %t", tt.name, got)
		}
	}
}
