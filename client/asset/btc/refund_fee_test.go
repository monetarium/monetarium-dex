//go:build !spvlive && !harness

package btc

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
)

// tRefundNode counts the addresses requested, and with keyErr set fails the next
// request for a private key.
type tRefundNode struct {
	Wallet
	keyErr error
	addrs  int
}

func (w *tRefundNode) ExternalAddress() (btcutil.Address, error) {
	w.addrs++
	return w.Wallet.ExternalAddress()
}

func (w *tRefundNode) PrivKeyForAddress(addr string) (*btcec.PrivateKey, error) {
	if err := w.keyErr; err != nil {
		w.keyErr = nil
		return nil, err
	}
	return w.Wallet.PrivKeyForAddress(addr)
}

// TestRefundFeeRate checks that a refund pays the wallet's own rate whatever
// rate is provided, and that a rate at or over the wallet's limit does not reach
// the bond reserves.
func TestRefundFeeRate(t *testing.T) {
	runRubric(t, testRefundFeeRate)
}

func testRefundFeeRate(t *testing.T, segwit bool, walletType string) {
	wallet, node, shutdown := tNewWallet(segwit, walletType)
	defer shutdown()
	node.estFeeErr = tErr // no estimate of our own

	const contractVal = 1e6
	_, _, pkScript, contract, addr, _, _ := makeSwapContract(segwit, time.Hour*12)
	node.txOutRes = newTxOutResult(nil, contractVal, 2)
	node.newAddress = addr.String()
	privKey, _ := btcec.PrivKeyFromBytes(randBytes(32))
	node.privKeyForAddr, _ = btcutil.NewWIF(privKey, &chaincfg.MainNetParams, true)
	tx := makeRawTx([]dex.Bytes{pkScript}, []*wire.TxIn{dummyInput()})
	tx.TxOut[0].Value = contractVal
	txHash := tx.TxHash()
	blockHash, _ := node.addRawTx(1, tx)
	node.getCFilterScripts[*blockHash] = [][]byte{pkScript}
	node.getTransactionErr = WalletTransactionNotFound

	refundFee := func(rate uint64) int64 {
		t.Helper()
		node.sentRawTx = nil
		if _, err := wallet.Refund(ToCoinID(&txHash, 0), contract, rate); err != nil {
			t.Errorf("rate %d: refund error: %v", rate, err)
			return 0
		}
		return contractVal - node.sentRawTx.TxOut[0].Value
	}

	limit, fallback := wallet.feeRateLimit(), wallet.fallbackFeeRate()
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
	if walletType == walletTypeRPC { // the wallet's own estimate comes first
		node.estFeeErr = nil
		if fee, want := refundFee(1), wantFee/int64(fallback)*int64(optimalFeeRate); fee != want {
			t.Errorf("refund pays %d, want %d", fee, want)
		}
		node.estFeeErr = tErr
	}
	// Without an estimate, a contract that cannot pay the fallback is refunded at
	// the fallback halved until it can.
	const smallVal = 20_000
	node.txOutRes = newTxOutResult(nil, smallVal, 2)
	tx.TxOut[0].Value = smallVal
	wantRate := fallback / 4 // 1/2 leaves dust
	if !segwit {
		wantRate = fallback / 8
	}
	for _, rate := range []uint64{0, 5, fallback - 1, limit} {
		node.sentRawTx = nil
		if _, err := wallet.Refund(ToCoinID(&txHash, 0), contract, rate); err != nil {
			t.Errorf("small contract, rate %d: refund error: %v", rate, err)
			continue
		}
		if fee, want := smallVal-node.sentRawTx.TxOut[0].Value, wantFee/int64(fallback)*int64(wantRate); fee != want {
			t.Errorf("small contract, rate %d: refund pays %d, want %d", rate, fee, want)
		}
	}
	// With an estimate, the wallet does not go below it on its own.
	if walletType == walletTypeRPC {
		node.estFeeErr = nil
		node.txOutRes = newTxOutResult(nil, 5_000, 2)
		if _, err := wallet.Refund(ToCoinID(&txHash, 0), contract, 0); !errors.Is(err, errRefundTooSmall) {
			t.Errorf("contract too small for the estimate: refund error %v", err)
		}
		node.estFeeErr = tErr
	}
	// Under the limit, the bond reserves follow the rate.
	for _, rate := range []uint64{1, fallback / 2, limit - 1} {
		if buffer, want := wallet.BondsFeeBuffer(rate), wantBuffer/fallback*rate; buffer != want {
			t.Errorf("rate %d: bond fee buffer %d, want %d", rate, buffer, want)
		}
	}

	// All tries for a small contract take one address. The wallet's goroutines
	// have stopped, so its node can be changed.
	shutdown()
	refundNode := &tRefundNode{Wallet: wallet.node}
	wallet.node = refundNode
	if _, err := wallet.Refund(ToCoinID(&txHash, 0), contract, 0); err != nil || refundNode.addrs != 1 {
		t.Errorf("small contract: %d addresses requested, refund error %v", refundNode.addrs, err)
	}
	// An error other than a contract too small does not lower the rate.
	node.txOutRes = newTxOutResult(nil, contractVal, 2)
	tx.TxOut[0].Value = contractVal
	refundNode.keyErr = tErr
	if _, err := wallet.Refund(ToCoinID(&txHash, 0), contract, 0); !errors.Is(err, tErr) {
		t.Errorf("refund with a failed key request: error %v", err)
	}
	// An outside fee source that does not answer gives a rate of 0 and no error.
	cfg := *wallet.cfgV.Load().(*baseWalletConfig)
	cfg.apiFeeFallback = true
	wallet.cfgV.Store(&cfg)
	wallet.feeCache = &feeRateCache{f: func(context.Context, dex.Network) (uint64, error) { return 0, tErr }}
	if rate, err := wallet.feeRate(2); rate != 0 || err != nil {
		t.Fatalf("fee rate %d, error %v without an answer", rate, err)
	}
	if fee := refundFee(1); fee != wantFee {
		t.Errorf("no answer from the fee source: refund pays %d, want %d", fee, wantFee)
	}
}
