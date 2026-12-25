// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package importall

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	_ "decred.org/dcrdex/client/asset/zcl" // not in importall, still built on the btc driver
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	dexzec "decred.org/dcrdex/dex/networks/zec"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// TestAuditContractTxHash checks, for each wallet built on the btc driver and
// for zec, that the audited value comes from the transaction the coin ID names:
// a contract serialized and hashed as the asset's own wallet does it passes,
// and data for another transaction, here with a larger output, is refused.
func TestAuditContractTxHash(t *testing.T) {
	btcTx := func(tx *wire.MsgTx) ([]byte, chainhash.Hash) {
		var b bytes.Buffer
		if err := tx.Serialize(&b); err != nil {
			t.Fatal(err)
		}
		return b.Bytes(), tx.TxHash()
	}
	zecTx := func(version int32) func(*wire.MsgTx) ([]byte, chainhash.Hash) {
		return func(tx *wire.MsgTx) ([]byte, chainhash.Hash) {
			tx.Version = version
			zt := dexzec.NewTxFromMsgTx(tx, dexzec.MaxExpiryHeight)
			b, err := zt.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			return b, zt.TxHash()
		}
	}
	for _, tt := range []struct {
		symbol, walletType string
		segwit             bool
		encode             func(*wire.MsgTx) ([]byte, chainhash.Hash)
	}{
		{"btc", "bitcoindRPC", true, btcTx},
		{"ltc", "litecoindRPC", true, btcTx},
		{"dgb", "digibytedRPC", true, btcTx},
		{"bch", "bitcoindRPC", false, btcTx},
		{"doge", "dogecoindRPC", false, btcTx},
		{"dash", "dashdRPC", false, btcTx},
		{"firo", "firodRPC", false, btcTx},
		{"zcl", "zclassicdRPC", false, zecTx(dexzec.VersionSapling)},
		{"zec", "zcashdRPC", false, zecTx(dexzec.VersionNU5)},
		{"zec", "zcashdRPC", false, zecTx(dexzec.VersionSapling)},
	} {
		t.Run(tt.symbol, func(t *testing.T) {
			assetID, ok := dex.BipSymbolID(tt.symbol)
			if !ok {
				t.Fatal("no BIP id")
			}
			w, err := asset.OpenWallet(assetID, &asset.WalletConfig{
				Type:     tt.walletType,
				Settings: map[string]string{"rpcuser": "u", "rpcpassword": "p"},
				DataDir:  t.TempDir(),
			}, dex.StdOutLogger("T", dex.LevelOff), dex.Regtest)
			if err != nil {
				t.Fatalf("OpenWallet: %v", err)
			}

			params := &chaincfg.RegressionNetParams
			pkh := encode.RandomBytes(20)
			var addr btcutil.Address
			if tt.segwit {
				addr, err = btcutil.NewAddressWitnessPubKeyHash(pkh, params)
			} else {
				addr, err = btcutil.NewAddressPubKeyHash(pkh, params)
			}
			if err != nil {
				t.Fatal(err)
			}
			contract, err := dexbtc.MakeContract(addr, addr, encode.RandomBytes(32), time.Now().Add(time.Hour).Unix(), tt.segwit, params)
			if err != nil {
				t.Fatal(err)
			}
			var pkScript []byte
			if tt.segwit {
				h := chainhash.HashB(contract)
				pkScript, err = txscript.NewScriptBuilder().AddOp(txscript.OP_0).AddData(h).Script()
			} else {
				pkScript, err = txscript.NewScriptBuilder().AddOp(txscript.OP_HASH160).
					AddData(btcutil.Hash160(contract)).AddOp(txscript.OP_EQUAL).Script()
			}
			if err != nil {
				t.Fatal(err)
			}

			const realVal, claimedVal = 1000, 1e8
			tx := wire.NewMsgTx(wire.TxVersion)
			tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{1}}, encode.RandomBytes(100), nil))
			if tt.segwit {
				tx.TxIn[0].SignatureScript = nil
				tx.TxIn[0].Witness = wire.TxWitness{encode.RandomBytes(72), encode.RandomBytes(33)}
			}
			tx.AddTxOut(wire.NewTxOut(realVal, pkScript))
			txData, txHash := tt.encode(tx)
			coinID := binary.BigEndian.AppendUint32(txHash[:], 0)

			ai, err := w.AuditContract(coinID, contract, txData, false)
			if err != nil {
				t.Fatalf("the contract's own data is refused: %v", err)
			}
			if v := ai.Coin.Value(); v != realVal {
				t.Fatalf("audited value %d, want %d", v, realVal)
			}

			if _, err = w.AuditContract(coinID, contract, []byte{1}, false); !errors.Is(err, asset.ErrInvalidTxData) {
				t.Fatalf("data that is no transaction: error %v", err)
			}
			noOutput := binary.BigEndian.AppendUint32(txHash[:], 1)
			if _, err = w.AuditContract(noOutput, contract, txData, false); !errors.Is(err, asset.ErrInvalidTxData) {
				t.Fatalf("data without the output: error %v", err)
			}

			tx.TxOut[0].Value = claimedVal
			forged, _ := tt.encode(tx)
			if ai, err = w.AuditContract(coinID, contract, forged, false); !errors.Is(err, asset.ErrInvalidTxData) {
				t.Fatalf("the coin holds %d, data for another transaction: audit %v, error %v", realVal, ai, err)
			}
		})
	}
}
