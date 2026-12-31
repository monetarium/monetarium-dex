//go:build !harness && !vspd

package mon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex"
	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	walleterrors "github.com/monetarium/monetarium-wallet/errors"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// tRefundPeers is a wallet with an unmined spend and with peers.
type tRefundPeers struct {
	Wallet
	spend, got *wire.MsgTx
}

func (w *tRefundPeers) unminedSpends(_ context.Context, out outPoint) ([]*wire.MsgTx, error) {
	if w.spend == nil || inputOf(w.spend, out) < 0 {
		return nil, nil
	}
	return []*wire.MsgTx{w.spend}, nil
}

func (w *tRefundPeers) relay(_ context.Context, tx *wire.MsgTx) error {
	w.got = tx
	return nil
}

// TestRefundUnminedSwap checks the refund of a swap that is not mined: a synced
// wallet sends it on top of the swap, and one that is out already is returned, as the
// wallet refuses a second one, but only if it is ours.
func TestRefundUnminedSwap(t *testing.T) {
	const val = 5e8
	for _, tt := range []struct {
		name            string
		spv             bool
		pending         string // what spends the contract, not mined
		mined, unsynced bool
		unknown         bool
		spent, drops    bool // the spend is mined, or is dropped
		refused         bool // our refund, by the wallet
		dropErr, err    error
		want            string
	}{
		{name: "SPV", spv: true, want: "new"},
		{name: "RPC", want: "new"},
		{name: "SPV, behind", spv: true, unsynced: true},
		{name: "SPV, not in the wallet", spv: true, unknown: true},
		{name: "SPV, refund pending", spv: true, pending: "refund", want: "pending"},
		{name: "SPV, swap mined, refund pending", spv: true, mined: true, pending: "refund", want: "pending"},
		{name: "SPV, refund of another swap pending", spv: true, pending: "other", want: "new"},
		{name: "SPV, redemption pending", spv: true, pending: "redeem", want: "new", drops: true},
		{name: "SPV, redemption not dropped", spv: true, pending: "redeem", dropErr: tErr, err: tErr},
		{name: "SPV, refused beside another spend", spv: true, refused: true, err: walleterrors.DoubleSpend},
		{name: "SPV, refund that is not ours pending", spv: true, pending: "not ours", want: "new", drops: true},
		{name: "SPV, refund mined", spv: true, mined: true, spent: true, pending: "refund", want: "pending"},
		{name: "SPV, redemption mined", spv: true, mined: true, spent: true, pending: "redeem"},
		{name: "SPV, redemption with a refund script beside it mined", spv: true, mined: true, spent: true, pending: "both"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wallet, node, shutdown := tNewWalletMonitorBlocks(false)
			defer shutdown()
			wallet.wallet.(*rpcWallet).spvMode = tt.spv
			node.rawRes[methodSyncStatus], _ = json.Marshal(&walletjson.SyncStatusResult{Synced: !tt.unsynced})
			node.rawRes[methodGetPeerInfo], _ = json.Marshal([]*walletjson.GetPeerInfoResult{{StartingHeight: 3}})
			node.newAddr = tPKHAddr
			privBytes, _ := hex.DecodeString("b07209eec1a8fb6cfe5cb6ace36567406971a75c330db7101fb21bc679bc5330")
			var err error
			if node.privWIF, err = dcrutil.NewWIF(privBytes, tChainParams.PrivateKeyID, dcrec.STEcdsaSecp256k1); err != nil {
				t.Fatal(err)
			}

			secret := randBytes(32)
			secretHash := sha256.Sum256(secret)
			lockTime := time.Now().Add(-time.Hour)
			ourAddr, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(stdaddr.Hash160(node.privWIF.PubKey()), tChainParams)
			if err != nil {
				t.Fatal(err)
			}
			contract, err := dexmon.MakeContract(tPKHAddr.String(), ourAddr.String(), secretHash[:], lockTime.Unix(), tChainParams)
			if err != nil {
				t.Fatal(err)
			}
			scriptAddr, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
			_, pkScript := scriptAddr.PaymentScript()
			newTx := func(prevOut *wire.OutPoint, sigScript, script []byte) *wire.MsgTx {
				tx := wire.NewMsgTx()
				tx.AddTxIn(wire.NewTxIn(prevOut, 1, sigScript))
				tx.AddTxOut(wire.NewTxOut(val, script))
				return tx
			}
			swap := newTx(&wire.OutPoint{}, nil, tP2PKHScript)
			swap.TxOut[0].Value = 7
			swap.AddTxOut(wire.NewTxOut(val, pkScript))
			swapHash := swap.TxHash()
			chain := node.blockchain
			for h := int64(1); h <= 3; h++ {
				chain.addRawTx(h, newTx(&wire.OutPoint{Index: uint32(h)}, nil, tP2PKHScript))
			}
			chain.verboseBlocks[*chain.mainchain[1]].Header.Timestamp = time.Now().Add(-90 * 24 * time.Hour) // the scan ends here
			switch {
			case tt.mined:
				chain.addRawTx(4, swap)
			case !tt.unknown:
				chain.addRawTx(-1, swap)
			}

			db := btc.NewBadgerTxDB(t.TempDir(), tLogger)
			cm := dex.NewConnectionMaster(db)
			if err := cm.ConnectOnce(tCtx); err != nil {
				t.Fatal(err)
			}
			defer cm.Disconnect()
			wallet.previouslySynced.Store(true) // no history sync beside the test
			wallet.txHistoryDB.Store(db)

			var spender *wire.MsgTx
			if tt.pending != "" {
				spends := swapHash
				sigScript, _ := dexmon.RefundP2SHContract(contract, randBytes(73), randBytes(33))
				switch tt.pending {
				case "other":
					spends = chainhash.Hash{7}
				case "redeem", "both":
					sigScript, _ = dexmon.RedeemP2SHContract(contract, randBytes(73), randBytes(33), secret)
				}
				spender = newTx(wire.NewOutPoint(&spends, 1, wire.TxTreeRegular), sigScript, tP2PKHScript)
				spender.TxOut[0].Value = val - 1000
				if tt.pending == "both" {
					other, _ := dexmon.RefundP2SHContract(contract, randBytes(73), randBytes(33))
					spender.TxIn = []*wire.TxIn{wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{7}}, 1, other), spender.TxIn[0]}
				}
				if tt.pending == "refund" || tt.pending == "not ours" { // one that we have signed
					if spender, _, _, _, err = wallet.refundTx(toCoinID(&swapHash, 1), contract, val, tPKHAddr, 20); err != nil {
						t.Fatal(err)
					}
				}
				if tt.pending == "not ours" {
					spender.TxIn[0].SignatureScript, _ = dexmon.RefundP2SHContract(contract, randBytes(73), node.privWIF.PubKey())
				}
				height := int64(-1)
				if tt.spent {
					height = 5
				}
				chain.addRawTx(height, spender)
			}
			if tt.dropErr != nil {
				node.rawErr[methodAbandonTransaction] = tt.dropErr
			}
			peers := &tRefundPeers{Wallet: wallet.wallet, spend: spender}
			if tt.spv {
				wallet.wallet = peers
			}
			if tt.refused {
				node.sendRawErr = walleterrors.E(walleterrors.DoubleSpend)
			}
			tip, err := wallet.getBestBlock(wallet.ctx)
			if err != nil {
				t.Fatal(err)
			}
			wallet.currentTip.Store(tip)

			id, err := wallet.Refund(toCoinID(&swapHash, 1), contract, 0)
			if tt.want == "" {
				if tt.err == nil {
					tt.err = asset.CoinNotFoundError
				}
				if !errors.Is(err, tt.err) || (node.sentRawTx != nil) != tt.refused || peers.got != node.sentRawTx {
					t.Fatalf("sent %t, given to the peers %t, error %v", node.sentRawTx != nil, peers.got != nil, err)
				}
				if tt.refused {
					node.sendRawErr, node.sentRawTx = nil, nil
					id, err := wallet.Refund(toCoinID(&swapHash, 1), contract, 0)
					if relayed := peers.got.TxHash(); err != nil || node.sentRawTx != peers.got || !bytes.Equal(id, toCoinID(&relayed, 0)) {
						t.Errorf("the next attempt does not send the same refund: returned %x, error %v", id, err)
					}
				}
				return
			}
			refund := node.sentRawTx
			if err != nil || (refund == nil) != (tt.want == "pending") {
				t.Fatalf("sent %t, error %v", refund != nil, err)
			}
			if refund == nil {
				refund = spender
			}
			sent, in := refund.TxHash(), refund.TxIn[0]
			if in.PreviousOutPoint.Hash != swapHash || in.PreviousOutPoint.Index != 1 || !dexmon.IsRefundScript(0, in.SignatureScript, contract) || !bytes.Equal(id, toCoinID(&sent, 0)) {
				t.Errorf("refund %s, a spend of %s, and returned %x", sent, in.PreviousOutPoint, id)
			}
			if err := wallet.checkSpend(refund, 0, contract); err != nil {
				t.Errorf("no valid spend: %v", err)
			}
			wallet.pendingTxsMtx.RLock()
			tx := wallet.pendingTxs[sent]
			wallet.pendingTxsMtx.RUnlock()
			if fee := uint64(val - refund.TxOut[0].Value); tx == nil || tx.Amount != val || tx.Fees != fee || fee == 0 ||
				tx.Type != asset.Refund || tx.ID != sent.String() || !tx.Submitted {
				t.Errorf("in the history as %+v, want amount %d and fee %d", tx, uint64(val), fee)
			}
			if dropped := spender != nil && node.abandonedTx == spender.TxHash().String(); dropped != tt.drops {
				t.Errorf("the pending spend is dropped: %t", dropped)
			}
		})
	}
}
