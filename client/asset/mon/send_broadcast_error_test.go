//go:build !harness && !vspd

package mon

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"decred.org/dcrdex/client/asset"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	chainjson "github.com/monetarium/monetarium-node/rpc/jsonrpc/types"
	"github.com/monetarium/monetarium-node/wire"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestSendBroadcastErrorWalletHasTx checks Send and Withdraw after the
// broadcast returns an error: when the wallet or the node has the tx, the sent
// coin comes back with no error, so the user is not led to send again; when
// neither has it, or a lookup fails, the broadcast's error stays.
func TestSendBroadcastErrorWalletHasTx(t *testing.T) {
	wallet, node, shutdown := tNewWallet()
	defer shutdown()
	node.changeAddr = tPKHAddr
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
		wantErr  bool
		// republish: the tx is published a second time, so the wallet,
		// which dropped it, records it again.
		republish bool
	}{
		{name: "broadcast error, wallet has the tx", sendErr: tErr, lookup: walletHas},
		{name: "wrong txid back, wallet has the tx", sendHash: &wrongHash, lookup: walletHas},
		// No lookup: the stub answers as the wallet does for a tx it lacks.
		{name: "broadcast error, wallet lacks the tx, node has it", sendErr: tErr, nodeOut: nodeHas, republish: true},
		{name: "broadcast error, neither has the tx", sendErr: tErr, wantErr: true},
		{name: "broadcast error, wallet lookup fails", sendErr: tErr, lookup: lookupFails, nodeOut: nodeHas, wantErr: true},
		{name: "broadcast error, node lookup fails", sendErr: tErr, nodeOut: nodeFails, wantErr: true},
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
			if tt.wantErr {
				if err == nil {
					t.Fatalf("%s, withdraw %v: no error, coin %v", tt.name, withdraw, coin)
				}
				if !errors.Is(err, tErr) {
					t.Fatalf("%s, withdraw %v: error %v is not the broadcast's", tt.name, withdraw, err)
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
