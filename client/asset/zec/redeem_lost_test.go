package zec

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex/encode"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	dexzec "decred.org/dcrdex/dex/networks/zec"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/wire"
	"github.com/decred/dcrd/dcrjson/v4"
)

// TestConfirmLostRedeemSpent checks that a redeem the wallet does not know is
// reported as confirmed only if the contract is known to be redeemed.
func TestConfirmLostRedeemSpent(t *testing.T) {
	w, cl, shutdown := tNewWallet()
	shutdown() // the block watcher reads the responses queued below
	w.ctx = tCtx

	secret, _, _, contract, addr, _, lockTime := makeSwapContract(-time.Hour)
	newTx := func(sigScript []byte) *dexzec.Tx {
		return dexzec.NewTxFromMsgTx(&wire.MsgTx{
			Version: 5,
			TxIn:    []*wire.TxIn{wire.NewTxIn(wire.NewOutPoint(tTxHash, 1), sigScript, nil)},
			TxOut:   []*wire.TxOut{wire.NewTxOut(1e8, encode.RandomBytes(25))},
		}, dexzec.MaxExpiryHeight)
	}
	sig, pubkey := encode.RandomBytes(73), encode.RandomBytes(33)
	refundScript, _ := dexbtc.RefundP2SHContract(contract, sig, pubkey)
	redeemScript, _ := dexbtc.RedeemP2SHContract(contract, sig, pubkey, secret)
	refund, redeem, other := newTx(refundScript), newTx(redeemScript), dummyTx()
	refund.LockTime = uint32(lockTime.Unix())
	for i := 0; i < 2; i++ {
		_, block := cl.addRawTx(cl.getBestBlockHeight()+1, dummyTx())
		block.Header.Timestamp = time.Now() // after the lock time
	}

	redemption := &asset.Redemption{
		Spends: &asset.AuditInfo{
			Coin:       btc.NewOutput(tTxHash, 1, 1e8),
			Contract:   contract,
			Recipient:  addr.String(),
			Expiration: lockTime,
		},
		Secret: secret,
	}
	notFound := dcrjson.NewRPCError(dcrjson.RPCErrorCode(btcjson.ErrRPCNoTxInfo), "no such mempool transaction")
	var txOutInBlocks, contractTx any = nil, notFound
	confirm := func(getBlock any) (*asset.ConfirmRedemptionStatus, error) {
		cl.responses = make(map[string][]any)
		cl.queueResponse("gettransaction", tErr)
		cl.queueResponse("gettxout", nil)
		cl.queueResponse("gettxout", func(args []json.RawMessage) (json.RawMessage, error) {
			if got := fmt.Sprintf("%s", args); got != fmt.Sprintf("[%q 1 false]", tTxHash) { // without the mempool
				t.Errorf("wrong output asked for: %s", got)
			}
			if err, is := txOutInBlocks.(error); is {
				return nil, err
			}
			return json.Marshal(txOutInBlocks)
		})
		cl.queueResponse("getrawtransaction", contractTx)
		cl.queueResponse("getblock", blockHex(t, other)) // the last block
		cl.queueResponse("getblock", getBlock)
		return w.ConfirmRedemption(btc.ToCoinID(tTxHash, 1), redemption, 0)
	}

	if st, err := confirm(blockHex(t, refund)); !errors.Is(err, asset.ErrSwapRefunded) {
		t.Errorf("refunded: error %v, status %+v", err, st)
	}
	if st, err := confirm(blockHex(t, redeem)); err != nil || st.Confs != st.Req {
		t.Errorf("redeemed: error %v, status %+v", err, st)
	}
	if st, err := confirm(tErr); !errors.Is(err, tErr) {
		t.Errorf("block not read: error %v, status %+v", err, st)
	}
	if st, err := confirm(blockHex(t, other)); err != nil || st.Confs != st.Req {
		t.Errorf("redeemed before the lock time: error %v, status %+v", err, st)
	}
	contractTx = struct{}{} // no confirmations
	if st, err := confirm(blockHex(t, other)); err == nil {
		t.Errorf("contract back in the mempool: status %+v", st)
	}
	txOutInBlocks, contractTx = &btcjson.GetTxOutResult{Confirmations: 6}, notFound
	if st, err := confirm(blockHex(t, other)); err == nil {
		t.Errorf("spent in the mempool: status %+v", st)
	}
	txOutInBlocks = tErr
	if st, err := confirm(blockHex(t, other)); !errors.Is(err, tErr) {
		t.Errorf("no answer without the mempool: error %v, status %+v", err, st)
	}
}
