//go:build !spvlive && !harness

package btc

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
)

// checkBeforeSend checks that Swap hands over its signed transaction, and all
// that it returns, before it sends it, that it sends nothing if that fails, and
// that SendTransaction sends the same transaction again.
func checkBeforeSend(t *testing.T, wallet *baseWallet, node *testData, segwit bool) {
	t.Helper()
	addr := tP2PKHAddr
	if segwit {
		addr = tP2WPKHAddr
	}
	node.newAddress, node.changeAddr = addr, addr
	node.signFunc = func(tx *wire.MsgTx) { signFunc(tx, 0, segwit) }
	privBytes, _ := hex.DecodeString("b07209eec1a8fb6cfe5cb6ace36567406971a75c330db7101fb21bc679bc5330")
	privKey, _ := btcec.PrivKeyFromBytes(privBytes)
	node.privKeyForAddr, _ = btcutil.NewWIF(privKey, &chaincfg.MainNetParams, true)

	pts := []OutPoint{NewOutPoint(tTxHash, 0), NewOutPoint(tTxHash, 1)}
	var inputs asset.Coins
	for _, pt := range pts {
		inputs = append(inputs, NewOutput(&pt.TxHash, pt.Vout, toSatoshi(3)))
	}
	lock := func() {
		for _, pt := range pts {
			wallet.cm.LockUTXOs([]*UTxO{{TxHash: &pt.TxHash, Vout: pt.Vout, Amount: toSatoshi(3)}})
		}
	}
	locked := func() (n int) {
		for _, pt := range pts {
			if wallet.cm.LockedOutput(pt) != nil {
				n++
			}
		}
		return
	}
	var rawTx []byte
	var receipts []asset.Receipt
	var change asset.Coin
	var fees uint64
	var refuse error
	contract := &asset.Contract{Address: addr, Value: toSatoshi(2), SecretHash: randBytes(32), LockTime: uint64(time.Now().Unix())}
	swaps := &asset.Swaps{
		Inputs:     inputs,
		Contracts:  []*asset.Contract{contract, contract},
		LockChange: true,
		FeeRate:    tBTC.MaxFeeRate,
		BeforeSend: func(b []byte, r []asset.Receipt, c asset.Coin, f uint64) error {
			if node.sentRawTx != nil {
				t.Error("sent before it was handed over")
			}
			rawTx, receipts, change, fees = b, r, c, f
			return refuse
		},
	}

	lock()
	refuse = errors.New("not stored")
	if _, _, _, err := wallet.Swap(swaps); !errors.Is(err, refuse) || node.sentRawTx != nil {
		t.Fatalf("refused swap: sent %t, error %v", node.sentRawTx != nil, err)
	}
	if locked() != len(pts) {
		t.Error("the inputs of a refused swap are free")
	}

	refuse, node.sendErr = nil, tErr
	if _, _, _, err := wallet.Swap(swaps); err == nil || !strings.Contains(err.Error(), "raw tx") {
		t.Fatalf("a swap that is not sent: %v", err)
	}
	node.sendErr, node.sentRawTx = nil, nil
	rs, c, f, err := wallet.Swap(swaps)
	if err != nil {
		t.Fatal(err)
	}
	sent, err := wallet.serializeTx(node.sentRawTx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sent, rawTx) || f != fees || !bytes.Equal(c.ID(), change.ID()) || c.Value() != change.Value() || len(rs) != 2 || len(receipts) != 2 {
		t.Fatal("not what Swap has sent and returned")
	}
	for i, r := range rs {
		if !bytes.Equal(r.Contract(), receipts[i].Contract()) || !bytes.Equal(r.Coin().ID(), receipts[i].Coin().ID()) {
			t.Errorf("receipt %d is another", i)
		}
	}

	txHash := wallet.hashTx(node.sentRawTx)
	tx := rawTx

	// Without change it is nil, not an interface that holds nil.
	last := *contract
	last.Value += c.Value() - 100
	swaps.Contracts, swaps.LockChange, node.sentRawTx = []*asset.Contract{contract, &last}, false, nil
	if _, c, _, err := wallet.Swap(swaps); err != nil || c != nil || change != nil || node.sentRawTx == nil {
		t.Fatalf("change %v and %v, error %v", change, c, err)
	}
	swaps.Contracts = []*asset.Contract{contract, contract}
	rawTx = tx

	// A failed send, which the wallet does not know, then one that it knows.
	lock()
	node.sendErr = tErr
	node.getTransactionErr = WalletTransactionNotFound
	if _, err := wallet.SendTransaction(rawTx); err == nil || locked() != len(pts) {
		t.Fatalf("a failed send: error %v, %d inputs locked", err, locked())
	}
	node.getTransactionErr = nil
	node.getTransactionMap = map[string]*GetTransactionResult{txHash.String(): {TxID: txHash.String(), Bytes: rawTx}}
	node.unlockedCoins = 0
	coinID, err := wallet.SendTransaction(rawTx)
	if node.unlockedCoins != len(pts) {
		t.Errorf("the node has unlocked %d inputs", node.unlockedCoins)
	}
	if err != nil || !bytes.Equal(coinID, ToCoinID(txHash, 0)) || locked() != 0 {
		t.Fatalf("a transaction that the wallet has: coin %x, error %v, %d inputs locked", coinID, err, locked())
	}
	lock()
	node.sendErr, node.getTransactionMap, node.sentRawTx = nil, nil, nil
	if _, err := wallet.SendTransaction(rawTx); err != nil || locked() != 0 || node.sentRawTx == nil || *wallet.hashTx(node.sentRawTx) != *txHash {
		t.Fatalf("sent again: error %v, %d inputs locked", err, locked())
	}
}

func TestBeforeSend(t *testing.T) {
	runRubric(t, func(t *testing.T, segwit bool, walletType string) {
		wallet, node, shutdown := tNewWallet(segwit, walletType)
		defer shutdown()
		checkBeforeSend(t, wallet.baseWallet, node, segwit)
	})
}

// TestBeforeSendEveryWalletType is TestBeforeSend for a wallet of each type as
// NewWallet makes it, on a test node.
func TestBeforeSendEveryWalletType(t *testing.T) {
	const custom = "custom"
	customWalletConstructors[custom] = func(map[string]string, *chaincfg.Params) (CustomWallet, error) {
		return &tNoNodeWallet{}, nil
	}
	defer delete(customWalletConstructors, custom)
	for _, walletType := range []string{walletTypeRPC, walletTypeSPV, walletTypeElectrum, custom} {
		t.Run(walletType, func(t *testing.T) {
			w, err := NewWallet(&asset.WalletConfig{
				Type:     walletType,
				DataDir:  t.TempDir(),
				Settings: map[string]string{"rpcuser": "u", "rpcpassword": "p", "rpcport": "1"},
				Emit:     asset.NewWalletEmitter(make(chan asset.WalletNotification, 10), BipID, tLogger),
			}, tLogger, dex.Mainnet)
			if err != nil {
				t.Fatal(err)
			}
			if _, is := w.(asset.Broadcaster); !is {
				t.Fatal("cannot send a transaction again")
			}
			var btc *baseWallet
			switch w := w.(type) {
			case *ExchangeWalletAccelerator:
				btc = w.baseWallet
			case *ExchangeWalletSPV:
				btc = w.baseWallet
			case *ExchangeWalletElectrum:
				btc = w.baseWallet
			case *ExchangeWalletCustom:
				btc = w.baseWallet
			}
			stand, node, shutdown := tNewWallet(true, walletTypeRPC)
			defer shutdown()
			btc.node, btc.cm = stand.node, stand.cm
			checkBeforeSend(t, btc, node, true)
		})
	}
}
