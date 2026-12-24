package zec

import (
	"errors"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex/encode"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	dexzec "decred.org/dcrdex/dex/networks/zec"
	"github.com/btcsuite/btcd/wire"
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
			TxIn:    []*wire.TxIn{wire.NewTxIn(wire.NewOutPoint(tTxHash, 0), sigScript, nil)},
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
			Coin:       btc.NewOutput(tTxHash, 0, 1e8),
			Contract:   contract,
			Recipient:  addr.String(),
			Expiration: lockTime,
		},
		Secret: secret,
	}
	confirm := func(getBlock any) (*asset.ConfirmRedemptionStatus, error) {
		cl.responses["getblock"] = nil
		cl.queueResponse("gettransaction", tErr)
		cl.queueResponse("gettxout", nil)
		cl.queueResponse("getblock", getBlock)
		cl.queueResponse("getblock", blockHex(t, other)) // the last block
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
	// The spender may be a refund in the mempool.
	if st, err := confirm(blockHex(t, other)); err == nil || errors.Is(err, asset.ErrSwapRefunded) {
		t.Errorf("spender not found: error %v, status %+v", err, st)
	}
}
