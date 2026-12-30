//go:build !harness && !vspd

package mon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestFindRedemptionUnminedInWallet checks that the maker's redemption is found
// in a block that the tip has passed before the search, though the wallet has our
// contract as unmined then, as an SPV wallet does until its first sync is over.
func TestFindRedemptionUnminedInWallet(t *testing.T) {
	defer func(d time.Duration) { contractBlockInterval = d }(contractBlockInterval)
	contractBlockInterval = 10 * time.Millisecond

	for _, tt := range []struct {
		name        string
		spv         bool
		minedAt     int  // the look at which the wallet has it as mined, 0 for never
		filterErrs  int  // looks that cannot read a block filter
		old         bool // mined before the blocks that are scanned
		tipBehind   bool // the driver has not seen the redemption's block
		newTip      bool // the redemption's block is reported during the search
		notRedeemed bool
		wantErr     bool // and not at the end of the time
	}{
		{name: "never mined in the SPV wallet", spv: true},
		{name: "a failed scan before", spv: true, filterErrs: 3},
		{name: "mined later in the SPV wallet", spv: true, old: true, minedAt: 4},
		{name: "mined later in the RPC wallet", minedAt: 4},
		{name: "tip behind", spv: true, tipBehind: true},
		{name: "a new tip while the block is not known", tipBehind: true, newTip: true},
		{name: "not redeemed", spv: true, notRedeemed: true},
		{name: "blocks not readable", filterErrs: 100, minedAt: 4, wantErr: true}, // core starts another search
	} {
		t.Run(tt.name, func(t *testing.T) {
			wallet, node, shutdown := tNewWalletMonitorBlocks(false) // no new block, no report of the tip
			defer shutdown()
			wallet.wallet.(*rpcWallet).spvMode = tt.spv

			secret := randBytes(32)
			secretHash := sha256.Sum256(secret)
			addr := tPKHAddr.String()
			lockTime := time.Now().Add(-time.Hour)
			contract, err := dexmon.MakeContract(addr, addr, secretHash[:], lockTime.Unix(), tChainParams)
			if err != nil {
				t.Fatal(err)
			}
			scriptAddr, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
			_, pkScript := scriptAddr.PaymentScript()

			mine := func(height int64, stamp time.Time, tx *wire.MsgTx) *chainhash.Hash {
				chain := node.blockchain
				chain.mtx.Lock()
				blk := &wire.MsgBlock{Header: wire.BlockHeader{
					PrevBlock: *chain.mainchain[height-1],
					Height:    uint32(height),
					VoteBits:  1,
					Timestamp: stamp,
				}}
				hash := blk.BlockHash()
				chain.mainchain[height], chain.verboseBlocks[hash] = &hash, blk
				chain.mtx.Unlock()
				chain.addRawTx(height, tx)
				return &hash
			}
			inputs := []*wire.TxIn{makeRPCVin(&chainhash.Hash{}, 0, randBytes(100))}
			outputs := []dex.Bytes{pkScript}
			contractTx := makeRawTx(inputs, outputs)
			txHash := contractTx.TxHash()
			redemptionScript, _ := dexmon.RedeemP2SHContract(contract, randBytes(73), randBytes(33), secret)
			redeemTx := makeRawTx([]*wire.TxIn{makeRPCVin(&txHash, 0, redemptionScript)}, []dex.Bytes{tP2PKHScript})
			if tt.notRedeemed {
				redeemTx = dummyTx()
			}
			// The scan stops at a block of this time. It cannot read genesis, which has no filter.
			tooOld := lockTime.Add(-ContractSearchLimit - maxFutureBlockTime)
			mine(1, tooOld, dummyTx())
			redeemedAt := lockTime.Add(-7 * time.Hour)
			if tt.old {
				redeemedAt = tooOld
			}
			contractBlock := mine(2, redeemedAt, contractTx)
			mine(3, redeemedAt, redeemTx)
			mine(4, lockTime.Add(-6*time.Hour), dummyTx())
			tip := &block{height: 4, hash: node.blockchain.mainchain[4]}
			if tt.tipBehind {
				tip = &block{height: 2, hash: contractBlock}
			}
			wallet.currentTip.Store(tip)

			txHex, err := makeTxHex(inputs, outputs)
			if err != nil {
				t.Fatal(err)
			}
			looks := 0
			if tt.filterErrs > 0 {
				node.rawErr[methodGetCFilterV2] = tErr
			}
			node.walletTxFn = func() (*walletjson.GetTransactionResult, error) {
				looks++
				res := &walletjson.GetTransactionResult{Hex: txHex}
				if looks > tt.filterErrs {
					delete(node.rawErr, methodGetCFilterV2)
				}
				if tt.minedAt > 0 && looks >= tt.minedAt {
					res.BlockHash, res.Confirmations = contractBlock.String(), 3
				}
				if tt.newTip && looks == 3 {
					wallet.handleTipChange(tCtx, node.blockchain.mainchain[4], 4)
				}
				return res, nil
			}

			timeout := 5 * time.Second
			if tt.notRedeemed {
				timeout = 200 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(tCtx, timeout)
			defer cancel()
			_, found, err := wallet.FindRedemption(ctx, toCoinID(&txHash, 0), contract)
			if tt.notRedeemed {
				if err == nil || ctx.Err() == nil {
					t.Fatalf("ended before its time: %v", err)
				}
				if looks > 3 {
					t.Fatalf("the contract's block is known, and asked for %d times", looks)
				}
				return
			}
			if tt.wantErr {
				if err == nil || ctx.Err() != nil {
					t.Fatalf("the search does not end with an error: %v", err)
				}
				return
			}
			if err != nil || !bytes.Equal(found, secret) {
				t.Fatalf("not found after %d looks: %v", looks, err)
			}
		})
	}
}

// TestFindRedemptionWalletClosed checks that a search does not outlive its wallet,
// since core starts no other one while it runs.
func TestFindRedemptionWalletClosed(t *testing.T) {
	defer func(d time.Duration) { contractBlockInterval = d }(contractBlockInterval)
	contractBlockInterval = 10 * time.Millisecond

	for _, closedAt := range []int{0, 3} { // before the search, and at one of its looks
		wallet, node, shutdown := tNewWalletMonitorBlocks(false)
		contract, err := dexmon.MakeContract(tPKHAddr.String(), tPKHAddr.String(), randBytes(32), time.Now().Unix(), tChainParams)
		if err != nil {
			t.Fatal(err)
		}
		scriptAddr, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
		_, pkScript := scriptAddr.PaymentScript()
		txHex, err := makeTxHex(nil, []dex.Bytes{pkScript})
		if err != nil {
			t.Fatal(err)
		}
		looks := 0
		node.walletTxFn = func() (*walletjson.GetTransactionResult, error) {
			if looks++; looks == closedAt {
				shutdown()
			}
			return &walletjson.GetTransactionResult{Hex: txHex}, nil
		}
		if closedAt == 0 {
			shutdown()
		}
		ctx, cancel := context.WithTimeout(tCtx, 5*time.Second)
		_, _, err = wallet.FindRedemption(ctx, toCoinID(tTxHash, 0), contract)
		if err == nil || ctx.Err() != nil || looks < closedAt {
			t.Errorf("closed at look %d: the search goes on after its wallet is closed: %d looks, %v", closedAt, looks, err)
		}
		cancel()
		shutdown()
	}
}

// tHungNode does not answer a request for a block until the request ends.
type tHungNode struct {
	*tRPCClient
	asked func()
}

func (n *tHungNode) GetBlock(ctx context.Context, _ *chainhash.Hash) (*wire.MsgBlock, error) {
	n.asked()
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestFindRedemptionClosedDuringScan checks that a wallet that is shut down ends
// the search while it waits for a block, and not only once the scan's time is up.
func TestFindRedemptionClosedDuringScan(t *testing.T) {
	wallet, node, shutdown := tNewWalletMonitorBlocks(false)
	defer shutdown()
	lockTime := time.Now().Add(-time.Hour)
	contract, err := dexmon.MakeContract(tPKHAddr.String(), tPKHAddr.String(), randBytes(32), lockTime.Unix(), tChainParams)
	if err != nil {
		t.Fatal(err)
	}
	scriptAddr, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
	_, pkScript := scriptAddr.PaymentScript()
	contractTx := makeRawTx([]*wire.TxIn{makeRPCVin(&chainhash.Hash{}, 0, randBytes(100))}, []dex.Bytes{pkScript})
	txHash := contractTx.TxHash()
	hash, _ := node.blockchain.addRawTx(1, contractTx)
	wallet.currentTip.Store(&block{height: 1, hash: hash})
	txHex, err := makeTxHex(contractTx.TxIn, []dex.Bytes{pkScript})
	if err != nil {
		t.Fatal(err)
	}
	node.walletTxFn = func() (*walletjson.GetTransactionResult, error) {
		return &walletjson.GetTransactionResult{Hex: txHex}, nil
	}
	var closed time.Time
	rpcw := wallet.wallet.(*rpcWallet)
	rpcw.spvMode = true
	rpcw.rpcClient = &tHungNode{node, func() {
		closed = time.Now()
		shutdown()
	}}
	_, _, err = wallet.FindRedemption(tCtx, toCoinID(&txHash, 0), contract)
	if closed.IsZero() || err == nil || time.Since(closed) > confCheckTimeout/2 {
		t.Fatalf("closed %t, ended %v later: %v", !closed.IsZero(), time.Since(closed), err)
	}
}

// tSlowFiltersNode answers a request for a block only within its time, as the
// built-in wallet does. That wallet reads the filters from its files, which takes
// no notice of a time limit.
type tSlowFiltersNode struct {
	*tRPCClient
}

func (n *tSlowFiltersNode) GetBlock(ctx context.Context, hash *chainhash.Hash) (*wire.MsgBlock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return n.tRPCClient.GetBlock(ctx, hash)
}

// TestScanFiltersPastLimit checks that a scan whose time was used up by the
// filters still fetches the block that they lead to: the next scan would begin
// with the same filters.
func TestScanFiltersPastLimit(t *testing.T) {
	wallet, node, shutdown := tNewWallet()
	defer shutdown()
	contractTx := makeRawTx([]*wire.TxIn{makeRPCVin(&chainhash.Hash{}, 0, randBytes(100))}, []dex.Bytes{tP2PKHScript})
	txHash := contractTx.TxHash()
	hash, _ := node.blockchain.addRawTx(1, contractTx)
	wallet.currentTip.Store(&block{height: 1, hash: hash})
	wallet.wallet.(*rpcWallet).rpcClient = &tSlowFiltersNode{node}
	ctx, cancel := context.WithDeadline(tCtx, time.Now().Add(-time.Second))
	defer cancel()
	_, blk, err := wallet.externalTxOutput(ctx, newOutPoint(&txHash, 0), tP2PKHScript, time.Time{})
	if err != nil || blk == nil || *blk.hash != *hash {
		t.Fatalf("block %v, error %v, want %s", blk, err, hash)
	}
}
