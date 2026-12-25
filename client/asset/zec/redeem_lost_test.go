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
	var walletTx, txOutInBlocks, contractTx any = tErr, nil, notFound
	confirm := func(getBlock any) (*asset.ConfirmRedemptionStatus, error) {
		cl.responses = make(map[string][]any)
		w.rf.ForgetContract(redemption.Spends.Coin.ID()) // each case has other transactions in the same blocks
		cl.queueResponse("gettransaction", walletTx)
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

	// The wallet still has the redeem.
	txOutInBlocks = nil
	for _, confs := range []int64{0, -1, -57} {
		walletTx = map[string]int64{"confirmations": confs}
		if st, err := confirm(blockHex(t, refund)); !errors.Is(err, asset.ErrSwapRefunded) {
			t.Errorf("%d confirmations, refunded: error %v, status %+v", confs, err, st)
		}
		if st, err := confirm(blockHex(t, redeem)); err != nil || st.Confs != st.Req {
			t.Errorf("%d confirmations, redeemed by another: error %v, status %+v", confs, err, st)
		}
		if st, err := confirm(tErr); err != nil || st.Confs != 0 {
			t.Errorf("%d confirmations, block not read: error %v, status %+v", confs, err, st)
		}
		cl.queueResponse("gettransaction", walletTx)
		cl.queueResponse("gettxout", nil)
		if st, err := w.ConfirmRedemption(btc.ToCoinID(tTxHash, 1), redemption, 0); err != nil || st.Confs != 0 || len(cl.responses["gettxout"]) != 1 {
			t.Errorf("%d confirmations, no new block: error %v, status %+v", confs, err, st)
		}
		txOutInBlocks = &btcjson.GetTxOutResult{Confirmations: 6}
		if st, err := confirm(blockHex(t, redeem)); err != nil || st.Confs != 0 {
			t.Errorf("%d confirmations, spent in the mempool: error %v, status %+v", confs, err, st)
		}
		txOutInBlocks = nil
		cl.responses = make(map[string][]any)
		w.rf.ForgetContract(redemption.Spends.Coin.ID())
		cl.queueResponse("gettransaction", walletTx)
		cl.queueResponse("gettxout", &btcjson.GetTxOutResult{Confirmations: 6})
		if st, err := w.ConfirmRedemption(btc.ToCoinID(tTxHash, 1), redemption, 0); err != nil || st.Confs != 0 || len(cl.responses["gettxout"]) != 0 {
			t.Errorf("%d confirmations, unspent: error %v, status %+v", confs, err, st)
		}
		redemption.Spends.Expiration = time.Now().Add(time.Hour)
		if st, err := confirm(blockHex(t, refund)); err != nil || st.Confs != 0 || len(cl.responses["gettxout"]) != 2 {
			t.Errorf("%d confirmations, lock time ahead: error %v, status %+v", confs, err, st)
		}
		redemption.Spends.Expiration = lockTime
	}
	walletTx = map[string]int64{"confirmations": 1}
	if st, err := confirm(blockHex(t, refund)); err != nil || st.Confs != 1 {
		t.Errorf("mined: error %v, status %+v", err, st)
	}
}
