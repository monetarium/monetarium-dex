//go:build !harness && !vspd

package mon

import (
	"crypto/sha256"
	"testing"
	"time"

	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/dcrjson"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestScanBeforeMatchTime checks that the block filter scan for a contract finds
// it in a block stamped before the match time, by up to maxFutureBlockTime, and
// that the scan stops there.
func TestScanBeforeMatchTime(t *testing.T) {
	wallet, node, shutdown := tNewWallet()
	defer shutdown()
	wallet.wallet.(*rpcWallet).spvMode = true
	node.walletTxFn = func() (*walletjson.GetTransactionResult, error) { // the contract is not ours
		return nil, dcrjson.NewRPCError(dcrjson.ErrRPCNoTxInfo, "no wallet transaction")
	}

	secretHash := sha256.Sum256(randBytes(32))
	addr := tPKHAddr.String()
	matchTime := time.Now().Truncate(time.Second)
	contract, err := dexmon.MakeContract(addr, addr, secretHash[:], matchTime.Add(8*time.Hour).Unix(), tChainParams)
	if err != nil {
		t.Fatal(err)
	}
	scriptAddr, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
	_, pkScript := scriptAddr.PaymentScript()
	newTx := func(script []byte) *wire.MsgTx {
		tx := wire.NewMsgTx()
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, 1, nil))
		tx.AddTxOut(wire.NewTxOut(int64(tLotSize), script))
		return tx
	}
	mine := func(height int64, stamp time.Time, tx *wire.MsgTx) {
		chain := node.blockchain
		chain.mtx.Lock()
		block := &wire.MsgBlock{Header: wire.BlockHeader{
			PrevBlock: *chain.mainchain[height-1],
			Height:    uint32(height),
			VoteBits:  1,
			Timestamp: stamp,
		}}
		hash := block.BlockHash()
		chain.mainchain[height], chain.verboseBlocks[hash] = &hash, block
		chain.mtx.Unlock()
		chain.addRawTx(height, tx)
	}

	contractTx := newTx(pkScript)
	mine(1, matchTime.Add(-2*time.Hour), newTx(tP2PKHScript)) // the scan stops here: genesis has no filter
	mine(2, matchTime.Add(-119*time.Minute), contractTx)
	mine(3, matchTime.Add(-119*time.Minute), newTx(tP2PKHScript))
	tip, err := wallet.getBestBlock(wallet.ctx)
	if err != nil {
		t.Fatal(err)
	}
	wallet.currentTip.Store(tip)

	txHash := contractTx.TxHash()
	confs, spent, err := wallet.SwapConfirmations(tCtx, toCoinID(&txHash, 0), contract, matchTime)
	if err != nil || confs != 2 || spent {
		t.Errorf("contract mined before the match time: %d confirmations, spent %t, error %v", confs, spent, err)
	}

	notMined := contractTx.Copy()
	notMined.LockTime++
	txHash = notMined.TxHash()
	confs, _, err = wallet.SwapConfirmations(tCtx, toCoinID(&txHash, 0), contract, matchTime)
	if err != nil || confs != 0 {
		t.Errorf("contract not mined: %d confirmations, error %v", confs, err)
	}
}
