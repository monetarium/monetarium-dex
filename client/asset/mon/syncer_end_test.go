//go:build !harness && !vspd

package mon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	walleterrors "github.com/monetarium/monetarium-wallet/errors"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
	"github.com/monetarium/monetarium-wallet/wallet"
)

// tEndedSyncer is a syncer that has lost its last peer: it ends for good, and a
// call that needs a peer waits for one that cannot come.
type tEndedSyncer struct {
	spvSyncer
	calls int
	begun chan struct{}
	done  chan struct{}
}

func newTEndedSyncer() *tEndedSyncer {
	return &tEndedSyncer{begun: make(chan struct{}, 10), done: make(chan struct{})}
}

func (s *tEndedSyncer) wait(ctx context.Context) error {
	s.calls++
	// As the wallet's peers do. Made after the syncer has ended, it would have the
	// syncer's error, so it comes before the test is told.
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	s.begun <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

func (s *tEndedSyncer) Blocks(ctx context.Context, _ []*chainhash.Hash) ([]*wire.MsgBlock, error) {
	return nil, s.wait(ctx)
}

func (s *tEndedSyncer) Done() <-chan struct{} { return s.done }

func (s *tEndedSyncer) Err() error { return walleterrors.E(walleterrors.NoPeers) }

// tWaitingWallet waits for the network in the calls that are given a syncer.
type tWaitingWallet struct {
	*tDcrWallet
}

func (w *tWaitingWallet) PublishTransaction(ctx context.Context, _ *wire.MsgTx, n wallet.NetworkBackend) (*chainhash.Hash, error) {
	return nil, n.(*tEndedSyncer).wait(ctx)
}

func (w *tWaitingWallet) PurchaseTickets(ctx context.Context, n wallet.NetworkBackend, _ *wallet.PurchaseTicketsRequest) (*wallet.PurchaseTicketsResponse, error) {
	return nil, n.(*tEndedSyncer).wait(ctx)
}

func (w *tWaitingWallet) RescanProgressFromHeight(ctx context.Context, n wallet.NetworkBackend, _ int32, c chan<- wallet.RescanProgress) {
	defer close(c)
	c <- wallet.RescanProgress{Err: n.(*tEndedSyncer).wait(ctx)}
}

func tShortNetworkTry(t *testing.T, d time.Duration) {
	was := networkTryLimit
	networkTryLimit = d
	t.Cleanup(func() { networkTryLimit = was })
}

// TestSyncerEnds checks that no call keeps the wallet from its next syncer while it
// waits for the network, and which of them end by themselves on a syncer that has
// ended.
func TestSyncerEnds(t *testing.T) {
	for _, tt := range []struct {
		name  string
		call  func(ctx context.Context, w *spvWallet) error
		waits bool // for its own context only
	}{
		{name: "publish", call: func(ctx context.Context, w *spvWallet) error {
			_, err := w.SendRawTransaction(ctx, wire.NewMsgTx(), false)
			return err
		}},
		{name: "rescan", call: func(ctx context.Context, w *spvWallet) error {
			c := make(chan wallet.RescanProgress, 1)
			w.rescan(ctx, 0, c)
			return (<-c).Err
		}},
		{name: "tickets", waits: true, call: func(ctx context.Context, w *spvWallet) error {
			_, err := w.PurchaseTickets(ctx, 1, "", "", false)
			return err
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w, dcrw := tNewSpvWallet()
			syncer := newTEndedSyncer()
			w.dcrWallet, w.spv = &tWaitingWallet{dcrw}, syncer
			ctx, cancel := context.WithCancel(tCtx)
			defer cancel()
			errC := make(chan error, 1)
			go func() { errC <- tt.call(ctx, w) }()
			select {
			case <-syncer.begun:
			case err := <-errC:
				t.Fatalf("no call: %v", err)
			}
			if !w.spvMtx.TryLock() {
				t.Fatal("the wallet cannot take its next syncer")
			}
			w.spvMtx.Unlock()
			ends := func(what string) {
				t.Helper()
				select {
				case err := <-errC:
					if err == nil {
						t.Fatal("no error")
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("the call does not end: %s", what)
				}
			}
			if tt.waits {
				cancel()
				ends("canceled")
				return
			}
			close(syncer.done)
			ends("its syncer has ended")
			go func() { errC <- tt.call(ctx, w) }()
			ends("begun before the next syncer")
		})
	}
}

// TestGetBlockNextSyncer checks that a download on a syncer that has ended goes on
// with the next one, and ends with the caller's context or at another error.
func TestGetBlockNextSyncer(t *testing.T) {
	if networkTryLimit < 30*time.Second || networkTryLimit > 2*time.Minute { // a peer has 30 s for a block
		t.Fatalf("a download has %v on one syncer", networkTryLimit)
	}
	tShortNetworkTry(t, 100*time.Millisecond)
	w, dcrw := tNewSpvWallet()
	blk := &wire.MsgBlock{Header: wire.BlockHeader{Height: 5}}
	hash := blk.BlockHash()
	dcrw.spvBlocks = []*wire.MsgBlock{blk}
	syncer := newTEndedSyncer()
	w.spv = syncer

	got := make(chan error, 1)
	go func() {
		found, err := w.GetBlock(tCtx, &hash)
		if err == nil && found.BlockHash() != hash {
			err = errors.New("wrong block")
		}
		got <- err
	}()
	<-syncer.begun
	select {
	case <-syncer.begun: // still the ended one, which is asked again
	case <-time.After(5 * time.Second):
		t.Fatal("the download is not tried again")
	}
	if !w.spvMtx.TryLock() {
		t.Fatal("the wallet cannot take its next syncer")
	}
	w.spv = dcrw
	w.spvMtx.Unlock()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("error with the next syncer: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the download does not go on")
	}

	other := chainhash.Hash{1}
	w.spv = syncer
	networkTryLimit = 5 * time.Second
	ctx, cancel := context.WithTimeout(tCtx, 30*time.Millisecond)
	defer cancel()
	calls, start := syncer.calls, time.Now()
	_, err := w.GetBlock(ctx, &other)
	if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || syncer.calls != calls+1 || took > 4*time.Second {
		t.Fatalf("the caller's time is up: %d calls in %v, error %v", syncer.calls-calls, took, err)
	}
	dcrw.spvBlocksErr = errors.New("test error")
	w.spv = dcrw
	if _, err := w.GetBlock(tCtx, &other); !errors.Is(err, dcrw.spvBlocksErr) {
		t.Fatalf("wrong error %v", err)
	}
}

// tNotRPC is a wallet that is not known as an RPC wallet, as the built-in one.
type tNotRPC struct{ *rpcWallet }

// tConfirmLost calls ConfirmRedemption for a redemption that the wallet does not have,
// or still has as unmined. The error is also not nil if that one is kept.
func tConfirmLost(t *testing.T, w *ExchangeWallet, node *tRPCClient, r *asset.Redemption, unmined bool) (dex.Bytes, error) {
	swapHash, vout, err := decodeCoinID(r.Spends.Coin.ID())
	if err != nil {
		t.Fatal(err)
	}
	ours := makeRawTx([]*wire.TxIn{makeRPCVin(swapHash, vout, randBytes(100))}, []dex.Bytes{tP2PKHScript})
	ours.TxOut[0].Value = 7 // not the hash of the one that is mined
	oursHex, err := msgTxToHex(ours)
	if err != nil {
		t.Fatal(err)
	}
	node.walletTxFn = func() (*walletjson.GetTransactionResult, error) {
		if unmined {
			return &walletjson.GetTransactionResult{Hex: oursHex}, nil
		}
		return nil, asset.CoinNotFoundError
	}
	h := ours.TxHash()
	id := toCoinID(&h, 0)
	st, err := w.ConfirmRedemption(id, r, 10)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(st.CoinID, id) {
		return nil, errors.New("the lost redemption is kept")
	}
	return st.CoinID, nil
}

// TestSpentCheckLimit checks that a refund, and the look at a lost redeem, do not
// wait for the network without end: core ticks the server's other trades after
// them. A block has more time there than in core's short checks. An RPC wallet has
// no limit, as its scan for the contract would begin again each time.
func TestSpentCheckLimit(t *testing.T) {
	lockTime := time.Now().Add(-time.Hour)
	secretHash := sha256.Sum256(randBytes(32))
	contract, err := dexmon.MakeContract(tPKHAddr.String(), tPKHAddr.String(), secretHash[:], lockTime.Unix(), tChainParams)
	if err != nil {
		t.Fatal(err)
	}
	scriptAddr, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
	_, pkScript := scriptAddr.PaymentScript()
	inputs, outputs := []*wire.TxIn{makeRPCVin(&chainhash.Hash{}, 0, randBytes(100))}, []dex.Bytes{pkScript}
	contractTx := makeRawTx(inputs, outputs)
	txHash := contractTx.TxHash()
	txHex, err := makeTxHex(inputs, outputs)
	if err != nil {
		t.Fatal(err)
	}
	refund := func(w *ExchangeWallet, _ *tRPCClient) error {
		_, err := w.Refund(toCoinID(&txHash, 0), contract, 10)
		return err
	}
	redemption := &asset.Redemption{Spends: &asset.AuditInfo{Coin: newOutput(&txHash, 0, 1e8, wire.TxTreeRegular), Contract: contract, Expiration: lockTime, SecretHash: secretHash[:]}}
	confirm := func(unmined bool) func(*ExchangeWallet, *tRPCClient) error {
		return func(w *ExchangeWallet, node *tRPCClient) error {
			_, err := tConfirmLost(t, w, node, redemption, unmined)
			return err
		}
	}
	for _, tt := range []struct {
		name     string
		rpc, spv bool
		refund   bool
		call     func(*ExchangeWallet, *tRPCClient) error
	}{
		{"refund", false, true, true, refund},
		{"lost redeem", false, true, false, confirm(false)},
		{"lost redeem, unmined in the wallet", false, true, false, confirm(true)},
		{"refund, RPC wallet", true, true, true, refund},
		{"lost redeem, RPC wallet", true, true, false, confirm(false)},
		{"lost redeem, unmined in the RPC wallet", true, true, false, confirm(true)},
		{"refund, RPC wallet on a full node", true, false, true, refund},
		{"lost redeem, RPC wallet on a full node", true, false, false, confirm(false)},
	} {
		t.Run(tt.name+", wallet closed", func(t *testing.T) {
			w, node, shutdown := tNewWalletMonitorBlocks(false)
			defer shutdown()
			hash, _ := node.blockchain.addRawTx(1, contractTx)
			w.currentTip.Store(&block{height: 1, hash: hash})
			node.walletTxFn = func() (*walletjson.GetTransactionResult, error) {
				return &walletjson.GetTransactionResult{Hex: txHex, Confirmations: 1}, nil
			}
			rpcw := w.wallet.(*rpcWallet)
			rpcw.spvMode = tt.spv
			ended := false
			rpcw.rpcClient = &tHookedNode{tRPCClient: node, onBlock: func(ctx context.Context) error {
				shutdown()
				select {
				case <-ctx.Done():
					ended = true
				case <-time.After(5 * time.Second):
				}
				return tErr
			}}
			if !tt.rpc {
				w.wallet = tNotRPC{rpcw}
			}
			if err := tt.call(w, node); err == nil || !ended {
				t.Errorf("ended %t, error %v", ended, err)
			}
		})
		t.Run(tt.name, func(t *testing.T) {
			wallet, node, shutdown := tNewWalletMonitorBlocks(false)
			defer shutdown()
			node.blockchain.addRawTx(1, contractTx)
			spendTx := makeRawTx([]*wire.TxIn{makeRPCVin(&txHash, 0, randBytes(100))}, []dex.Bytes{tP2PKHScript})
			hash, _ := node.blockchain.addRawTx(2, spendTx)
			wallet.currentTip.Store(&block{height: 2, hash: hash})
			node.walletTxFn = func() (*walletjson.GetTransactionResult, error) {
				return &walletjson.GetTransactionResult{Hex: txHex, Confirmations: 1}, nil
			}
			fetches := 0 // the contract's block, its spender's
			rpcw := wallet.wallet.(*rpcWallet)
			rpcw.spvMode = tt.spv
			rpcw.rpcClient = &tHookedNode{tRPCClient: node, onBlock: func(ctx context.Context) error {
				end, limited := ctx.Deadline()
				if limited == tt.rpc || limited && (time.Until(end) > time.Minute || time.Until(end) < 30*time.Second) {
					t.Errorf("fetch %d has until %v", fetches, end)
				}
				fetches++
				return nil
			}}
			if !tt.rpc {
				wallet.wallet = tNotRPC{rpcw}
			}
			if err := tt.call(wallet, node); errors.Is(err, context.DeadlineExceeded) || !tt.refund && err != nil || fetches < 2 {
				t.Errorf("%d fetches, error %v", fetches, err)
			}
		})
	}
}

// TestSyncerPause checks that the next syncer does not start before a publish that
// ended with the last one has had time to drop its transaction, and that a wallet
// that closes does not wait for that.
func TestSyncerPause(t *testing.T) {
	was := syncerPause
	defer func() { syncerPause = was }()
	if was < 5*time.Second || was > 30*time.Second {
		t.Errorf("a pause of %v", was)
	}
	syncerPause = 100 * time.Millisecond
	w, _ := tNewSpvWallet()
	ctx, cancel := context.WithCancel(tCtx)
	defer cancel()
	var ended time.Time
	runs := 0
	w.spvLoop(ctx, func(context.Context) error {
		if runs++; runs > 1 && time.Since(ended) < syncerPause {
			t.Errorf("the next syncer after %v", time.Since(ended))
		}
		if runs == 3 {
			syncerPause = time.Minute
			time.AfterFunc(10*time.Millisecond, cancel)
		}
		ended = time.Now()
		return errors.New("no peers")
	})
	if runs != 3 || time.Since(ended) > 10*time.Second {
		t.Errorf("%d syncers, the loop ended after %v", runs, time.Since(ended))
	}
}

// TestSendSyncerEnds checks that a user's send whose syncer ends under way is not
// reported as failed: the next syncer may have sent it before the wallet dropped it.
func TestSendSyncerEnds(t *testing.T) {
	native := func() (*ExchangeWallet, *spvWallet, *tDcrWallet, func()) {
		w, dcrw, shutdown := tNewNativeWallet()
		return w.ExchangeWallet, w.spvw, dcrw, shutdown
	}
	host := func() (*ExchangeWallet, *spvWallet, *tDcrWallet, func()) {
		w, dcrw, shutdown := tNewHostWallet()
		return w, w.wallet.(*hostSPVWallet).spvWallet, dcrw, shutdown
	}
	for name, newWallet := range map[string]func() (*ExchangeWallet, *spvWallet, *tDcrWallet, func()){"built-in": native, "host": host} {
		t.Run(name, func(t *testing.T) {
			w, spvw, dcrw, shutdown := newWallet()
			defer shutdown()
			dcrw.unspents = []*walletjson.ListUnspentResult{{TxID: tTxID, Address: tPKHAddr.String(), Account: tAcctName,
				Amount: toCoinStr(1), Confirmations: 5, ScriptPubKey: hex.EncodeToString(tP2PKHScript), Spendable: true}}
			dcrw.txDetailsErr = walleterrors.E(walleterrors.NotExist)
			syncer := newTEndedSyncer()
			spvw.dcrWallet, spvw.spv = &tWaitingWallet{dcrw}, syncer
			go func() {
				<-syncer.begun
				close(syncer.done)
			}()
			_, err := w.Send(tPKHAddr.String(), 5e7, optimalFeeRate)
			var maybe *asset.TxMaybeSentError
			if !errors.As(err, &maybe) || maybe.TxID == "" {
				t.Errorf("not said that it may be out: %v", err)
			}
		})
	}
}

// TestSpentCheckSlowBlock checks that a refund goes out, and a lost redeem's spender
// is found, though the scan for the contract has used up the limit, or a part of it,
// and the blocks then take longer than what is left, as after a long time off.
func TestSpentCheckSlowBlock(t *testing.T) {
	spent, conf := spentCheckTimeout, confCheckTimeout
	t.Cleanup(func() { spentCheckTimeout, confCheckTimeout = spent, conf })
	if conf < 2*time.Second || conf > 10*time.Second { // core's checks wait for it
		t.Fatalf("a short check has %v", conf)
	}
	spentCheckTimeout, confCheckTimeout = time.Second, 100*time.Millisecond
	const slow = 600 * time.Millisecond
	lockTime := time.Now().Add(-time.Hour)
	secret := randBytes(32)
	secretHash := sha256.Sum256(secret)
	contract, err := dexmon.MakeContract(tPKHAddr.String(), tPKHAddr.String(), secretHash[:], lockTime.Unix(), tChainParams)
	if err != nil {
		t.Fatal(err)
	}
	scriptAddr, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
	_, pkScript := scriptAddr.PaymentScript()
	inputs, outputs := []*wire.TxIn{makeRPCVin(&chainhash.Hash{}, 0, randBytes(100))}, []dex.Bytes{pkScript}
	contractTx := makeRawTx(inputs, outputs)
	contractTx.TxOut[0].Value = 1e8
	txHash := contractTx.TxHash()
	txHex, err := msgTxToHex(contractTx)
	if err != nil {
		t.Fatal(err)
	}
	redeem := makeRawTx([]*wire.TxIn{makeRPCVin(&txHash, 0, randBytes(100))}, []dex.Bytes{tP2PKHScript})
	refund := func(t *testing.T, w *ExchangeWallet, node *tRPCClient) {
		if _, err := w.Refund(toCoinID(&txHash, 0), contract, 10); err != nil || node.sentRawTx == nil || node.sentRawTx.TxIn[0].PreviousOutPoint.Hash != txHash {
			t.Errorf("no refund: %v", err)
		}
	}
	confirm := func(unmined bool) func(*testing.T, *ExchangeWallet, *tRPCClient) {
		return func(t *testing.T, w *ExchangeWallet, node *tRPCClient) {
			hash, _ := node.blockchain.addRawTx(3, redeem)
			w.currentTip.Store(&block{height: 3, hash: hash})
			redeemHash := redeem.TxHash()
			id, err := tConfirmLost(t, w, node, &asset.Redemption{Spends: &asset.AuditInfo{Coin: newOutput(&txHash, 0, 1e8, wire.TxTreeRegular),
				Contract: contract, Expiration: lockTime, SecretHash: secretHash[:]}}, unmined)
			if err != nil || !bytes.Equal(id, toCoinID(&redeemHash, 0)) {
				t.Errorf("spender %x, error %v", id, err)
			}
		}
	}
	for _, tt := range []struct {
		name   string
		scan   time.Duration
		blocks int // with the contract or its spend
		call   func(*testing.T, *ExchangeWallet, *tRPCClient)
	}{
		{"refund", spentCheckTimeout, 1, refund},
		{"refund, half of the limit left", spentCheckTimeout / 2, 1, refund},
		{"lost redeem", spentCheckTimeout, 2, confirm(false)},
		{"lost redeem, unmined in the wallet", spentCheckTimeout, 2, confirm(true)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w, node, shutdown := tNewWalletMonitorBlocks(false)
			t.Cleanup(shutdown)
			node.blockchain.addRawTx(1, contractTx)
			hash, _ := node.blockchain.addRawTx(2, dummyTx())
			w.currentTip.Store(&block{height: 2, hash: hash})
			node.walletTxFn = func() (*walletjson.GetTransactionResult, error) {
				return &walletjson.GetTransactionResult{Hex: txHex}, nil
			}
			node.changeAddr, node.newAddr = tPKHAddr, tPKHAddr
			privBytes, _ := hex.DecodeString("b07209eec1a8fb6cfe5cb6ace36567406971a75c330db7101fb21bc679bc5330")
			var err error
			if node.privWIF, err = dcrutil.NewWIF(privBytes, tChainParams.PrivateKeyID, dcrec.STEcdsaSecp256k1); err != nil {
				t.Fatal(err)
			}
			rpcw := w.wallet.(*rpcWallet)
			rpcw.spvMode = true
			scanned, fetched := false, 0
			rpcw.rpcClient = &tHookedNode{tRPCClient: node, onHeader: func(ctx context.Context) error {
				if _, limited := ctx.Deadline(); limited && !scanned { // the built-in wallet's reads ignore the limit
					scanned = true
					time.Sleep(tt.scan)
				}
				return nil
			}, onBlock: func(ctx context.Context) error {
				if fetched++; fetched > tt.blocks {
					return nil // the wallet keeps the blocks it has fetched
				}
				select {
				case <-time.After(slow):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			w.wallet = tNotRPC{rpcw}
			tt.call(t, w, node)
			if !scanned {
				t.Error("no scan")
			}
		})
	}
}

// TestScanFetchCanceled checks that a caller that cancels ends the fetch that has a
// limit of its own: a quit waits for core's checks.
func TestScanFetchCanceled(t *testing.T) {
	wallet, node, shutdown := tNewWalletMonitorBlocks(false)
	defer shutdown()
	contractTx := makeRawTx([]*wire.TxIn{makeRPCVin(&chainhash.Hash{}, 0, randBytes(100))}, []dex.Bytes{tP2PKHScript})
	txHash := contractTx.TxHash()
	hash, _ := node.blockchain.addRawTx(1, contractTx)
	wallet.currentTip.Store(&block{height: 1, hash: hash})
	ctx, cancel := context.WithTimeout(tCtx, confCheckTimeout)
	defer cancel()
	var canceled time.Time
	wallet.wallet.(*rpcWallet).rpcClient = &tHookedNode{tRPCClient: node, onBlock: func(fetchCtx context.Context) error {
		canceled = time.Now()
		cancel()
		<-fetchCtx.Done()
		return fetchCtx.Err()
	}}
	_, _, err := wallet.externalTxOutput(ctx, newOutPoint(&txHash, 0), tP2PKHScript, time.Time{})
	if canceled.IsZero() || err == nil || time.Since(canceled) > confCheckTimeout/2 {
		t.Fatalf("fetched %t, ended %v after the cancel: %v", !canceled.IsZero(), time.Since(canceled), err)
	}
}

// TestFindBondWalletClosed checks that the search for a bond ends with its wallet,
// and not only with core's context.
func TestFindBondWalletClosed(t *testing.T) {
	wallet, node, shutdown := tNewWalletMonitorBlocks(false)
	defer shutdown()
	node.walletTxFn = func() (*walletjson.GetTransactionResult, error) { return nil, asset.CoinNotFoundError }
	wallet.wallet.(*rpcWallet).rpcClient = &tHookedNode{tRPCClient: node, onBlock: func(ctx context.Context) error {
		shutdown()
		<-ctx.Done()
		return ctx.Err()
	}}
	ctx, cancel := context.WithTimeout(tCtx, 5*time.Second)
	defer cancel()
	if _, err := wallet.FindBond(ctx, toCoinID(tTxHash, 0), time.Time{}); err == nil || ctx.Err() != nil {
		t.Fatalf("the search goes on after its wallet is closed: %v", err)
	}
}

// TestRescanReaderLeaves checks that a rescan does not wait for good to report to a
// reader that has left.
func TestRescanReaderLeaves(t *testing.T) {
	spvw, dcrw := tNewSpvWallet()
	dcrw.makeBlocks(0, 20)
	updates := &tUpdatesWallet{tDcrWallet: dcrw, ended: make(chan struct{})}
	syncer := newTEndedSyncer()
	spvw.dcrWallet, spvw.spv = updates, syncer
	w := &NativeWallet{ExchangeWallet: &ExchangeWallet{wallet: spvw, log: spvw.log}, spvw: spvw}
	w.currentTip.Store(&block{height: 20})
	ctx, cancel := context.WithCancel(tCtx)
	updates.leave = cancel
	if err := w.Rescan(ctx, 0); err == nil {
		t.Fatal("no error")
	}
	select {
	case <-updates.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the rescan does not end")
	}
	w.wg.Wait()
}

// tUpdatesWallet reports the progress of a rescan after its reader has left.
type tUpdatesWallet struct {
	*tDcrWallet
	leave func()
	ended chan struct{}
}

func (w *tUpdatesWallet) RescanProgressFromHeight(_ context.Context, _ wallet.NetworkBackend, _ int32, c chan<- wallet.RescanProgress) {
	defer close(w.ended)
	defer close(c)
	w.leave()
	time.Sleep(50 * time.Millisecond) // the reader has left
	c <- wallet.RescanProgress{}
}
