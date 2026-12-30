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
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
)

// TestDroppedRedeemMined checks a redemption, of one match or of several, that the
// built-in wallet does not have any more, though a peer does: each match is redeemed
// again alone, and when the first redemption is mined all the same, each match is
// confirmed, while its own redemption is refused as a double spend.
func TestDroppedRedeemMined(t *testing.T) {
	const tipHeight = 40
	for _, matches := range []int{1, 2} {
		wallet, node, shutdown := tNewWallet(true, walletTypeSPV)
		shutdown() // no block watcher
		wallet.ctx = tCtx
		privKey, _ := btcec.PrivKeyFromBytes(randBytes(32))
		node.privKeyForAddr, _ = btcutil.NewWIF(privKey, &chaincfg.MainNetParams, true)
		node.newAddress = tP2WPKHAddr

		contractTx, first := dummyTx(), dummyTx()
		contractTx.TxOut, first.TxIn = nil, nil
		redemptions := make([]*asset.Redemption, matches)
		scripts := make([][]byte, matches)
		for i := range redemptions {
			secret, _, pkScript, contract, addr, _, lockTime := makeSwapContract(true, 12*time.Hour)
			contractTx.AddTxOut(wire.NewTxOut(5e8, pkScript))
			scripts[i] = pkScript
			redemptions[i] = &asset.Redemption{Secret: secret,
				Spends: &asset.AuditInfo{Contract: contract, Recipient: addr.String(), Expiration: lockTime}}
		}
		contractHash := contractTx.TxHash()
		for i, r := range redemptions {
			r.Spends.Coin = NewOutput(&contractHash, uint32(i), 5e8)
			first.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&contractHash, uint32(i)), nil,
				dexbtc.RedeemP2WSHContract(r.Spends.Contract, randBytes(73), randBytes(33), r.Secret)))
		}
		mine := func(height int64, tx *wire.MsgTx) {
			hash, block := node.addRawTx(height, tx)
			block.Header.Timestamp = time.Now().Add(time.Duration(height-tipHeight-2) * 10 * time.Minute)
			node.getCFilterScripts[*hash] = scripts
		}
		for h := int64(1); h <= tipHeight; h++ {
			if h == tipHeight-5 {
				mine(h, contractTx)
			} else {
				mine(h, dummyTx())
			}
		}

		firstHash := first.TxHash()
		again := make([][]byte, matches) // what core has on record then
		for i, r := range redemptions {
			node.sentRawTx = nil
			st, err := wallet.ConfirmRedemption(ToCoinID(&firstHash, uint32(i)), r, 0)
			if err != nil || st.Confs != 0 {
				t.Fatalf("%d of %d: status %+v, error %v", i, matches, st, err)
			}
			if tx := node.sentRawTx; tx == nil || len(tx.TxIn) != 1 || tx.TxIn[0].PreviousOutPoint != first.TxIn[i].PreviousOutPoint {
				t.Fatalf("%d of %d: redeemed again with %+v", i, matches, tx)
			}
			again[i] = st.CoinID
		}
		node.sendErr = errors.New("txn-mempool-conflict")
		for i, r := range redemptions {
			if st, err := wallet.ConfirmRedemption(again[i], r, 0); err == nil {
				t.Fatalf("%d of %d: status %+v of a refused redemption", i, matches, st)
			}
		}
		mine(tipHeight+1, first)
		mine(tipHeight+2, dummyTx())
		for i, r := range redemptions {
			st, err := wallet.ConfirmRedemption(again[i], r, 0)
			if err != nil || st.Confs != st.Req || !bytes.Equal(st.CoinID, again[i]) {
				t.Fatalf("%d of %d: status %+v, error %v, with the first redemption mined", i, matches, st, err)
			}
		}
	}
}

// TestSendErrorNoRawTx checks that the error of a send does not have the signed
// transaction, and that the error of a refund does.
func TestSendErrorNoRawTx(t *testing.T) {
	runRubric(t, func(t *testing.T, segwit bool, walletType string) {
		wallet, node, shutdown := tNewWallet(segwit, walletType)
		defer shutdown()
		addr := btcAddr(segwit)
		node.signFunc = func(tx *wire.MsgTx) { signFunc(tx, 0, segwit) }
		baseTx := wire.NewMsgTx(2)
		baseTx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(tTxHash, 0), nil, nil))
		baseTx.AddTxOut(wire.NewTxOut(1e8, []byte{0x51}))
		for _, badHash := range []bool{false, true} {
			node.sendErr = tErr
			if badHash {
				node.sendErr, node.badSendHash = nil, tTxHash
			}
			tx, err := wallet.sendWithReturn(baseTx.Copy(), addr, 5e8, 1e8, 10)
			if err == nil || tx == nil {
				t.Fatalf("no error or no transaction: %v", err)
			}
			raw := hex.EncodeToString(wallet.wireBytes(tx))
			if strings.Contains(err.Error(), raw) {
				t.Errorf("a send's error has the transaction: %v", err)
			}
			if _, err = wallet.broadcastTx(tx); err == nil || !strings.Contains(err.Error(), raw) {
				t.Errorf("a refund's error does not have the transaction: %v", err)
			}
		}
	})
}
