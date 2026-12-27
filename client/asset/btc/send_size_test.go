//go:build !spvlive && !harness

package btc

import (
	"fmt"
	"testing"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	dexltc "decred.org/dcrdex/dex/networks/ltc"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// TestSendSizeByRecipient checks that a send is priced by the output it pays,
// for every type of address: all that is available goes through with bond
// reserves held and leaves them whole, one satoshi more is refused, and the fee
// shown is the fee paid.
func TestSendSizeByRecipient(t *testing.T) {
	runRubric(t, testSendSizeByRecipient)
}

func testSendSizeByRecipient(t *testing.T, segwit bool, walletType string) {
	const feeRate, balance, bond = 20, uint64(100_000_000), uint64(30_000_000)
	inputSize, changeSize := uint64(dexbtc.RedeemP2PKHInputSize), uint64(dexbtc.P2PKHOutputSize)
	if segwit {
		inputSize, changeSize = dexbtc.RedeemP2WPKHInputTotalSize, dexbtc.P2WPKHOutputSize
	}
	_, pubKey := btcec.PrivKeyFromBytes(randBytes(32))
	for _, coin := range []struct {
		name    string
		params  *chaincfg.Params
		txExtra uint64 // bytes the clone's tx format adds
	}{
		{"BTC", &chaincfg.MainNetParams, 0},
		{"LTC", dexltc.MainNetParams, 0},
		{"larger tx format", &chaincfg.MainNetParams, 19},
	} {
		hash20, hash32 := randBytes(20), randBytes(32)
		p2wpkh, _ := btcutil.NewAddressWitnessPubKeyHash(hash20, coin.params)
		p2sh, _ := btcutil.NewAddressScriptHashFromHash(hash20, coin.params)
		p2pkh, _ := btcutil.NewAddressPubKeyHash(hash20, coin.params)
		p2wsh, _ := btcutil.NewAddressWitnessScriptHash(hash32, coin.params)
		p2tr, _ := btcutil.NewAddressTaproot(hash32, coin.params)
		p2pk, _ := btcutil.NewAddressPubKey(pubKey.SerializeCompressed(), coin.params)
		p2pkLong, _ := btcutil.NewAddressPubKey(pubKey.SerializeUncompressed(), coin.params)
		for _, to := range []struct {
			name string
			addr btcutil.Address
			size uint64
		}{
			{"P2WPKH", p2wpkh, dexbtc.P2WPKHOutputSize},
			{"P2SH", p2sh, dexbtc.P2SHOutputSize},
			{"P2PKH", p2pkh, dexbtc.P2PKHOutputSize},
			{"P2WSH", p2wsh, dexbtc.P2WSHOutputSize},
			{"P2TR", p2tr, dexbtc.P2WSHOutputSize}, // the same size
			{"P2PK", p2pk, dexbtc.TxOutOverhead + 1 + 33 + 1},
			{"uncompressed P2PK", p2pkLong, dexbtc.TxOutOverhead + 1 + 65 + 1},
		} {
			fee := (dexbtc.MinimumTxOverhead + coin.txExtra + to.size + changeSize + inputSize) * feeRate
			for _, tt := range []struct {
				name     string
				reserves uint64
				val      uint64
				subtract bool
				change   uint64
				fee      uint64 // 0: refused
			}{
				{"max with reserves", bond, balance - bond, true, bond, fee},
				{"one more than max with reserves", bond, balance - bond + 1, true, 0, 0},
				{"max without reserves", 0, balance, true, 0, fee},
				{"withdraw with change", 0, balance / 2, true, balance / 2, fee},
				{"withdraw leaving dust", 0, balance - 100, true, 0, fee + 100},
				{"max send with reserves", bond, balance - bond - fee, false, bond, fee},
				{"send with change", 0, balance / 2, false, balance/2 - fee, fee},
				{"send without change", 0, balance - fee, false, 0, fee},
				{"one more than a send without change", 0, balance - fee + 1, false, 0, 0},
			} {
				name := fmt.Sprintf("%s, %s to %s", coin.name, tt.name, to.name)
				w := newTReservesWallet(t, segwit, walletType, tt.reserves)
				w.chainParams = coin.params
				w.calcTxSize = func(tx *wire.MsgTx) uint64 { return dexbtc.MsgTxVBytes(tx) + coin.txExtra }
				w.setOutputs(balance)

				send := w.Send
				if tt.subtract {
					send = w.Withdraw
				}
				est, _, estErr := w.EstimateSendTxFee(to.addr.String(), tt.val, feeRate, tt.subtract, false)
				sent, err := send(to.addr.String(), tt.val, feeRate)
				if tt.fee == 0 {
					if estErr == nil || err == nil || w.node.sentRawTx != nil {
						t.Fatalf("%s: estimate error %v, send error %v, broadcast %v", name, estErr, err, w.node.sentRawTx != nil)
					}
					continue
				}
				if estErr != nil || err != nil {
					t.Fatalf("%s: estimate error %v, send error %v", name, estErr, err)
				}
				var change uint64
				for _, out := range w.node.sentRawTx.TxOut[1:] {
					change += uint64(out.Value)
				}
				paid := balance - sent.Value() - change
				if est != paid || paid != tt.fee {
					t.Fatalf("%s: fee shown %d, paid %d, want %d", name, est, paid, tt.fee)
				}
				if change != tt.change {
					t.Fatalf("%s: change %d, want %d", name, change, tt.change)
				}
			}
		}
	}
}

// tNoNodeWallet is a custom wallet without a node.
type tNoNodeWallet struct{ CustomWallet }

// TestSendSizeEveryWalletType checks the size a send is priced at, with the
// change needed whole for the reserves, on a wallet of each type as NewWallet
// makes it.
func TestSendSizeEveryWalletType(t *testing.T) {
	const custom = "custom"
	customWalletConstructors[custom] = func(map[string]string, *chaincfg.Params) (CustomWallet, error) {
		return &tNoNodeWallet{}, nil
	}
	defer delete(customWalletConstructors, custom)

	const feeRate, balance, val = 20, uint64(100_000_000), uint64(70_000_000)
	ownScript, _ := txscript.PayToAddrScript(btcAddr(true))
	p2tr, _ := btcutil.NewAddressTaproot(randBytes(32), &chaincfg.MainNetParams)
	p2trScript, _ := txscript.PayToAddrScript(p2tr)
	p2pkh, _ := txscript.PayToAddrScript(btcAddr(false))
	exx := append([]byte{0xe0}, p2pkh...) // Firo's exchange address, one byte over P2PKH

	for _, walletType := range []string{walletTypeRPC, walletTypeSPV, walletTypeElectrum, custom} {
		w, err := NewWallet(&asset.WalletConfig{
			Type:     walletType,
			DataDir:  t.TempDir(),
			Settings: map[string]string{"rpcuser": "u", "rpcpassword": "p", "rpcport": "1"},
			Emit:     asset.NewWalletEmitter(make(chan asset.WalletNotification, 1), BipID, tLogger),
		}, tLogger, dex.Mainnet)
		if err != nil {
			t.Fatalf("%s: %v", walletType, err)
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
		btc.cm.listUnspent = func() ([]*ListUnspentResult, error) {
			return []*ListUnspentResult{{TxID: tTxID, Amount: toBTC(balance), Confirmations: 1,
				ScriptPubKey: ownScript, SafePtr: boolPtr(true), Spendable: true}}, nil
		}
		btc.bondReserves.Store(balance - val)
		for _, pkScript := range [][]byte{p2trScript, exx} {
			size := uint64(dexbtc.MinimumTxOverhead + dexbtc.TxOutOverhead + len(pkScript) + dexbtc.P2WPKHOutputSize)
			_, _, _, baseSize, err := btc.fundSend(pkScript, val, feeRate, true)
			if err != nil || baseSize != size {
				t.Fatalf("%s: size %d, error %v, want %d", walletType, baseSize, err, size)
			}
		}
	}
}
