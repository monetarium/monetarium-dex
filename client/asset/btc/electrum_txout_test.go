//go:build !spvlive && !harness

package btc

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"

	"decred.org/dcrdex/client/asset/btc/electrum"
	"decred.org/dcrdex/dex"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// tElectrumTxSource serves one transaction for any txid, as the server, and
// knows no wallet transactions.
type tElectrumTxSource struct {
	electrumWalletClient
	electrumNetworkClient
	tx      *wire.MsgTx
	unspent []*electrum.GetAddressUnspentResult
}

func (s *tElectrumTxSource) GetWalletTxConfs(context.Context, string) (int, error) {
	return 0, errors.New("not a wallet transaction")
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
