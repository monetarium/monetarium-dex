//go:build !spvlive && !harness

package btc

import (
	"bytes"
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
		wantSent       bool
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
			if tt.noBlock { // also if the block could be read a moment ago
				if err := wallet.rf.CheckRedeemed(tCtx, NewOutPoint(&contractHash, 1), pkScript, lockTime); err == nil {
					t.Fatal("taken as redeemed with a block that was not read")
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
