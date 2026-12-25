//go:build !spvlive && !harness

package btc

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc/electrum"
	"decred.org/dcrdex/dex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// tElectrumTxSource serves one transaction for any txid, as the server, and
// knows no wallet transactions, unless that one is unmined.
type tElectrumTxSource struct {
	electrumWalletClient
	electrumNetworkClient
	tx      *wire.MsgTx
	unmined bool
	unspent []*electrum.GetAddressUnspentResult
}

func (s *tElectrumTxSource) GetWalletTxConfs(context.Context, string) (int, error) {
	if s.unmined {
		return 0, nil
	}
	return 0, errors.New("not a wallet transaction")
}

func (s *tElectrumTxSource) GetRawTransaction(context.Context, string) ([]byte, error) {
	return serializeMsgTx(s.tx)
}

func (s *tElectrumTxSource) GetAddressUnspent(context.Context, string) ([]*electrum.GetAddressUnspentResult, error) {
	return s.unspent, nil
}

func (s *tElectrumTxSource) GetTransaction(context.Context, string) (*electrum.GetTransactionResult, error) {
	b, err := serializeMsgTx(s.tx)
	return &electrum.GetTransactionResult{Hex: hex.EncodeToString(b), Confirmations: 1}, err
}

// TestElectrumTxOutHash checks that an output's value is taken only from the
// transaction that was asked for.
func TestElectrumTxOutHash(t *testing.T) {
	pkScript, err := txscript.NewScriptBuilder().AddOp(txscript.OP_0).AddData(randBytes(32)).Script()
	if err != nil {
		t.Fatal(err)
	}
	in := dummyInput()
	in.Witness = wire.TxWitness{randBytes(72), randBytes(33)}
	tx := makeRawTx([]dex.Bytes{pkScript}, []*wire.TxIn{in})
	tx.TxOut[0].Value = 1000
	txHash := tx.TxHash()

	src := &tElectrumTxSource{tx: tx, unspent: []*electrum.GetAddressUnspentResult{{TxHash: txHash.String()}}}
	ew := newElectrumWallet(src, &electrumWalletConfig{params: &chaincfg.MainNetParams, log: tLogger, segwit: true})
	ew.ctx = tCtx
	ew.resetChain(src)

	out, _, err := ew.getTxOutput(tCtx, &txHash, 0)
	if err != nil || out == nil || out.Value != 1000 {
		t.Fatalf("the transaction asked for: output %v, error %v", out, err)
	}
	src.tx = tx.Copy()
	src.tx.TxOut[0].Value = 1e8
	if out, _, err = ew.getTxOutput(tCtx, &txHash, 0); err == nil {
		t.Fatalf("value %d taken from another transaction", out.Value)
	}
}

// TestElectrumConfirmRedemption checks the confirmations of a redeem the
// Electrum wallet knows. The wallet has no RedemptionFinder.
func TestElectrumConfirmRedemption(t *testing.T) {
	w, err := NewWallet(&asset.WalletConfig{
		Type:     walletTypeElectrum,
		DataDir:  t.TempDir(),
		Settings: map[string]string{"rpcuser": "u", "rpcpassword": "p", "rpcport": "1"},
		Emit:     asset.NewWalletEmitter(make(chan asset.WalletNotification, 1), BipID, tLogger),
	}, tLogger, dex.Mainnet)
	if err != nil {
		t.Fatal(err)
	}
	wallet := w.(*ExchangeWalletElectrum)
	src := &tElectrumTxSource{tx: dummyTx()}
	wallet.ctx, wallet.ew.ctx, wallet.ew.wallet = tCtx, tCtx, src
	wallet.ew.resetChain(src)

	for _, tt := range []struct {
		name     string
		unmined  bool
		lockTime time.Duration // from now
		confs    uint64
	}{
		{"mined, lock time ahead", false, time.Hour, 1},
		{"mined, lock time passed", false, -time.Hour, 1},
		{"unmined, lock time ahead", true, time.Hour, 0},
		{"unmined, lock time passed", true, -time.Hour, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src.unmined = tt.unmined
			_, _, _, contract, addr, _, lockTime := makeSwapContract(true, tt.lockTime)
			st, err := wallet.ConfirmRedemption(ToCoinID(tTxHash, 0), &asset.Redemption{Spends: &asset.AuditInfo{
				Coin:       NewOutput(tTxHash, 1, 5e8),
				Contract:   contract,
				Recipient:  addr.String(),
				Expiration: lockTime,
			}}, 0)
			if err != nil || st.Confs != tt.confs {
				t.Fatalf("error %v, status %+v", err, st)
			}
		})
	}
}
