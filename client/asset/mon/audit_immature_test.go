//go:build !harness && !vspd

package mon

import (
	"encoding/hex"
	"testing"
	"time"

	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	chainjson "github.com/monetarium/monetarium-node/rpc/jsonrpc/types"
	"github.com/monetarium/monetarium-node/txscript"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
)

// TestAuditImmature checks that the audit marks a contract whose output the
// network does not let be spent at once: one of a transaction with an expiry, or
// of a coinbase. Without the transaction's data the wallet cannot tell, and marks
// it too. A coinbase is told by its input's outpoint alone: the transaction ID does
// not cover the input's script.
func TestAuditImmature(t *testing.T) {
	contract, err := dexmon.MakeContract(tPKHAddr.String(), tPKHAddr.String(), make([]byte, 32),
		time.Now().Add(12*time.Hour).Unix(), tChainParams)
	if err != nil {
		t.Fatal(err)
	}
	p2sh, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
	_, pkScript := p2sh.PaymentScript()

	coin := wire.OutPoint{Hash: chainhash.Hash{1}, Index: 2}
	null := wire.OutPoint{Index: wire.MaxPrevOutIndex}
	for _, tt := range []struct {
		name     string
		prevOut  wire.OutPoint
		version  uint16
		expiry   uint32
		noData   bool
		immature bool
		script   []byte // {1, 2} if nil
		output   []byte // a second one's script, none if nil
	}{
		{name: "swap", prevOut: coin, version: 1},
		{name: "expiry", prevOut: coin, version: 1, expiry: 1, immature: true},
		{name: "coinbase", prevOut: null, version: wire.TxVersionTreasury, immature: true},
		{name: "old coinbase", prevOut: null, version: 1, immature: true},
		{name: "coinbase, emission script", prevOut: null, version: wire.TxVersionTreasury, immature: true,
			script: []byte{0x01, 'S', 'K', 'A'}},
		{name: "coinbase, miner fee output", prevOut: null, version: wire.TxVersionTreasury, immature: true,
			script: []byte{}, output: []byte{txscript.OP_RETURN, txscript.OP_DATA_6, 'M', 'F', 1, 0, 0, 0}},
		{name: "no data", prevOut: coin, version: 1, noData: true, immature: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wallet, node, shutdown := tNewWallet()
			defer shutdown()
			tx := wire.NewMsgTx()
			tx.Version, tx.Expiry = tt.version, tt.expiry
			script := tt.script
			if script == nil {
				script = []byte{1, 2}
			}
			tx.AddTxIn(wire.NewTxIn(&tt.prevOut, 0, script))
			tx.AddTxOut(wire.NewTxOut(5*int64(tLotSize), pkScript))
			if tt.output != nil {
				tx.AddTxOut(wire.NewTxOut(0, tt.output))
			}
			txHash := tx.TxHash()
			txData, err := tx.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			if tt.noData {
				txData = nil
				node.txOutRes[newOutPoint(&txHash, 0)] = &chainjson.GetTxOutResult{
					Confirmations: 1, Value: 5,
					ScriptPubKey: chainjson.ScriptPubKeyResult{Hex: hex.EncodeToString(pkScript)},
				}
			}
			audit, err := wallet.AuditContract(toCoinID(&txHash, 0), contract, txData, false)
			if err != nil {
				t.Fatalf("audit error: %v", err)
			}
			if audit.MaybeImmature != tt.immature {
				t.Fatalf("immature %t, want %t", audit.MaybeImmature, tt.immature)
			}
		})
	}
}
