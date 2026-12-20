//go:build !harness && !vspd

package mon

import (
	"encoding/hex"
	"reflect"
	"slices"
	"testing"

	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/wire"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestWithdrawKeepsReservesRepeatably pins the coins kept for the bond reserves
// where several sets keep them equally well: the fixed seed's pick, the same on
// every call and however the wallet lists the coins. Ten coins of 0.1 VAR from
// two transactions with reserves of 0.3: any three of them fund the reserves
// equally well, and a withdraw of the other seven's total spends exactly those
// seven. The seven are the ones the fixed seed's pick leaves, listed forward or
// in reverse.
func TestWithdrawKeepsReservesRepeatably(t *testing.T) {
	coins := make([]uint64, 10)
	for i := range coins {
		coins[i] = 1e7
	}
	want := []bool{true, false, false, true, false, true, true, true, true, true}
	for _, reverse := range []bool{false, true} {
		spent := withdrawSpends(t, coins, reverse, 3e7, 7e7)
		if !reflect.DeepEqual(spent, want) {
			t.Fatalf("listed in reverse %v: spent coins %v, want %v", reverse, spent, want)
		}
	}
}

// TestWithdrawKeepsReservesByAmount checks that the coins kept for the reserves
// are searched smallest first, whatever their outpoints: coins of 0.01, 0.05
// and 0.1 VAR, the larger ones on the smaller outpoints, with reserves of 0.04.
// The 0.05 is the coin that keeps them with least over, and a withdraw of 0.05
// must not spend it.
func TestWithdrawKeepsReservesByAmount(t *testing.T) {
	spent := withdrawSpends(t, []uint64{1e7, 5e6, 1e6}, false, 4e6, 5e6)
	if spent[1] {
		t.Fatalf("spent coins %v: the 0.05 kept for the reserves was spent", spent)
	}
}

// withdrawSpends withdraws val with the given bond reserves from coins split
// between two transactions, listed in order or in reverse, and returns which
// coins the withdraw spends. Coin i is output i%5 of transaction i/5+1, so
// outpoint order follows i.
func withdrawSpends(t *testing.T, coins []uint64, reverse bool, reserves, val uint64) []bool {
	t.Helper()
	wallet, node, shutdown := tNewWallet()
	defer shutdown()
	node.changeAddr = tPKHAddr
	wallet.bondReserves.Store(reserves)
	index := make(map[wire.OutPoint]int)
	for i, v := range coins {
		op := wire.OutPoint{Hash: chainhash.Hash{byte(i/5 + 1)}, Index: uint32(i % 5)}
		index[op] = i
		node.unspent = append(node.unspent, walletjson.ListUnspentResult{
			TxID:          op.Hash.String(),
			Vout:          op.Index,
			Address:       tPKHAddr.String(),
			Account:       tAcctName,
			Amount:        toCoinStr(float64(v) / 1e8),
			Confirmations: 5,
			ScriptPubKey:  hex.EncodeToString(tP2PKHScript),
			Spendable:     true,
		})
	}
	if reverse {
		slices.Reverse(node.unspent)
	}
	if _, err := wallet.Withdraw(tPKHAddr.String(), val, 20); err != nil {
		t.Fatalf("withdraw error: %v", err)
	}
	spent := make([]bool, len(coins))
	for _, in := range node.sentRawTx.TxIn {
		op := in.PreviousOutPoint
		i, ok := index[wire.OutPoint{Hash: op.Hash, Index: op.Index}]
		if !ok {
			t.Fatalf("input %v is not a listed coin", op)
		}
		spent[i] = true
	}
	return spent
}
