//go:build !spvlive && !harness

package btc

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	"github.com/btcsuite/btcd/btcutil/gcs"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/lightninglabs/neutrino"
)

// tNoFilter fails the request for one block's filter.
type tNoFilter struct {
	SPVService
	bad atomic.Value // chainhash.Hash
}

func (c *tNoFilter) GetCFilter(h chainhash.Hash, ft wire.FilterType, opts ...neutrino.QueryOption) (*gcs.Filter, error) {
	if h == c.bad.Load() {
		return nil, tErr
	}
	return c.SPVService.GetCFilter(h, ft, opts...)
}

// TestRedemptionSearchMissedBlock checks that a search for a redemption that
// could not read a block ends with an error, unless it finds the redemption in
// another block, as a search reads each block only once.
func TestRedemptionSearchMissedBlock(t *testing.T) {
	runRubric(t, testRedemptionSearchMissedBlock)
}

func testRedemptionSearchMissedBlock(t *testing.T, segwit bool, walletType string) {
	wallet, node, shutdown := tNewWallet(segwit, walletType)
	shutdown() // the block watcher reports the blocks added below

	secret, _, pkScript, contract, addr, _, _ := makeSwapContract(segwit, time.Hour*12)
	otherScript, _ := txscript.PayToAddrScript(addr)
	var witness [][]byte
	var sigScript []byte
	if segwit {
		witness = dexbtc.RedeemP2WSHContract(contract, randBytes(73), randBytes(33), secret)
	} else {
		sigScript, _ = dexbtc.RedeemP2SHContract(contract, randBytes(73), randBytes(33), secret)
	}
	contractTx := makeRawTx([]dex.Bytes{pkScript}, []*wire.TxIn{dummyInput()})
	contractHash := contractTx.TxHash()
	coinID := ToCoinID(&contractHash, 0)
	txB, err := serializeMsgTx(contractTx)
	if err != nil {
		t.Fatal(err)
	}

	contractHeight := node.GetBestBlockHeight() + 1
	redeemHeight := contractHeight + 2
	contractBlock, _ := node.addRawTx(contractHeight, contractTx)
	mine := func(height int64, in *wire.TxIn) *BlockVector { // the filter matches the contract
		h, _ := node.addRawTx(height, makeRawTx([]dex.Bytes{otherScript}, []*wire.TxIn{in}))
		node.blockchainMtx.Lock()
		node.getCFilterScripts[*h] = [][]byte{pkScript}
		node.blockchainMtx.Unlock()
		return &BlockVector{Height: height, Hash: *h}
	}
	noBlock := func(h chainhash.Hash) {
		node.blockchainMtx.Lock()
		node.noBlock = h
		node.blockchainMtx.Unlock()
	}
	noHeight := func(block *BlockVector) (restore func()) {
		node.blockchainMtx.Lock()
		defer node.blockchainMtx.Unlock()
		h := node.mainchain[block.Height]
		delete(node.mainchain, block.Height)
		return func() {
			node.blockchainMtx.Lock()
			defer node.blockchainMtx.Unlock()
			node.mainchain[block.Height] = h
		}
	}

	// The wallet knows the contract's block unless unmined is set.
	var unmined atomic.Bool
	wallet.rf.getWalletTransaction = func(*chainhash.Hash) (*GetTransactionResult, error) {
		res := &GetTransactionResult{Bytes: txB}
		if !unmined.Load() {
			res.BlockHash = contractBlock.String()
		}
		return res, nil
	}
	type result struct {
		secret []byte
		err    error
	}
	// The mempool search comes last in a search.
	searched := make(chan struct{}, 100)
	wallet.rf.findRedemptionsInMempool = func(context.Context, map[OutPoint]*FindRedemptionReq) map[OutPoint]*FindRedemptionResult {
		searched <- struct{}{}
		return nil
	}

	waitSearched := func(running <-chan *result) {
		t.Helper()
		select {
		case <-searched:
		case res := <-running:
			t.Fatalf("search ended early: %+v", res)
		case <-time.After(5 * time.Second):
			t.Fatal("no search")
		}
	}

	find := func() <-chan *result {
		done := make(chan *result, 1)
		ctx, cancel := context.WithTimeout(tCtx, 3*time.Second)
		go func() {
			defer cancel()
			_, secret, err := wallet.FindRedemption(ctx, coinID, nil)
			if ctx.Err() != nil {
				done <- nil // still searching
				return
			}
			done <- &result{secret, err}
		}()
		return done
	}
	wantErr := func(what string, done <-chan *result) {
		t.Helper()
		if res := <-done; res == nil {
			t.Errorf("%s: the search goes on without the block", what)
		} else if res.err == nil {
			t.Errorf("%s: no error", what)
		}
	}
	wantSecret := func(what string, done <-chan *result) {
		t.Helper()
		if res := <-done; res == nil {
			t.Errorf("%s: redemption not found", what)
		} else if res.err != nil || !bytes.Equal(res.secret, secret) {
			t.Errorf("%s: secret %x, error %v", what, res.secret, res.err)
		}
	}

	// The redemption's block fails in a search that is already running.
	between := mine(contractHeight+1, dummyInput())
	wallet.reportNewTip(tCtx, between)
	running := find()
	waitSearched(running) // up to the tip
	redeemBlock := mine(redeemHeight, makeRPCVin(&contractHash, 0, sigScript, witness))
	noBlock(redeemBlock.Hash)
	wallet.reportNewTip(tCtx, redeemBlock)
	waitSearched(nil)
	noBlock(chainhash.Hash{})
	wallet.reportNewTip(tCtx, mine(redeemHeight+1, dummyInput()))
	wantErr("block, running search", running)
	wantSecret("new search", find())

	// A block fails in the first pass.
	noBlock(redeemBlock.Hash)
	wantErr("block", find())
	noBlock(chainhash.Hash{})
	restore := noHeight(redeemBlock)
	wantErr("block hash", find())
	restore()
	if spv, is := wallet.node.(*spvWallet); is {
		cl := &tNoFilter{SPVService: spv.cl}
		cl.bad.Store(redeemBlock.Hash)
		spv.cl = cl
		wantErr("filter", find())
		cl.bad.Store(chainhash.Hash{})
	}

	// Another block than the redemption's fails.
	noBlock(between.Hash)
	wantSecret("other block", find())
	noBlock(chainhash.Hash{})
	restore = noHeight(between)
	wantSecret("other block hash", find())
	restore()

	// The contract's block fails when the wallet first reports it, and is only
	// located at a tip above the redemption.
	unmined.Store(true)
	for len(searched) > 0 {
		<-searched
	}
	running = find()
	waitSearched(running)
	unmined.Store(false)
	noBlock(*contractBlock)
	wallet.reportNewTip(tCtx, mine(redeemHeight+2, dummyInput()))
	noBlock(chainhash.Hash{})
	wallet.reportNewTip(tCtx, mine(redeemHeight+3, dummyInput()))
	wantSecret("contract located late", running)
}
