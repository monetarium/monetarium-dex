//go:build !harness && !vspd

package mon

import (
	"encoding/hex"
	"errors"
	"testing"

	"decred.org/dcrdex/client/asset"
	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/wire"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestSendEstimateKeepsReserves checks that the estimate of a send picks the
// coins the send spends while bond reserves are kept, with the fee taken from
// the amount or not, and with the unmixed account set, where change does not
// count toward the reserves, and from the coin kept for the reserves when its
// change keeps them, to the atom. The estimate locks no coins. Where the send is
// refused, the estimate is refused as insufficient too: when only the coin kept
// for the reserves would pay it, and one atom past the most a fee-on-top send of
// one coin pays, where the send funds a change output too.
func TestSendEstimateKeepsReserves(t *testing.T) {
	const feeRate = 37
	addr := tPKHAddr.String()
	// The most a fee-on-top send of one coin pays: funding prices a change
	// output too.
	mostSent := uint64(1e8 - feeRate*(dexmon.MsgTxOverhead+2*dexmon.P2PKHOutputSize+dexmon.P2PKHInputSize))
	for _, tt := range []struct {
		name     string
		coins    []uint64
		reserves uint64
		val      uint64
		subtract bool
		unmixed  bool // change goes to the unmixed account
		refused  bool
		atBound  bool // the dust left over goes to the fee, which the estimate counts twice
	}{
		{name: "send", coins: []uint64{2e7, 2e7, 6e7}, reserves: 55e6, val: 3e7},
		{name: "withdraw", coins: []uint64{2e7, 2e7, 6e7}, reserves: 55e6, val: 3e7, subtract: true},
		{name: "send, unmixed account", coins: []uint64{2e7, 2e7, 6e7}, reserves: 55e6, val: 3e7, unmixed: true},
		{name: "withdraw, unmixed account", coins: []uint64{2e7, 2e7, 6e7}, reserves: 55e6, val: 3e7, subtract: true, unmixed: true},
		{name: "send, only the reserves coin", coins: []uint64{6e7}, reserves: 55e6, val: 3e7, refused: true},
		{name: "withdraw, only the reserves coin", coins: []uint64{6e7}, reserves: 55e6, val: 3e7, subtract: true, refused: true},
		{name: "send from the reserves coin, its change kept", coins: []uint64{6e7}, reserves: 3e7, val: 1e7},
		{name: "withdraw from the reserves coin, its change kept", coins: []uint64{6e7}, reserves: 3e7, val: 1e7, subtract: true},
		{name: "send from the reserves coin, unmixed account", coins: []uint64{6e7}, reserves: 3e7, val: 1e7, unmixed: true, refused: true},
		// The change of a send of 0.1 VAR from a 0.6 VAR coin is 49990528 atoms.
		{name: "send whose change is the reserves", coins: []uint64{6e7}, reserves: 49990528, val: 1e7},
		{name: "send whose change is one atom under the reserves", coins: []uint64{6e7}, reserves: 49990529, val: 1e7, refused: true},
		{name: "send of the most one coin pays", coins: []uint64{1e8}, val: mostSent, atBound: true},
		{name: "send of one atom more", coins: []uint64{1e8}, val: mostSent + 1, refused: true},
	} {
		wallet, node, shutdown := tNewWallet()
		node.changeAddr = tPKHAddr
		// The estimate prices each input at the largest P2PKH signature script.
		node.signFunc = func(msgTx *wire.MsgTx) (*wire.MsgTx, bool, error) {
			return signFunc(msgTx, dexmon.P2PKHSigScriptSize)
		}
		if tt.unmixed {
			wallet.wallet.(*rpcWallet).accountsV.Store(XCWalletAccounts{
				PrimaryAccount: tAcctName,
				UnmixedAccount: "unmixed",
				TradingAccount: "trading",
			})
		}
		wallet.bondReserves.Store(tt.reserves)
		values := make(map[chainhash.Hash]uint64)
		var balance uint64
		for i, v := range tt.coins {
			h := chainhash.Hash{byte(i + 1)}
			values[h] = v
			balance += v
			node.unspent = append(node.unspent, walletjson.ListUnspentResult{
				TxID:          h.String(),
				Address:       addr,
				Account:       tAcctName,
				Amount:        toCoinStr(float64(v) / 1e8),
				Confirmations: 5,
				ScriptPubKey:  hex.EncodeToString(tP2PKHScript),
				Spendable:     true,
			})
		}

		fee, _, estErr := wallet.EstimateSendTxFee(addr, tt.val, feeRate, tt.subtract, false)
		if node.lockedCoins != nil || len(wallet.fundingCoins) != 0 {
			t.Fatalf("%s: the estimate locked %d coins", tt.name, len(node.lockedCoins)+len(wallet.fundingCoins))
		}
		send := wallet.Send
		if tt.subtract {
			send = wallet.Withdraw
		}
		coin, sendErr := send(addr, tt.val, feeRate)
		shutdown()
		if tt.refused != errors.Is(estErr, asset.ErrInsufficientBalance) || tt.refused != errors.Is(sendErr, asset.ErrInsufficientBalance) ||
			!tt.refused && (estErr != nil || sendErr != nil) {
			t.Fatalf("%s: estimate error %v, send error %v", tt.name, estErr, sendErr)
		}
		if tt.refused || tt.atBound {
			continue
		}
		tx := node.sentRawTx
		var in, out uint64
		for _, txIn := range tx.TxIn {
			in += values[txIn.PreviousOutPoint.Hash]
		}
		for _, txOut := range tx.TxOut {
			out += uint64(txOut.Value)
		}
		kept := balance - in // the coins the send leaves, and its change unless that goes to the unmixed account
		if len(tx.TxOut) == 2 && !tt.unmixed {
			kept += uint64(tx.TxOut[1].Value)
		}
		if kept < tt.reserves {
			t.Fatalf("%s: the send leaves %d of %d reserved", tt.name, kept, tt.reserves)
		}
		if paid := in - out; fee != paid {
			t.Fatalf("%s: the send spends %d inputs and pays %d, the estimate shows %d", tt.name, len(tx.TxIn), paid, fee)
		}
		if tt.subtract {
			if taken := tt.val - coin.Value(); taken != fee {
				t.Fatalf("%s: the estimate shows %d, Withdraw takes %d off the amount", tt.name, fee, taken)
			}
		}
	}
}
