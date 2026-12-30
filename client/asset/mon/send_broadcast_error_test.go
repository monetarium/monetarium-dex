//go:build !harness && !vspd

package mon

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"decred.org/dcrdex/client/asset"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrjson"
	chainjson "github.com/monetarium/monetarium-node/rpc/jsonrpc/types"
	"github.com/monetarium/monetarium-node/wire"
	walleterrors "github.com/monetarium/monetarium-wallet/errors"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestSendBroadcastErrorWalletHasTx checks Send and Withdraw after the
// broadcast returns an error: when the wallet or the node has the tx, the sent
// coin comes back with no error, so the user is not led to send again. When
// neither has it, the broadcast's error stays only if no peer can have the tx: the
// node refused it, or an SPV wallet had no peers. Else the error says that the tx
// may have been sent, with its ID.
func TestSendBroadcastErrorWalletHasTx(t *testing.T) {
	wallet, node, shutdown := tNewWallet()
	defer shutdown()
	node.changeAddr = tPKHAddr
	rpcw := wallet.wallet.(*rpcWallet)
	defer func() { rpcw.spvMode = false }()
	refused := dcrjson.NewRPCError(dcrjson.ErrRPCMisc, "rejected by the node")
	addr := tPKHAddr.String()
	wrongHash := chainhash.Hash{0x01}

	walletHas := func() (*walletjson.GetTransactionResult, error) {
		b, err := node.sentRawTx.Bytes()
		if err != nil {
			return nil, err
		}
		return &walletjson.GetTransactionResult{Hex: hex.EncodeToString(b)}, nil
	}
	lookupErr := errors.New("lookup error")
	nodeHas := func(txHash *chainhash.Hash, vout uint32, tree int8) (*chainjson.GetTxOutResult, error) {
		if *txHash != node.sentRawTx.TxHash() || vout != 0 || tree != wire.TxTreeRegular {
			return nil, nil
		}
		return &chainjson.GetTxOutResult{Value: 0.5, ScriptPubKey: chainjson.ScriptPubKeyResult{Hex: hex.EncodeToString(tP2PKHScript)}}, nil
	}
	nodeFails := func(*chainhash.Hash, uint32, int8) (*chainjson.GetTxOutResult, error) {
		return nil, lookupErr
	}
	lookupFails := func() (*walletjson.GetTransactionResult, error) {
		return nil, lookupErr
	}

	for _, tt := range []struct {
		name     string
		sendErr  error
		sendHash *chainhash.Hash
		lookup   func() (*walletjson.GetTransactionResult, error)
		nodeOut  func(*chainhash.Hash, uint32, int8) (*chainjson.GetTxOutResult, error)
		spv      bool
		wantErr  bool // the broadcast's, for a tx that is not out
		maybe    bool // the broadcast's, in a TxMaybeSentError
		// republish: the tx is published a second time, so the wallet,
		// which dropped it, records it again.
		republish bool
	}{
		{name: "broadcast error, wallet has the tx", sendErr: tErr, lookup: walletHas},
		{name: "wrong txid back, wallet has the tx", sendHash: &wrongHash, lookup: walletHas},
		// No lookup: the stub answers as the wallet does for a tx it lacks.
		{name: "broadcast error, wallet lacks the tx, node has it", sendErr: tErr, nodeOut: nodeHas, republish: true},
		{name: "refused, neither has the tx", sendErr: refused, wantErr: true},
		{name: "refused, wallet lookup fails", sendErr: refused, lookup: lookupFails, nodeOut: nodeHas, maybe: true},
		// The wallet daemon reports its own lost link to the node as a refusal.
		{name: "refused, node lookup fails", sendErr: refused, nodeOut: nodeFails, maybe: true},
		{name: "reply lost, neither has the tx", sendErr: tErr, maybe: true},
		{name: "wrong txid back, neither has the tx", sendHash: &wrongHash, maybe: true},
		{name: "SPV, no peers", spv: true, sendErr: walleterrors.E(walleterrors.NoPeers), wantErr: true},
		{name: "SPV, no peers, wallet lookup fails", spv: true, sendErr: walleterrors.E(walleterrors.NoPeers), lookup: lookupFails, maybe: true},
		{name: "SPV, closed while sending", spv: true, sendErr: context.Canceled, maybe: true},
		{name: "SPV daemon, any error", spv: true, sendErr: refused, maybe: true},
	} {
		for _, withdraw := range []bool{false, true} {
			node.unspent = []walletjson.ListUnspentResult{{
				TxID:          tTxID,
				Address:       addr,
				Account:       tAcctName,
				Amount:        toCoinStr(1),
				Confirmations: 5,
				ScriptPubKey:  hex.EncodeToString(tP2PKHScript),
				Spendable:     true,
			}}
			rpcw.spvMode = tt.spv
			node.sentRawTx, node.sentRawTxs = nil, nil
			node.sendRawErr, node.sendRawHash, node.walletTxFn, node.txOutFn = tt.sendErr, tt.sendHash, tt.lookup, tt.nodeOut

			var coin asset.Coin
			var err error
			if withdraw {
				coin, err = wallet.Withdraw(addr, 5e7, optimalFeeRate)
			} else {
				coin, err = wallet.Send(addr, 5e7, optimalFeeRate)
			}
			if node.sentRawTx == nil {
				t.Fatalf("%s, withdraw %v: nothing broadcast", tt.name, withdraw)
			}
			wantPublished := 1
			if tt.republish {
				wantPublished = 2
			}
			if len(node.sentRawTxs) != wantPublished {
				t.Fatalf("%s, withdraw %v: published %d times, want %d", tt.name, withdraw, len(node.sentRawTxs), wantPublished)
			}
			if node.sentRawTxs[len(node.sentRawTxs)-1].TxHash() != node.sentRawTxs[0].TxHash() {
				t.Fatalf("%s, withdraw %v: published another tx the second time", tt.name, withdraw)
			}
			if tt.wantErr || tt.maybe {
				if err == nil {
					t.Fatalf("%s, withdraw %v: no error, coin %v", tt.name, withdraw, coin)
				}
				raw := hex.EncodeToString(wallet.wireBytes(node.sentRawTx))
				if strings.Contains(err.Error(), raw) {
					t.Fatalf("%s, withdraw %v: the error has the transaction: %v", tt.name, withdraw, err)
				}
				if _, err := wallet.broadcastTx(node.sentRawTx); tt.sendErr != nil && (err == nil || !strings.Contains(err.Error(), raw)) {
					t.Fatalf("%s: a refund's error does not have the transaction: %v", tt.name, err)
				}
				if tt.sendErr != nil && !errors.Is(err, tt.sendErr) {
					t.Fatalf("%s, withdraw %v: error %v is not the broadcast's", tt.name, withdraw, err)
				}
				var maybe *asset.TxMaybeSentError
				if errors.As(err, &maybe) != tt.maybe || errors.Is(err, asset.ErrTxMaybeSent) != tt.maybe {
					t.Fatalf("%s, withdraw %v: want may have been sent %t, got error %v", tt.name, withdraw, tt.maybe, err)
				}
				if txID := node.sentRawTx.TxHash().String(); tt.maybe && maybe.TxID != txID {
					t.Fatalf("%s, withdraw %v: error names %s, want %s", tt.name, withdraw, maybe.TxID, txID)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s, withdraw %v: error %v for a tx the wallet has", tt.name, withdraw, err)
			}
			txHash := node.sentRawTx.TxHash()
			if want := toCoinID(&txHash, 0); !bytes.Equal(coin.ID(), want) {
				t.Fatalf("%s, withdraw %v: coin %x, want the sent tx's %x", tt.name, withdraw, coin.ID(), want)
			}
			if want := uint64(node.sentRawTx.TxOut[0].Value); coin.Value() != want {
				t.Fatalf("%s, withdraw %v: coin value %d, want the sent output's %d", tt.name, withdraw, coin.Value(), want)
			}
		}
	}
}
