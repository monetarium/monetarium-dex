//go:build !spvlive && !harness

package btc

import (
	"context"
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex/encode"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// driver is the exchange wallet over the rig's wallet as it is now.
func (r *tKeptRig) driver() (*baseWallet, *spvWallet) {
	r.Helper()
	w, err := newUnconnectedWallet(&BTCCloneCFG{
		WalletCFG: &asset.WalletConfig{Emit: asset.NewWalletEmitter(make(chan asset.WalletNotification, 99), BipID, tLogger),
			PeersChange: func(uint32, error) {}, DataDir: r.TempDir()},
		Symbol: "btc", Logger: tLogger, ChainParams: r.params, WalletInfo: WalletInfo, DefaultFallbackFee: defaultFee,
		DefaultFeeRateLimit: defaultFeeRateLimit, Segwit: true, FeeEstimator: rpcFeeRate, AddressDecoder: btcutil.DecodeAddress,
	}, &WalletConfig{})
	if err != nil {
		r.Fatal(err)
	}
	node := &spvWallet{wallet: r.w, cl: &btcChainService{r.w.cl}, log: tLogger, chainParams: r.params, acctName: defaultAcctName,
		decodeAddr: btcutil.DecodeAddress, cfg: &WalletConfig{}, tipChan: make(chan *BlockVector, 1)}
	node.BlockFiltersScanner = NewBlockFiltersScanner(node, tLogger)
	w.setNode(node)
	return w, node
}

// TestRefundUnminedSwap checks the refund of a swap that is not mined, on a real
// wallet: it is sent on top of the swap if the wallet is synced, and found again once
// it is mined, but a redemption that pays to us is no refund.
func TestRefundUnminedSwap(t *testing.T) {
	r := newKeptRig(t, tNever)
	if err := r.w.Unlock([]byte("pass"), nil); err != nil {
		t.Fatal(err)
	}
	lockTime := time.Now().Add(-3 * time.Hour)
	secret := encode.RandomBytes(32)
	contract, err := dexbtc.MakeContract(r.addr, r.addr, encode.RandomBytes(32), lockTime.Unix(), true, r.params)
	if err != nil {
		t.Fatal(err)
	}
	contractAddr, err := scriptHashAddress(true, contract, r.params)
	if err != nil {
		t.Fatal(err)
	}
	pkScript := payTo(t, contractAddr)
	newSwap := func(coin uint32) (*wire.MsgTx, []byte) {
		swap := r.spend(coin, 5e7)
		swap.TxOut = []*wire.TxOut{wire.NewTxOut(1e7, []byte{txscript.OP_TRUE}), wire.NewTxOut(4e7, pkScript)}
		h := swap.TxHash()
		return swap, ToCoinID(&h, 1)
	}
	swap, swapID := newSwap(0)
	_, unknownID := newSwap(1)

	w, node := r.driver()
	if _, _, err := w.SwapConfirmations(context.Background(), unknownID, contract, lockTime); !errors.Is(err, asset.ErrSwapNotInitiated) || errors.Is(err, asset.CoinNotFoundError) {
		t.Errorf("confirmations of a swap that is nowhere: error %v", err)
	}
	r.label(swap, lockTime)
	if err := r.send(swap); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string][]byte{"no peers": swapID, "unknown swap": unknownID} {
		if _, err := w.Refund(id, contract, 0); !errors.Is(err, asset.CoinNotFoundError) {
			t.Errorf("%s: error %v", name, err)
		}
	}
	r.connect(&tPeer{asks: true, height: 1})
	r.waitFor("the sync", func() bool { ss, err := w.SyncStatus(); return err == nil && ss.Synced })
	if _, err := w.Refund(unknownID, contract, 0); !errors.Is(err, asset.CoinNotFoundError) {
		t.Errorf("synced, unknown swap: error %v", err)
	}
	txHash, _, _ := decodeCoinID(swapID)
	if _, err := node.unminedOutput(txHash, uint32(len(swap.TxOut))); !errors.Is(err, asset.CoinNotFoundError) {
		t.Errorf("output out of range: error %v", err)
	}

	id, err := w.Refund(swapID, contract, 0)
	if err != nil {
		t.Fatalf("no refund on top of the swap: %v", err)
	}
	refundHash, _, _ := decodeCoinID(id)
	details, err := r.w.WalletTransaction(refundHash)
	if err != nil {
		t.Fatal(err)
	}
	refund := &details.MsgTx
	fetch := txscript.NewCannedPrevOutputFetcher(pkScript, swap.TxOut[1].Value)
	vm, err := txscript.NewEngine(pkScript, refund, 0, txscript.StandardVerifyFlags, nil,
		txscript.NewTxSigHashes(refund, fetch), swap.TxOut[1].Value, fetch)
	if err == nil {
		err = vm.Execute()
	}
	if err != nil {
		t.Errorf("the refund is not valid: %v", err)
	}
	if refund.LockTime != uint32(lockTime.Unix()) || r.height(swap) != -1 || r.height(refund) != -1 {
		t.Errorf("lock time %d, swap at %d, refund at %d", refund.LockTime, r.height(swap), r.height(refund))
	}

	// Redeemed, with an output for us and without.
	redeemed := func(coin uint32, script []byte) (swap, redeem *wire.MsgTx, id []byte) {
		swap, id = newSwap(coin)
		redeem = tKeptTx(&wire.OutPoint{Hash: swap.TxHash(), Index: 1},
			dexbtc.RedeemP2WSHContract(contract, encode.RandomBytes(71), encode.RandomBytes(33), secret), 1e6, script)
		redeem.LockTime = refund.LockTime
		return swap, redeem, id
	}
	other, redeem, otherID := redeemed(2, payTo(t, r.addr))
	theirs, theirRedeem, theirsID := redeemed(3, []byte{txscript.OP_TRUE})
	// Two that pay to us, too: one beside an input with as many items as a refund's, and one without a witness, as on BCH.
	beside, besideRedeem, besideID := redeemed(4, payTo(t, r.addr))
	besideRedeem.TxIn = append([]*wire.TxIn{wire.NewTxIn(&wire.OutPoint{Index: 1}, nil, refund.TxIn[0].Witness)}, besideRedeem.TxIn...)
	noWitness, noWitnessRedeem, noWitnessID := redeemed(5, payTo(t, r.addr))
	noWitnessRedeem.TxIn[0].Witness, noWitnessRedeem.TxIn[0].SignatureScript = nil, encode.RandomBytes(200)
	r.w.Stop()
	r.spent = append(r.spent, pkScript)
	r.mine(swap, refund, other, redeem, theirs, theirRedeem, beside, besideRedeem, noWitness, noWitnessRedeem)
	r.start()
	r.sync()
	w, node = r.driver()
	if _, err := node.unminedOutput(txHash, 1); !errors.Is(err, asset.CoinNotFoundError) {
		t.Errorf("the output of a mined swap: error %v", err)
	}
	if again, err := w.Refund(swapID, contract, 0); err != nil || string(again) != string(id) {
		t.Errorf("once the refund is mined: refund %x, error %v, want %x", again, err, id)
	}
	for _, tt := range []struct {
		name   string
		swapID []byte
		redeem *wire.MsgTx
	}{{"redeemed", otherID, redeem}, {"redeemed beside another input", besideID, besideRedeem}, {"redeemed without a witness", noWitnessID, noWitnessRedeem}} {
		if _, err := w.Refund(tt.swapID, contract, 0); !errors.Is(err, asset.CoinNotFoundError) || r.height(tt.redeem) < 0 {
			t.Errorf("%s: error %v, redemption at %d", tt.name, err, r.height(tt.redeem))
		}
	}
	if _, err := w.Refund(theirsID, contract, 0); !errors.Is(err, asset.CoinNotFoundError) {
		t.Errorf("redeemed to them alone: error %v", err)
	}
}
