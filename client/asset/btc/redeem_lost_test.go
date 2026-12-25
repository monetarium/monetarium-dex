//go:build !spvlive && !harness

package btc

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// TestConfirmLostRedeem checks that a redeem the wallet does not know is sent
// again while the contract is unspent, and is reported as confirmed only if the
// contract is known to be redeemed.
func TestConfirmLostRedeem(t *testing.T) {
	runRubric(t, testConfirmLostRedeem)
	t.Run("spv|non-segwit", func(t *testing.T) { // as BCH
		testConfirmLostRedeem(t, false, walletTypeSPV)
	})
}

func testConfirmLostRedeem(t *testing.T, segwit bool, walletType string) {
	const tipHeight = 40
	blockAge := func(h int64) time.Duration { return time.Duration(tipHeight-h) * 4 * time.Hour }
	const month = 30 * 24 * time.Hour

	for _, tt := range []struct {
		name           string
		contractHeight int64
		lockTime       time.Duration // from now
		spender        string        // "", "redeem", "refund", or one with the script of the other
		spentHeight    int64
		mempool        string // "spender" or "contract": only in the mempool
		lookup         string // of the contract: "indexed" or "no answer"
		noBlock        bool   // the spender's block cannot be read
		earlyHeight    int64  // this block is stamped before the lock time
		noAudit        bool
		wallet         string // still has the redeem: "unmined" or "conflicted"
		ownContract    bool
		canceled       bool
		wantSent       bool
		wantUnmined    bool // the redeem, with no confirmations
		wantConfirmed  bool
		wantRefunded   bool
		wantErr        bool
	}{
		{name: "mined 5 days ago", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10), wantSent: true},
		{name: "mined 2 days ago, late lock time", contractHeight: 28, lockTime: month, wantSent: true},
		// A full node knows the output, an SPV scan starts too late for it.
		{name: "mined 5 days ago, late lock time", contractHeight: 10, lockTime: month,
			wantSent: walletType == walletTypeRPC, wantErr: walletType == walletTypeSPV},
		{name: "refunded", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund", spentHeight: 20, wantRefunded: true},
		// The false branch of the contract can be chosen with the secret, if that is
		// all zeros, and a non-segwit redeem can be given another form by others.
		{name: "refunded, script as a redeem's", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund as redeem", spentHeight: tipHeight - 1, wantRefunded: true},
		{name: "refunded in the last block", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund", spentHeight: tipHeight, wantErr: true},
		{name: "redeemed in the last block", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "redeem", spentHeight: tipHeight, wantErr: true},
		{name: "redeemed, secret not found", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "redeem as refund", spentHeight: 20, wantConfirmed: true},
		{name: "refunded, a later block stamped early", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund", spentHeight: 20, earlyHeight: 22, wantRefunded: true},
		{name: "refund's block not read", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund", spentHeight: 20, noBlock: true, wantErr: true},
		{name: "redeemed after the lock time", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "redeem", spentHeight: 20, wantConfirmed: true},
		{name: "redeemed, lock time ahead", contractHeight: 35, lockTime: time.Hour,
			spender: "redeem", spentHeight: 37, wantConfirmed: true},
		{name: "redeemed in the last block, lock time ahead", contractHeight: 35, lockTime: time.Hour,
			spender: "redeem", spentHeight: tipHeight, wantErr: true},
		{name: "redeemed before the lock time", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "redeem", spentHeight: 12, wantConfirmed: true},
		// An SPV wallet does not know the mempool.
		{name: "redeem in the mempool, lock time ahead", contractHeight: 35, lockTime: time.Hour, spender: "redeem", mempool: "spender",
			wantErr: walletType == walletTypeRPC, wantSent: walletType == walletTypeSPV},
		{name: "refund in the mempool", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10), spender: "refund", mempool: "spender",
			wantErr: walletType == walletTypeRPC, wantSent: walletType == walletTypeSPV},
		{name: "redeemed, node with an index", contractHeight: 35, lockTime: time.Hour,
			spender: "redeem", spentHeight: 37, lookup: "indexed", wantConfirmed: true},
		{name: "redeemed, contract not looked up", contractHeight: 35, lockTime: time.Hour, spender: "redeem", spentHeight: 37,
			lookup: "no answer", wantErr: walletType == walletTypeRPC, wantConfirmed: walletType == walletTypeSPV},
		{name: "contract back in the mempool, spent there", lockTime: time.Hour, spender: "redeem", mempool: "contract", wantErr: true},
		{name: "no audit since a restart", contractHeight: 10, noAudit: true, wantErr: true},

		{name: "unmined, refunded", wallet: "unmined", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund", spentHeight: 20, wantRefunded: true},
		{name: "unmined, refunded in the last block", wallet: "unmined", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund", spentHeight: tipHeight, wantUnmined: true},
		{name: "unmined, refund in the mempool", wallet: "unmined", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund", mempool: "spender", wantUnmined: true},
		{name: "unmined, refund's block not read", wallet: "unmined", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund", spentHeight: 20, noBlock: true, wantUnmined: true},
		{name: "unmined, stopped", wallet: "unmined", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund", spentHeight: 20, canceled: true, wantUnmined: true},
		{name: "unmined, redeemed by another", wallet: "unmined", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "redeem", spentHeight: 20, wantConfirmed: true},
		{name: "unmined, redeemed by another in the last block", wallet: "unmined", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "redeem", spentHeight: tipHeight, wantUnmined: true},
		{name: "unmined, redeem in the mempool", wallet: "unmined", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "redeem", mempool: "spender", wantUnmined: true},
		{name: "unmined, both sides in the wallet", wallet: "unmined", ownContract: true, contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "redeem", mempool: "spender", wantUnmined: true},
		{name: "unmined, unspent", wallet: "unmined", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10), wantUnmined: true},
		{name: "unmined, no audit", wallet: "unmined", contractHeight: 10, noAudit: true, wantUnmined: true},
		{name: "conflicted, refunded", wallet: "conflicted", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "refund", spentHeight: 20, wantRefunded: true},
		{name: "conflicted, redeemed by another", wallet: "conflicted", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10),
			spender: "redeem", spentHeight: 20, wantConfirmed: true},
		// No refund is mined before the lock time, so this is not looked at.
		{name: "conflicted, lock time ahead", wallet: "conflicted", contractHeight: 35, lockTime: time.Hour,
			spender: "refund", spentHeight: 37, wantUnmined: true},
		{name: "conflicted, no audit", wallet: "conflicted", contractHeight: 10, noAudit: true, wantUnmined: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wallet, node, shutdown := tNewWallet(segwit, walletType)
			shutdown() // no block watcher
			wallet.ctx = tCtx

			secret, _, pkScript, contract, addr, _, lockTime := makeSwapContract(segwit, tt.lockTime)
			contractTx := makeRawTx([]dex.Bytes{randBytes(22), pkScript}, []*wire.TxIn{dummyInput()})
			contractTx.TxOut[1].Value = 5e8
			contractHash := contractTx.TxHash()
			switch tt.mempool {
			case "spender":
				node.txOutRes, node.txOutInBlocks = nil, newTxOutResult(pkScript, 5e8, 6)
				node.txOutInBlocksAt = NewOutPoint(&contractHash, 1)
			case "contract":
				node.txOutRes = nil
				node.mempoolTxs[contractHash] = contractTx
			}
			switch tt.lookup {
			case "indexed":
				node.rawTxConfs = 6
			case "no answer":
				node.rawVerboseErr = tErr
			}
			for h := int64(1); h <= tipHeight; h++ {
				tx := dummyTx()
				switch {
				case h == tt.contractHeight:
					tx = contractTx
				case h == tt.spentHeight:
					in := wire.NewTxIn(wire.NewOutPoint(&contractHash, 1), nil, nil)
					sig, pubkey := randBytes(73), randBytes(33)
					redeemScript := tt.spender == "redeem" || tt.spender == "refund as redeem"
					switch {
					case redeemScript && segwit:
						in.Witness = dexbtc.RedeemP2WSHContract(contract, sig, pubkey, secret)
					case redeemScript:
						in.SignatureScript, _ = dexbtc.RedeemP2SHContract(contract, sig, pubkey, secret)
					case segwit:
						in.Witness = dexbtc.RefundP2WSHContract(contract, sig, pubkey)
					default:
						in.SignatureScript, _ = dexbtc.RefundP2SHContract(contract, sig, pubkey)
					}
					tx = makeRawTx([]dex.Bytes{randBytes(22)}, []*wire.TxIn{in})
					if strings.HasPrefix(tt.spender, "refund") {
						tx.LockTime = uint32(lockTime.Unix())
					}
					node.txOutRes = nil
				}
				blockHash, block := node.addRawTx(h, tx)
				if h == tt.spentHeight && tt.noBlock {
					node.noBlock = *blockHash
				}
				block.Header.Timestamp = time.Now().Add(-blockAge(h))
				if h == tt.earlyHeight {
					block.Header.Timestamp = time.Now().Add(tt.lockTime - time.Minute)
				}
				node.getCFilterScripts[*blockHash] = [][]byte{pkScript}
			}

			privBytes, _ := hex.DecodeString("b07209eec1a8fb6cfe5cb6ace36567406971a75c330db7101fb21bc679bc5330")
			privKey, _ := btcec.PrivKeyFromBytes(privBytes)
			node.privKeyForAddr, _ = btcutil.NewWIF(privKey, &chaincfg.MainNetParams, true)
			node.newAddress = tP2PKHAddr
			if segwit {
				node.newAddress = tP2WPKHAddr
			}

			redemption := &asset.Redemption{Secret: secret}
			if !tt.noAudit {
				redemption.Spends = &asset.AuditInfo{
					Coin:       NewOutput(&contractHash, 1, 5e8),
					Contract:   contract,
					Recipient:  addr.String(),
					Expiration: lockTime,
				}
			}
			lostID := ToCoinID(tTxHash, 0)
			txB, _ := serializeMsgTx(dummyTx())
			switch {
			case tt.wallet == "conflicted" && walletType == walletTypeRPC:
				node.conflictedTx, node.conflictedConfs = tTxID, -1
			case tt.wallet != "":
				node.getTransactionMap[tTxID] = &GetTransactionResult{Bytes: txB}
			}
			if tt.ownContract { // no credit for the contract's output
				contractB, _ := serializeMsgTx(contractTx)
				node.getTransactionMap[contractHash.String()] = &GetTransactionResult{Bytes: contractB, Confirmations: 31, BlockHash: node.mainchain[tt.contractHeight].String()}
			}
			if tt.canceled {
				ctx, cancel := context.WithCancel(tCtx)
				cancel()
				wallet.ctx = ctx
			}
			st, err := wallet.ConfirmRedemption(lostID, redemption, 0)
			if (err != nil) != (tt.wantErr || tt.wantRefunded) || errors.Is(err, asset.ErrSwapRefunded) != tt.wantRefunded {
				t.Fatalf("error %v, status %+v", err, st)
			}
			if sent := node.sentRawTx != nil; sent != tt.wantSent {
				t.Fatalf("sent again: %t, status %+v", sent, st)
			}
			if tt.wantSent && (node.sentRawTx.TxIn[0].PreviousOutPoint != *wire.NewOutPoint(&contractHash, 1) || bytes.Equal(st.CoinID, lostID) || st.Confs != 0) {
				t.Fatalf("sent a transaction that spends %v, status %+v", node.sentRawTx.TxIn[0].PreviousOutPoint, st)
			}
			if tt.wantUnmined && (st.Confs != 0 || !bytes.Equal(st.CoinID, lostID)) {
				t.Fatalf("status %+v, want the redeem as unmined", st)
			}
			if tt.wantUnmined && tt.noBlock { // the contract is looked at once per block
				node.noBlock = chainhash.Hash{}
				if st, err = wallet.ConfirmRedemption(lostID, redemption, 0); err != nil || st.Confs != 0 {
					t.Fatalf("no new block: error %v, status %+v", err, st)
				}
				delete(node.mainchain, tipHeight) // another block at the same height
				hash, block := node.addRawTx(tipHeight, dummyTx())
				block.Header.Timestamp = time.Now()
				node.getCFilterScripts[*hash] = [][]byte{pkScript}
				if st, err = wallet.ConfirmRedemption(lostID, redemption, 0); !errors.Is(err, asset.ErrSwapRefunded) {
					t.Fatalf("new block: error %v, status %+v", err, st)
				}
			}
			if tt.spentHeight == tipHeight { // final with one more block
				_, block := node.addRawTx(tipHeight+1, dummyTx())
				block.Header.Timestamp = time.Now()
				st, err = wallet.ConfirmRedemption(lostID, redemption, 0)
				if tt.spender == "refund" && !errors.Is(err, asset.ErrSwapRefunded) || tt.spender == "redeem" && (err != nil || st.Confs != st.Req) {
					t.Fatalf("one block later: error %v, status %+v", err, st)
				}
			}
			if tt.wantConfirmed && st.Confs != st.Req {
				t.Fatalf("%d of %d confirmations", st.Confs, st.Req)
			}
			if tt.wantConfirmed && len(wallet.rf.contractChecks) != 0 {
				t.Fatal("a redeemed contract is still remembered")
			}
			if tt.wantUnmined && !tt.noAudit { // mined after all
				node.conflictedTx = ""
				node.getTransactionMap[tTxID] = &GetTransactionResult{Bytes: txB, Confirmations: 1, BlockHash: node.mainchain[tipHeight-1].String()}
				if st, err = wallet.ConfirmRedemption(lostID, redemption, 0); err != nil || st.Confs == 0 || len(wallet.rf.contractChecks) != 0 {
					t.Fatalf("mined: error %v, status %+v, %d contracts remembered", err, st, len(wallet.rf.contractChecks))
				}
			}
		})
	}
}

// TestConfirmLostRedeemOtherWallet checks that a spend reported by a wallet that
// is not known to look at blocks only is not taken for one in a block.
func TestConfirmLostRedeemOtherWallet(t *testing.T) {
	wallet, node, shutdown := tNewWallet(true, walletTypeRPC)
	shutdown()
	wallet.ctx = tCtx
	wallet.node = struct{ Wallet }{wallet.node}
	node.txOutRes = nil
	_, _, _, contract, addr, _, lockTime := makeSwapContract(true, time.Hour)
	st, err := wallet.ConfirmRedemption(ToCoinID(tTxHash, 0), &asset.Redemption{Spends: &asset.AuditInfo{
		Coin:       NewOutput(tTxHash, 1, 5e8),
		Contract:   contract,
		Recipient:  addr.String(),
		Expiration: lockTime,
	}}, 0)
	if err == nil {
		t.Fatalf("status %+v", st)
	}
}

// TestCheckRedeemedBlocksReadOnce checks that a repeated check only reads the
// blocks it has not read and the last one, until a reorg.
func TestCheckRedeemedBlocksReadOnce(t *testing.T) {
	wallet, node, shutdown := tNewWallet(true, walletTypeRPC)
	shutdown()
	secret, _, pkScript, contract, _, _, lockTime := makeSwapContract(true, -time.Hour)
	outPt := NewOutPoint(tTxHash, 1)
	spend := func(lockTime uint32) *wire.MsgTx {
		in := wire.NewTxIn(wire.NewOutPoint(tTxHash, 1), nil, nil)
		in.Witness = dexbtc.RedeemP2WSHContract(contract, randBytes(73), randBytes(33), secret)
		tx := makeRawTx([]dex.Bytes{randBytes(22)}, []*wire.TxIn{in})
		tx.LockTime = lockTime
		return tx
	}
	addTx := func(h int64, tx *wire.MsgTx) *chainhash.Hash {
		hash, block := node.addRawTx(h, tx)
		block.Header.Timestamp = time.Now() // after the lock time
		return hash
	}
	const tipHeight = 20
	for h := int64(1); h <= tipHeight; h++ {
		addTx(h, dummyTx())
	}
	addTx(5, spend(0))

	var read int
	search := wallet.rf.searchBlockForRedemptions
	wallet.rf.searchBlockForRedemptions = func(ctx context.Context, reqs map[OutPoint]*FindRedemptionReq, blockHash chainhash.Hash) (map[OutPoint]*FindRedemptionResult, error) {
		read++
		return search(ctx, reqs, blockHash)
	}
	check := func(tag string, wantRead int) {
		t.Helper()
		read = 0
		if err := wallet.rf.CheckRedeemed(tCtx, outPt, pkScript, lockTime); err != nil {
			t.Fatalf("%s: %v", tag, err)
		}
		if read != wantRead {
			t.Fatalf("%s: %d blocks read, want %d", tag, read, wantRead)
		}
	}

	node.noBlock = *addTx(3, dummyTx())
	if err := wallet.rf.CheckRedeemed(tCtx, outPt, pkScript, lockTime); err == nil {
		t.Fatal("no error for a block that was not read")
	}
	node.noBlock = chainhash.Hash{}
	check("block can be read again", 4) // blocks 3 to 5 and the last one
	check("nothing new", 1)
	addTx(tipHeight+1, dummyTx())
	check("new block", 2)
	delete(node.mainchain, tipHeight+1)
	check("last block gone", 6) // the one before it had been searched as not the last
	addTx(tipHeight+1, dummyTx())

	for h := int64(4); h <= tipHeight+1; h++ { // a reorg
		delete(node.mainchain, h)
		addTx(h, dummyTx())
	}
	addTx(6, spend(uint32(lockTime.Unix())))
	if err := wallet.rf.CheckRedeemed(tCtx, outPt, pkScript, lockTime); !errors.Is(err, asset.ErrSwapRefunded) {
		t.Fatalf("refunded after a reorg: error %v", err)
	}
	if len(wallet.rf.contractChecks) != 0 {
		t.Fatal("a refunded contract is still remembered")
	}
}

// TestConflictedWalletTx checks that negative confirmations are an error, and not
// a lost transaction, for all who ask for a wallet transaction.
func TestConflictedWalletTx(t *testing.T) {
	wallet, node, shutdown := tNewWallet(true, walletTypeRPC)
	defer shutdown()
	node.conflictedTx, node.txOutRes = tTxID, nil
	for _, node.conflictedConfs = range []int64{-1, -57} {
		if tx, err := wallet.node.GetWalletTransaction(tTxHash); !errors.Is(err, errTxConflicted) || errors.Is(err, asset.CoinNotFoundError) {
			t.Fatalf("error %v, transaction %+v", err, tx)
		}
		if confs, _, err := wallet.node.SwapConfirmations(tTxHash, 0, nil, time.Time{}); !errors.Is(err, errTxConflicted) {
			t.Fatalf("error %v, %d confirmations", err, confs)
		}
	}
}

// TestCheckRedeemedEarlyBlocks checks which blocks stamped before the lock time
// end the search for a refund.
func TestCheckRedeemedEarlyBlocks(t *testing.T) {
	repeat := func(n int, stamp time.Duration) (stamps []time.Duration) {
		for i := 0; i < n; i++ {
			stamps = append(stamps, stamp)
		}
		return
	}
	early := func(n int) []time.Duration { return repeat(n, -maxFutureBlockTime) }
	for _, tt := range []struct {
		name         string
		above        []time.Duration // stamps of the blocks above the refund's, from the lock time
		wantRedeemed bool
	}{
		{name: "none"},
		// ZEC and DOGE compare a lock time with the stamp of the block itself, which
		// can be that far ahead.
		{name: "refund's block stamped ahead", above: repeat(30, -maxFutureBlockTime+time.Minute)},
		{name: "10 early", above: early(10)},
		{name: "20 early, not in a row", above: append(append(early(10), time.Minute), early(10)...)},
		{name: "11 early", above: early(11), wantRedeemed: true}, // no chain has this
		{name: "11 early, others above", above: append(early(11), repeat(3, -maxFutureBlockTime+time.Minute)...), wantRedeemed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wallet, node, shutdown := tNewWallet(true, walletTypeRPC)
			shutdown()
			_, _, pkScript, contract, _, _, lockTime := makeSwapContract(true, -10*time.Hour)
			in := wire.NewTxIn(wire.NewOutPoint(tTxHash, 1), nil, nil)
			in.Witness = dexbtc.RefundP2WSHContract(contract, randBytes(73), randBytes(33))
			refund := makeRawTx([]dex.Bytes{randBytes(22)}, []*wire.TxIn{in})
			refund.LockTime = uint32(lockTime.Unix())
			var height int64
			addTx := func(tx *wire.MsgTx, stamp time.Duration) {
				height++
				_, block := node.addRawTx(height, tx)
				block.Header.Timestamp = lockTime.Add(stamp)
			}
			for i := 0; i < 12; i++ {
				addTx(dummyTx(), -3*time.Hour)
			}
			addTx(refund, time.Second)
			for _, stamp := range tt.above {
				addTx(dummyTx(), stamp)
			}
			addTx(dummyTx(), time.Hour)
			var read int
			search := wallet.rf.searchBlockForRedemptions
			wallet.rf.searchBlockForRedemptions = func(ctx context.Context, reqs map[OutPoint]*FindRedemptionReq, blockHash chainhash.Hash) (map[OutPoint]*FindRedemptionResult, error) {
				read++
				return search(ctx, reqs, blockHash)
			}
			err := wallet.rf.CheckRedeemed(tCtx, NewOutPoint(tTxHash, 1), pkScript, lockTime)
			if read > 2 { // the last block and the refund's, no early ones
				t.Fatalf("%d blocks read", read)
			}
			if tt.wantRedeemed != (err == nil) || !tt.wantRedeemed && !errors.Is(err, asset.ErrSwapRefunded) {
				t.Fatalf("error %v", err)
			}
		})
	}
}
