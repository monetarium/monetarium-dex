//go:build !spvlive && !harness

package ltc

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	dexltc "decred.org/dcrdex/dex/networks/ltc"
	"github.com/btcsuite/btcd/btcutil"
	btcchaincfg "github.com/btcsuite/btcd/chaincfg"
	btcchainhash "github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/ltcsuite/ltcd/txscript"
	"github.com/ltcsuite/ltcd/wire"
)

// driver is the connected exchange wallet over the rig's wallet, which is stopped.
func (r *tKeptRig) driver() (w *btc.ExchangeWalletSPV, stop func()) {
	r.Helper()
	w, err := btc.OpenSPVWallet(&btc.BTCCloneCFG{
		WalletCFG: &asset.WalletConfig{Emit: asset.NewWalletEmitter(make(chan asset.WalletNotification, 99), BipID, tLogger),
			PeersChange: func(uint32, error) {}, DataDir: r.TempDir()},
		Symbol: "ltc", Logger: tLogger, Network: dex.Regtest, ChainParams: dexltc.RegressionNetParams, WalletInfo: WalletInfo,
		DefaultFallbackFee: defaultFee, DefaultFeeRateLimit: defaultFeeRateLimit, Segwit: true, AssetID: BipID,
	}, func(string, *btc.WalletConfig, *btcchaincfg.Params, dex.Logger) btc.BTCWallet {
		r.w = openSPVWallet(r.dir, nil, dexltc.RegressionNetParams, tLogger).(*ltcSPVWallet)
		r.w.chainParams = r.params
		return r.w
	})
	if err != nil {
		r.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	wg, err := w.Connect(ctx)
	if err != nil {
		cancel()
		r.Fatal(err)
	}
	return w, func() { cancel(); wg.Wait() }
}

// TestRefundUnminedSwap checks on a real wallet that the refund of a swap that is not
// mined is sent on top of the swap, and is found again once it is mined.
func TestRefundUnminedSwap(t *testing.T) {
	r := newKeptRig(t, tNever)
	lockTime := time.Now().Add(-3 * time.Hour)
	btcAddr, err := btcutil.DecodeAddress(r.addr.String(), dexltc.RegressionNetParams)
	if err != nil {
		t.Fatal(err)
	}
	contract, err := dexbtc.MakeContract(btcAddr, btcAddr, encode.RandomBytes(32), lockTime.Unix(), true, dexltc.RegressionNetParams)
	if err != nil {
		t.Fatal(err)
	}
	scriptHash := sha256.Sum256(contract)
	pkScript := append([]byte{txscript.OP_0, txscript.OP_DATA_32}, scriptHash[:]...)
	swap := r.spend(0, 5e7)
	swap.TxOut = []*wire.TxOut{wire.NewTxOut(1e7, []byte{txscript.OP_TRUE}), wire.NewTxOut(4e7, pkScript)}
	swapHash := btcchainhash.Hash(swap.TxHash())
	r.label(swap, lockTime)
	if err := r.send(swap); err != nil {
		t.Fatal(err)
	}
	r.w.Stop()

	w, stop := r.driver()
	r.sync()
	if err := w.Unlock([]byte("pass")); err != nil {
		t.Fatal(err)
	}
	r.connect(&tPeer{asks: true, height: 1})
	r.waitFor("the sync", func() bool { ss, err := w.SyncStatus(); return err == nil && ss.Synced })
	id, err := w.Refund(btc.ToCoinID(&swapHash, 1), contract, 0)
	if err != nil {
		t.Fatalf("no refund on top of the swap: %v", err)
	}
	refundHash := btcchainhash.Hash(id[:32])
	details, err := r.w.WalletTransaction(&refundHash)
	if err != nil {
		t.Fatal(err)
	}
	if in := details.MsgTx.TxIn[0]; in.PreviousOutPoint.Hash != swapHash || in.PreviousOutPoint.Index != 1 || details.Block.Height != -1 || r.height(swap) != -1 {
		t.Errorf("the refund spends %s, at height %d", in.PreviousOutPoint, details.Block.Height)
	}
	refund, err := convertMsgTxToLTC(details.MsgTx.Copy())
	if err != nil {
		t.Fatal(err)
	}
	fetch := txscript.NewCannedPrevOutputFetcher(pkScript, 4e7)
	vm, err := txscript.NewEngine(pkScript, refund, 0, txscript.StandardVerifyFlags, nil, txscript.NewTxSigHashes(refund, fetch), 4e7, fetch)
	if err == nil {
		err = vm.Execute()
	}
	if err != nil {
		t.Errorf("the refund is not valid: %v", err)
	}

	stop()
	r.spent = append(r.spent, pkScript)
	r.mine(swap, refund)
	w, stop = r.driver()
	defer stop()
	r.sync()
	if again, err := w.Refund(btc.ToCoinID(&swapHash, 1), contract, 0); err != nil || string(again) != string(id) {
		t.Errorf("once the refund is mined: refund %x, error %v, want %x", again, err, id)
	}
}
