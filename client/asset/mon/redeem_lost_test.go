//go:build !harness && !vspd

package mon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrjson"
	"github.com/monetarium/monetarium-node/dcrutil"
	chainjson "github.com/monetarium/monetarium-node/rpc/jsonrpc/types"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestConfirmLostRedeem checks that a redeem the wallet does not know is sent
// again while the contract, which is not in our wallet, is unspent, and is
// reported as confirmed only by the confirmations of a redeem.
func TestConfirmLostRedeem(t *testing.T) {
	t.Run("rpc", func(t *testing.T) { testConfirmLostRedeem(t, false) })
	t.Run("spv", func(t *testing.T) { testConfirmLostRedeem(t, true) })
}

func testConfirmLostRedeem(t *testing.T, spv bool) {
	const tipHeight = 40
	const month = 30 * 24 * time.Hour
	blockAge := func(h int64) time.Duration { return time.Duration(tipHeight-h) * 4 * time.Hour }
	pastLock := 20*time.Hour - blockAge(10)

	for _, tt := range []struct {
		name           string
		contractHeight int64 // 0 if not mined
		lockTime       time.Duration
		spender        string // "", "redeem", "refund", or a refund with a redeem's script
		spentHeight    int64  // 0 if the spender is in the mempool
		noBlock        int64  // this block cannot be read
		contractErr    error  // from the lookup of the contract
		behind         bool   // our tip is one block behind the chain
		disapproved    bool   // the last block disapproves the one before it
		unmined        bool   // the wallet still has the redeem
		abandonErr     error
		wantDropped    bool
		wantSent       bool
		wantConfs      uint64
		wantRefunded   bool
		wantErr        bool
		wantNotFound   bool
	}{
		{name: "unspent", contractHeight: 10, lockTime: pastLock, wantSent: true},
		{name: "unspent, late lock time", contractHeight: 30, lockTime: month, wantSent: true},
		// A full node knows the contract, the scan starts too late for it.
		{name: "unspent, older, late lock time", contractHeight: 10, lockTime: month, wantSent: !spv, wantErr: spv, wantNotFound: spv},
		// The false branch of the contract can be chosen with the secret, if that is
		// all zeros.
		{name: "refunded, script as a redeem's", contractHeight: 10, lockTime: pastLock, spender: "refund as redeem", spentHeight: 20, wantRefunded: true},
		{name: "refunded in the last block", contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: tipHeight, wantErr: true},
		{name: "refund disapproved", contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: tipHeight - 1, disapproved: true, wantErr: true},
		{name: "redeem disapproved", contractHeight: 10, lockTime: pastLock, spender: "redeem", spentHeight: tipHeight - 1, disapproved: true, wantErr: true},
		{name: "refunded", contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: tipHeight - 1, wantRefunded: true},
		{name: "redeemed", contractHeight: 10, lockTime: pastLock, spender: "redeem", spentHeight: 12, wantConfs: 29},
		{name: "redeemed in the last block", contractHeight: 10, lockTime: pastLock, spender: "redeem", spentHeight: tipHeight, wantConfs: 1},
		{name: "contract's block not read", contractHeight: 10, lockTime: pastLock, spender: "redeem", spentHeight: 12, noBlock: 10, wantErr: true},
		{name: "spender's block not read", contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: 20, noBlock: 20, wantErr: true},
		// Only a full node knows of it, and refuses the redeem.
		{name: "refund in the mempool", contractHeight: 10, lockTime: pastLock, spender: "refund", wantSent: true, wantErr: !spv},
		{name: "redeemed in a block above our tip", contractHeight: 10, lockTime: pastLock, spender: "redeem", spentHeight: tipHeight,
			behind: true, wantSent: spv, wantErr: !spv},
		// Only a full node knows the contract. The scan stops before genesis,
		// which has no filter here.
		{name: "contract not mined", lockTime: pastLock, wantSent: !spv, wantErr: spv, wantNotFound: spv},
		{name: "wallet error", contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: 20, contractErr: errors.New("test error"), wantErr: true},

		{name: "unmined, refunded", unmined: true, contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: 20, wantRefunded: true},
		{name: "unmined, refunded, redeem not abandoned", unmined: true, contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: 20, abandonErr: errors.New("test error")},
		{name: "unmined, refunded in the last block", unmined: true, contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: tipHeight},
		{name: "unmined, refund disapproved", unmined: true, contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: tipHeight - 1, disapproved: true},
		{name: "unmined, refund in the mempool", unmined: true, contractHeight: 10, lockTime: pastLock, spender: "refund"},
		{name: "unmined, refund's block not read", unmined: true, contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: 20, noBlock: 20},
		{name: "unmined, redeemed by another", unmined: true, contractHeight: 10, lockTime: pastLock, spender: "redeem", spentHeight: 12, wantDropped: true, wantConfs: 29},
		{name: "unmined, refunded in a block above our tip", unmined: true, contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: tipHeight, behind: true},
		// No refund is mined before the lock time, so this is not looked at.
		{name: "unmined, lock time ahead", unmined: true, contractHeight: 30, lockTime: month, spender: "refund", spentHeight: 35},
		{name: "unmined, unspent", unmined: true, contractHeight: 10, lockTime: pastLock},
		{name: "unmined, wallet error", unmined: true, contractHeight: 10, lockTime: pastLock, spender: "refund", spentHeight: 20, contractErr: errors.New("test error")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wallet, node, shutdown := tNewWalletMonitorBlocks(false)
			defer shutdown()
			wallet.wallet.(*rpcWallet).spvMode = spv

			secret := randBytes(32)
			secretHash := sha256.Sum256(secret)
			lockTime := time.Now().Add(tt.lockTime).Truncate(time.Second)
			addr := tPKHAddr.String()
			contract, err := dexmon.MakeContract(addr, addr, secretHash[:], lockTime.Unix(), tChainParams)
			if err != nil {
				t.Fatal(err)
			}
			scriptAddr, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
			_, pkScript := scriptAddr.PaymentScript()
			newTx := func(prevOut *wire.OutPoint, sigScript, script []byte) *wire.MsgTx {
				tx := wire.NewMsgTx()
				tx.AddTxIn(wire.NewTxIn(prevOut, 1, sigScript))
				tx.AddTxOut(wire.NewTxOut(5e8, script))
				return tx
			}
			contractTx := newTx(&wire.OutPoint{}, nil, pkScript)
			contractHash := contractTx.TxHash()
			sigScript, _ := dexmon.RedeemP2SHContract(contract, randBytes(73), randBytes(33), secret)
			if tt.spender == "refund" {
				sigScript, _ = dexmon.RefundP2SHContract(contract, randBytes(73), randBytes(33))
			}
			spendTx := newTx(wire.NewOutPoint(&contractHash, 0, wire.TxTreeRegular), sigScript, tP2PKHScript)
			if tt.spender != "redeem" {
				spendTx.LockTime = uint32(lockTime.Unix())
			}
			// An input before the contract's, as in a batched redeem.
			spendTx.TxIn = append([]*wire.TxIn{wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{1}}, 1, randBytes(300))}, spendTx.TxIn...)

			chain := node.blockchain
			for h := int64(1); h <= tipHeight; h++ {
				voteBits := uint16(1)
				if h == tipHeight && tt.disapproved {
					voteBits = 0
				}
				chain.mtx.Lock()
				block := &wire.MsgBlock{Header: wire.BlockHeader{
					PrevBlock: *chain.mainchain[h-1],
					Height:    uint32(h),
					VoteBits:  voteBits,
					Timestamp: time.Now().Add(-blockAge(h)),
				}}
				hash := block.BlockHash()
				chain.mainchain[h], chain.verboseBlocks[hash] = &hash, block
				chain.mtx.Unlock()
				tx := newTx(&wire.OutPoint{Index: uint32(h)}, nil, tP2PKHScript)
				switch h {
				case tt.contractHeight:
					tx = contractTx
				case tt.spentHeight:
					tx = spendTx
				}
				chain.addRawTx(h, tx)
			}
			tip, err := wallet.getBestBlock(wallet.ctx)
			if err != nil {
				t.Fatal(err)
			}
			if tt.behind {
				tip = &block{hash: chain.mainchain[tipHeight-1], height: tipHeight - 1}
			}
			wallet.currentTip.Store(tip)
			if tt.noBlock != 0 {
				if tt.noBlock == tt.spentHeight { // the contract is found before
					if _, _, err := wallet.externalTxOutput(tCtx, newOutPoint(&contractHash, 0), pkScript, lockTime.Add(-ContractSearchLimit)); err != nil {
						t.Fatal(err)
					}
				}
				delete(chain.verboseBlocks, *chain.mainchain[tt.noBlock])
			}

			node.walletTxFn = func() (*walletjson.GetTransactionResult, error) { // neither the redeem nor the contract
				return nil, dcrjson.NewRPCError(dcrjson.ErrRPCNoTxInfo, "no wallet transaction")
			}
			notFound := node.walletTxFn
			stillUnmined := func() { // for one ConfirmRedemption
				txB, _ := newTx(&wire.OutPoint{}, nil, tP2PKHScript).Bytes()
				node.walletTxFn = func() (*walletjson.GetTransactionResult, error) {
					node.walletTxFn = notFound // for the contract
					return &walletjson.GetTransactionResult{Hex: hex.EncodeToString(txB)}, nil
				}
			}
			if tt.unmined {
				stillUnmined()
			}
			if tt.abandonErr != nil {
				node.rawErr[methodAbandonTransaction] = tt.abandonErr
			}
			node.txOutErr = tt.contractErr
			if !spv && tt.spentHeight == 0 { // a full node knows the output, until a block spends it
				if tt.spender != "" {
					node.sendRawErr = errors.New("already spent in the mempool")
				}
				node.txOutRes[newOutPoint(&contractHash, 0)] = &chainjson.GetTxOutResult{
					Confirmations: 1, Value: 5, ScriptPubKey: chainjson.ScriptPubKeyResult{Hex: hex.EncodeToString(pkScript)}}
			}
			privBytes, _ := hex.DecodeString("b07209eec1a8fb6cfe5cb6ace36567406971a75c330db7101fb21bc679bc5330")
			node.privWIF, _ = dcrutil.NewWIF(privBytes, tChainParams.PrivateKeyID, dcrec.STEcdsaSecp256k1)
			node.changeAddr, node.newAddr = tPKHAddr, tPKHAddr

			redemption := &asset.Redemption{
				Spends: &asset.AuditInfo{
					Coin:       newOutput(&contractHash, 0, 5e8, wire.TxTreeRegular),
					Contract:   contract,
					Recipient:  addr,
					Expiration: lockTime,
					SecretHash: secretHash[:],
				},
				Secret: secret,
			}
			lostID := toCoinID(tTxHash, 0)
			st, err := wallet.ConfirmRedemption(lostID, redemption, 0)
			if (err != nil) != (tt.wantErr || tt.wantRefunded) || errors.Is(err, asset.ErrSwapRefunded) != tt.wantRefunded {
				t.Fatalf("error %v, status %+v", err, st)
			}
			if tt.wantNotFound && !errors.Is(err, asset.CoinNotFoundError) {
				t.Fatalf("error %v", err)
			}
			if sent := node.sentRawTx != nil; sent != tt.wantSent {
				t.Fatalf("sent again: %t, status %+v", sent, st)
			}
			// The VAR wallet refuses another redeem of a contract while it has one.
			wantAbandoned := ""
			if tt.unmined && tt.wantRefunded || tt.wantDropped {
				wantAbandoned = tTxHash.String()
			}
			if node.abandonedTx != wantAbandoned {
				t.Fatalf("abandoned %q, want %q", node.abandonedTx, wantAbandoned)
			}
			if tt.wantRefunded && len(wallet.mempoolRedeems) != 0 {
				t.Fatal("the redeem of a refunded contract is still watched")
			}
			if tt.unmined && tt.wantRefunded { // the redeem covers a second contract
				secret := randBytes(32)
				secretHash := sha256.Sum256(secret)
				contract, _ := dexmon.MakeContract(addr, addr, secretHash[:], lockTime.Unix(), tChainParams)
				scriptAddr, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
				_, pkScript := scriptAddr.PaymentScript()
				contractTx := newTx(&wire.OutPoint{Index: 99}, nil, pkScript)
				contractHash := contractTx.TxHash()
				chain.addRawTx(15, contractTx)
				if !spv {
					node.txOutRes[newOutPoint(&contractHash, 0)] = &chainjson.GetTxOutResult{
						Confirmations: 26, Value: 5, ScriptPubKey: chainjson.ScriptPubKeyResult{Hex: hex.EncodeToString(pkScript)}}
				}
				wallet.mempoolRedeems[secretHash] = &mempoolRedeem{txHash: *tTxHash, firstSeen: time.Now()}
				st, err := wallet.ConfirmRedemption(lostID, &asset.Redemption{
					Spends: &asset.AuditInfo{
						Coin:       newOutput(&contractHash, 0, 5e8, wire.TxTreeRegular),
						Contract:   contract,
						Recipient:  addr,
						Expiration: lockTime,
						SecretHash: secretHash[:],
					},
					Secret: secret,
				}, 0)
				if err != nil || node.sentRawTx == nil || len(node.sentRawTx.TxIn) != 1 || node.sentRawTx.TxIn[0].PreviousOutPoint.Hash != contractHash {
					t.Fatalf("second contract not redeemed on its own: error %v, status %+v", err, st)
				}
				if watched := wallet.mempoolRedeems[secretHash]; watched == nil || watched.txHash != node.sentRawTx.TxHash() {
					t.Fatalf("second contract: watching %+v", watched)
				}
			}
			if err != nil {
				return
			}
			if tt.unmined && !tt.wantDropped {
				if tt.abandonErr != nil { // tried again with a new block
					delete(node.rawErr, methodAbandonTransaction)
					stillUnmined()
					if st, err := wallet.ConfirmRedemption(lostID, redemption, 0); err != nil || st.Confs != 0 || node.abandonedTx != "" {
						t.Fatalf("no new block: error %v, status %+v", err, st)
					}
					hash, _ := chain.addRawTx(tipHeight+1, newTx(&wire.OutPoint{}, nil, tP2PKHScript))
					wallet.currentTip.Store(&block{hash: hash, height: tipHeight + 1})
					stillUnmined()
					if st, err := wallet.ConfirmRedemption(lostID, redemption, 0); !errors.Is(err, asset.ErrSwapRefunded) || node.abandonedTx != tTxHash.String() || len(wallet.mempoolRedeems) != 0 {
						t.Fatalf("new block: error %v, status %+v, abandoned %q", err, st, node.abandonedTx)
					}
					return
				}
				if st.Confs != 0 || !bytes.Equal(st.CoinID, lostID) {
					t.Fatalf("status %+v, want the redeem as unmined", st)
				}
				if len(wallet.mempoolRedeems) != 1 {
					t.Fatal("the unmined redeem is not watched")
				}
				return
			}
			if tt.name == "redeemed in the last block" {
				spendHash := spendTx.TxHash()
				if m := wallet.mempoolRedeems[secretHash]; m == nil || m.txHash != spendHash {
					t.Fatalf("watching %+v, want %s", m, spendHash)
				}
			}
			if st.Confs != tt.wantConfs {
				t.Fatalf("status %+v, want %d confirmations", st, tt.wantConfs)
			}
			if !tt.wantSent {
				spendHash := spendTx.TxHash()
				if !bytes.Equal(st.CoinID, toCoinID(&spendHash, 1)) {
					t.Fatalf("status %+v is not for input 1 of %s", st, spendHash)
				}
				return
			}
			if node.sentRawTx.TxIn[0].PreviousOutPoint.Hash != contractHash || bytes.Equal(st.CoinID, lostID) {
				t.Fatalf("sent a transaction that spends %v, status %+v", node.sentRawTx.TxIn[0].PreviousOutPoint, st)
			}

			// The second redeem is lost as well, and the wallet has the third.
			secondID := st.CoinID
			node.sentRawTx = nil
			node.newAddr, _ = stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(randBytes(20), tChainParams)
			st, err = wallet.ConfirmRedemption(st.CoinID, redemption, 0)
			if err != nil || node.sentRawTx == nil || bytes.Equal(st.CoinID, secondID) {
				t.Fatalf("not sent a third time: error %v, status %+v", err, st)
			}
			txB, _ := node.sentRawTx.Bytes()
			node.sentRawTx, node.walletTxFn = nil, func() (*walletjson.GetTransactionResult, error) {
				return &walletjson.GetTransactionResult{Hex: hex.EncodeToString(txB), Confirmations: 1}, nil
			}
			if st, err = wallet.ConfirmRedemption(st.CoinID, redemption, 0); err != nil || st.Confs != 1 || node.sentRawTx != nil {
				t.Fatalf("third redeem: error %v, status %+v", err, st)
			}
		})
	}
}

// TestAbandonTransactionSPV checks that the native wallet is told to abandon a
// transaction.
func TestAbandonTransactionSPV(t *testing.T) {
	w, dcrw := tNewSpvWallet()
	if err := Wallet(w).AbandonTransaction(tCtx, tTxHash); err != nil || dcrw.abandonedTx != tTxHash {
		t.Fatalf("error %v, abandoned %v", err, dcrw.abandonedTx)
	}
}
