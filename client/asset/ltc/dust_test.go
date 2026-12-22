package ltc

import (
	"strings"
	"testing"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	"github.com/ltcsuite/ltcd/chaincfg"
	"github.com/ltcsuite/ltcd/ltcutil"
	"github.com/ltcsuite/ltcd/mempool"
	"github.com/ltcsuite/ltcd/txscript"
	"github.com/ltcsuite/ltcd/wire"
)

// TestDustRule checks that the wallet calls an output dust exactly when ltcd
// refuses to relay it, at its default minimum relay fee.
func TestDustRule(t *testing.T) {
	w, err := NewWallet(&asset.WalletConfig{
		Type:     walletTypeRPC,
		Settings: map[string]string{"rpcuser": "u", "rpcpassword": "p"},
		DataDir:  t.TempDir(),
	}, dex.StdOutLogger("T", dex.LevelOff), dex.Mainnet)
	if err != nil {
		t.Fatal(err)
	}
	estimator := w.(asset.TxFeeEstimator)

	for _, addrStr := range []string{
		"ltc1qx9ry0xnsz9spzw0vy7p9szyycmtk4a4xkessy5", // P2WPKH
		"LXyPtJexNLCdk99vYhgqrB2hXAdq6PQx8r",          // P2PKH
	} {
		addr, err := ltcutil.DecodeAddress(addrStr, &chaincfg.MainNetParams)
		if err != nil {
			t.Fatal(err)
		}
		pkScript, err := txscript.PayToAddrScript(addr)
		if err != nil {
			t.Fatal(err)
		}
		// ltcd's smallest relayed output, found by its own rule.
		var minOut int64 = 1
		for mempool.IsDust(wire.NewTxOut(minOut, pkScript), mempool.DefaultMinRelayTxFee) {
			minOut++
		}
		for _, val := range []int64{minOut - 1, minOut} {
			if isDust := estimateSaysDust(estimator, addrStr, uint64(val)); isDust != (val < minOut) {
				t.Fatalf("%s: value %d: wallet says dust %v, ltcd says %v", addrStr, val, isDust, val < minOut)
			}
		}
	}
}

// estimateSaysDust reports whether the estimate refuses val as dust. The dust
// check comes before the wallet node is asked for its coins, and with no node
// connected that call panics: a panic or any other error means not dust.
func estimateSaysDust(estimator asset.TxFeeEstimator, addr string, val uint64) (isDust bool) {
	defer func() { _ = recover() }()
	_, _, err := estimator.EstimateSendTxFee(addr, val, 1, false, false)
	return err != nil && strings.Contains(err.Error(), "dust")
}
