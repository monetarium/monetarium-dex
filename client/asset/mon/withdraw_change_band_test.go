//go:build !harness && !vspd

package mon

import (
	"encoding/hex"
	"fmt"
	"testing"

	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/wire"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestWithdrawKeepsSmallChange checks that a withdraw returns all it does not
// need as change whenever that is no dust, also where it is no more than the
// tx's fee, as it can be from 4 inputs up. The wallet then keeps its bond
// reserves to the atom, and the fee is the one shown. An atom less is dust, and
// goes to the recipient.
func TestWithdrawKeepsSmallChange(t *testing.T) {
	const feeRate, coin = 10, uint64(1e8)
	const dust = 3 * (dexmon.P2PKHOutputSize + 165) * feeRate // the smallest change made
	for _, numCoins := range []uint64{1, 3, 4, 5, 9} {
		fee := feeRate * (dexmon.MsgTxOverhead + numCoins*dexmon.P2PKHInputSize + 2*dexmon.P2PKHOutputSize)
		for _, change := range []uint64{dust - 1, dust, fee - 1, fee, fee + 1} {
			if change < dust-1 {
				continue
			}
			for _, reserves := range []uint64{0, 3e7} {
				name := fmt.Sprintf("%d coins, change %d, reserves %d", numCoins, change, reserves)
				if change < dust && reserves > 0 {
					continue // it would take one more coin
				}
				wallet, node, shutdown := tNewWallet()
				node.changeAddr = tPKHAddr
				node.signFunc = func(msgTx *wire.MsgTx) (*wire.MsgTx, bool, error) {
					return signFunc(msgTx, dexmon.P2PKHSigScriptSize)
				}
				wallet.bondReserves.Store(reserves)
				var coins []uint64
				for range numCoins {
					coins = append(coins, coin)
				}
				if reserves > 0 { // the change makes them whole
					coins = append(coins, reserves-change)
				}
				var balance uint64
				for i, v := range coins {
					balance += v
					node.unspent = append(node.unspent, walletjson.ListUnspentResult{
						TxID:          chainhash.Hash{1}.String(),
						Vout:          uint32(i),
						Address:       tPKHAddr.String(),
						Account:       tAcctName,
						Amount:        toCoinStr(float64(v) / 1e8),
						Confirmations: 5,
						ScriptPubKey:  hex.EncodeToString(tP2PKHScript),
						Spendable:     true,
					})
				}

				val := numCoins*coin - change
				shown, _, estErr := wallet.EstimateSendTxFee(tPKHAddr.String(), val, feeRate, true, false)
				sent, err := wallet.Withdraw(tPKHAddr.String(), val, feeRate)
				shutdown()
				if estErr != nil || err != nil {
					t.Fatalf("%s: estimate error %v, withdraw error %v", name, estErr, err)
				}
				tx := node.sentRawTx
				if change < dust {
					want := balance - (fee - dexmon.P2PKHOutputSize*feeRate) // no change output to pay for
					if len(tx.TxOut) != 1 || sent.Value() != want {
						t.Errorf("%s: %d outputs, %d sent, want 1 and %d", name, len(tx.TxOut), sent.Value(), want)
					}
					continue
				}
				left := balance
				for _, in := range tx.TxIn {
					left -= coins[in.PreviousOutPoint.Index]
				}
				if len(tx.TxOut) > 1 {
					left += uint64(tx.TxOut[1].Value)
				}
				if left != balance-val {
					t.Errorf("%s: the wallet keeps %d, want %d", name, left, balance-val)
				}
				if paid := val - sent.Value(); shown != fee || paid != fee {
					t.Errorf("%s: fee shown %d, taken %d, want %d", name, shown, int64(paid), fee)
				}
			}
		}
	}
}
