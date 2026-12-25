//go:build !harness && !vspd

package mon

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"testing"
	"time"

	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrutil"
)

// TestRefundFeeRate checks that a refund pays the wallet's own rate whatever
// rate is provided, and that a rate at or over the wallet's limit does not reach
// the bond reserves.
func TestRefundFeeRate(t *testing.T) {
	wallet, node, shutdown := tNewWallet()
	defer shutdown()
	node.estFeeErr = tErr // no estimate of our own

	const contractLots = 5
	secretHash := sha256.Sum256(randBytes(32))
	addrStr := tPKHAddr.String()
	contract, err := dexmon.MakeContract(addrStr, addrStr, secretHash[:], time.Now().Add(12*time.Hour).Unix(), tChainParams)
	if err != nil {
		t.Fatal(err)
	}
	privBytes, _ := hex.DecodeString("b07209eec1a8fb6cfe5cb6ace36567406971a75c330db7101fb21bc679bc5330")
	if node.privWIF, err = dcrutil.NewWIF(privBytes, tChainParams.PrivateKeyID, dcrec.STEcdsaSecp256k1); err != nil {
		t.Fatal(err)
	}
	node.newAddr = tPKHAddr
	tipHash, _ := node.getBestBlock()
	op := newOutPoint(tTxHash, 0)
	contractVal := contractLots * int64(tLotSize)
	node.txOutRes[op] = makeGetTxOutRes(1, contractLots, nil)
	node.txOutRes[op].BestBlock = tipHash.String()

	refundFee := func(rate uint64) int64 {
		t.Helper()
		if _, err := wallet.Refund(toCoinID(tTxHash, 0), contract, rate); err != nil {
			t.Errorf("rate %d: refund error: %v", rate, err)
			return 0
		}
		return contractVal - node.sentRawTx.TxOut[0].Value
	}

	limit, fallback := wallet.config().feeRateLimit, wallet.config().fallbackFeeRate
	wantFee, wantBuffer := refundFee(fallback), wallet.BondsFeeBuffer(fallback)
	for _, rate := range []uint64{limit, 3 * limit, 1e6, math.MaxUint64/2 + 1, math.MaxUint64} {
		if fee := refundFee(rate); fee != wantFee {
			t.Errorf("rate %d: refund pays %d, want %d", rate, fee, wantFee)
		}
		if buffer := wallet.BondsFeeBuffer(rate); buffer != wantBuffer {
			t.Errorf("rate %d: bond fee buffer %d, want %d", rate, buffer, wantBuffer)
		}
	}
	for _, rate := range []uint64{0, 1, fallback / 2, limit - 1} {
		if fee := refundFee(rate); fee != wantFee {
			t.Errorf("rate %d: refund pays %d, want %d", rate, fee, wantFee)
		}
	}
	// Under the limit, the bond reserves follow the rate, from min relay up.
	for rate, wantRate := range map[uint64]uint64{1: dexmon.MinRelayFeeRate, dexmon.MinRelayFeeRate - 1: dexmon.MinRelayFeeRate,
		dexmon.MinRelayFeeRate: dexmon.MinRelayFeeRate, limit - 1: limit - 1} {
		if buffer, want := wallet.BondsFeeBuffer(rate), wantBuffer/fallback*wantRate; buffer != want {
			t.Errorf("rate %d: bond fee buffer %d, want %d", rate, buffer, want)
		}
	}
}
