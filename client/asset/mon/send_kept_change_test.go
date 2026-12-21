//go:build !harness && !vspd

package mon

import (
	"encoding/hex"
	"errors"
	"testing"

	"decred.org/dcrdex/client/asset"
	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestSendReservesLargerOutput checks that a send to an output larger than the
// change output counts only the change the tx makes toward the bond reserves.
func TestSendReservesLargerOutput(t *testing.T) {
	const feeRate, val = 37, uint64(1e7)
	pubKey, _ := hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	p2pk, err := stdaddr.NewAddressPubKeyEcdsaSecp256k1V0Raw(pubKey, tChainParams)
	if err != nil {
		t.Fatal(err)
	}
	// A send of 0.1 VAR from a 0.6 VAR coin to a pubkey address: the overhead,
	// one input at its largest signature, the 47-byte P2PK output and the
	// change output.
	change := uint64(6e7 - val - feeRate*(dexmon.MsgTxOverhead+dexmon.P2PKHInputSize+47+dexmon.P2PKHOutputSize))
	for _, reserves := range []uint64{change + 1, change} {
		wallet, node, shutdown := tNewWallet()
		node.changeAddr = tPKHAddr
		node.signFunc = func(msgTx *wire.MsgTx) (*wire.MsgTx, bool, error) {
			return signFunc(msgTx, dexmon.P2PKHSigScriptSize)
		}
		wallet.bondReserves.Store(reserves)
		node.unspent = []walletjson.ListUnspentResult{{
			TxID:          chainhash.Hash{1}.String(),
			Address:       tPKHAddr.String(),
			Account:       tAcctName,
			Amount:        toCoinStr(0.6),
			Confirmations: 5,
			ScriptPubKey:  hex.EncodeToString(tP2PKHScript),
			Spendable:     true,
		}}
		_, _, estErr := wallet.EstimateSendTxFee(p2pk.String(), val, feeRate, false, false)
		_, sendErr := wallet.Send(p2pk.String(), val, feeRate)
		shutdown()
		refused := reserves > change
		if refused != errors.Is(estErr, asset.ErrInsufficientBalance) || refused != errors.Is(sendErr, asset.ErrInsufficientBalance) || !refused && (estErr != nil || sendErr != nil) {
			t.Fatalf("reserves %d: estimate error %v, send error %v", reserves, estErr, sendErr)
		}
		if !refused {
			if got := uint64(node.sentRawTx.TxOut[1].Value); got != change {
				t.Fatalf("reserves %d: change %d, want %d", reserves, got, change)
			}
		}
	}
}
