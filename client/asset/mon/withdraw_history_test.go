//go:build !harness && !vspd

package mon

import (
	"encoding/hex"
	"testing"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex"
	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/wire"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestWithdrawHistoryFee checks that Withdraw records the fee its transaction
// pays and the amount it sends: with a change output, without one, and with dust
// left over, which the send adds to the amount, so it can send more than asked.
func TestWithdrawHistoryFee(t *testing.T) {
	wallet, node, shutdown := tNewWallet()
	defer shutdown()
	db := btc.NewBadgerTxDB(t.TempDir(), tLogger)
	cm := dex.NewConnectionMaster(db)
	if err := cm.ConnectOnce(tCtx); err != nil {
		t.Fatalf("tx history db: %v", err)
	}
	defer cm.Disconnect()
	wallet.txHistoryDB.Store(db)
	node.changeAddr = tPKHAddr
	node.signFunc = func(msgTx *wire.MsgTx) (*wire.MsgTx, bool, error) {
		return signFunc(msgTx, dexmon.P2PKHSigScriptSize)
	}
	addr := tPKHAddr.String()
	const balance uint64 = 1e8

	for _, tt := range []struct {
		name   string
		val    uint64
		change bool
	}{
		{"half, with change", balance / 2, true},
		{"whole balance", balance, false},
		{"dust left over", balance - 100, false},
		{"dust left over, more than the fee", balance - 20000, false}, // dust below 3*(37+165)*37 = 22422
	} {
		node.unspent = []walletjson.ListUnspentResult{{
			TxID:          tTxID,
			Address:       addr,
			Account:       tAcctName,
			Amount:        toCoinStr(float64(balance) / 1e8),
			Confirmations: 5,
			ScriptPubKey:  hex.EncodeToString(tP2PKHScript),
			Spendable:     true,
		}}
		coin, err := wallet.Withdraw(addr, tt.val, 37)
		if err != nil {
			t.Fatalf("%s: withdraw error: %v", tt.name, err)
		}
		tx := node.sentRawTx
		if got := len(tx.TxOut) == 2; got != tt.change {
			t.Fatalf("%s: change output %v, expected %v", tt.name, got, tt.change)
		}
		var out uint64
		for _, txOut := range tx.TxOut {
			out += uint64(txOut.Value)
		}
		wallet.pendingTxsMtx.RLock()
		wt := wallet.pendingTxs[tx.TxHash()]
		wallet.pendingTxsMtx.RUnlock()
		if wt == nil {
			t.Fatalf("%s: no history record", tt.name)
		}
		if paid, sent := balance-out, uint64(tx.TxOut[0].Value); wt.Fees != paid || wt.Amount != sent || coin.Value() != sent {
			t.Errorf("%s: recorded fee %d and amount %d, the transaction pays %d and sends %d",
				tt.name, wt.Fees, wt.Amount, paid, sent)
		}
	}
}
