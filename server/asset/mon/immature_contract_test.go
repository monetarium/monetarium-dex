//go:build !dcrlive

package mon

import (
	"errors"
	"testing"

	chainjson "github.com/monetarium/monetarium-node/rpc/jsonrpc/types"
	"github.com/monetarium/monetarium-node/wire"
)

// TestContractExpiryMaturity checks that a swap contract in a transaction with an
// expiry is refused until the network lets its output be spent, while the same
// contract without one is accepted at once. A coinbase is refused as before.
func TestContractExpiryMaturity(t *testing.T) {
	be, shutdown := testBackend()
	defer shutdown()

	const height = 32
	maturity := int64(chainParams.CoinbaseMaturity)
	for _, tt := range []struct {
		name          string
		expiry        uint32
		confirmations int64
		refused       bool
		coinbase      bool
	}{
		{"none, unmined", wire.NoExpiryValue, 0, false, false},
		{"none, mined", wire.NoExpiryValue, 1, false, false},
		{"expiry, unmined", 1, 0, true, false},
		{"expiry, mined", 1, 1, true, false},
		{"expiry, one block short", 1, maturity - 1, true, false},
		{"expiry, mature", 1, maturity, false, false},
		{"coinbase, mined", wire.NoExpiryValue, 1, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cleanTestChain()
			swap := testMsgTxSwapInit(varAtoms)
			swap.tx.Expiry = tt.expiry
			txHash := swap.tx.TxHash()
			if tt.confirmations == 0 {
				testAddTxVerbose(swap.tx, &txHash, nil, 0, 0)
			} else {
				blockHash := testAddBlockVerbose(nil, tt.confirmations, height, 1)
				verboseTx := testAddTxVerbose(swap.tx, &txHash, blockHash, height, tt.confirmations)
				if tt.coinbase {
					verboseTx.Vin = []chainjson.Vin{{Coinbase: "00"}}
				}
			}
			_, err := be.Contract(toCoinID(&txHash, 0), swap.contract)
			if refused := errors.Is(err, immatureTransactionError); refused != tt.refused || err != nil && !refused {
				t.Fatalf("refused %t, want %t: %v", refused, tt.refused, err)
			}
		})
	}
}
