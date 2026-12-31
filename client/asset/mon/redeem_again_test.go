//go:build !harness && !vspd

package mon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	dexmon "decred.org/dcrdex/dex/networks/mon"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/txscript"
	"github.com/monetarium/monetarium-node/txscript/sign"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	walleterrors "github.com/monetarium/monetarium-wallet/errors"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
	"github.com/monetarium/monetarium-wallet/wallet"
)

// tBuiltIn is an RPC wallet that lists its spends of contracts, as a built-in one.
type tBuiltIn struct {
	*rpcWallet
	chain                     *tBlockchain
	pending, mined            []*wire.MsgTx
	listErr, dropErr, sendErr error
	dropErr2                  error // of the second drop
	drops                     int
	confs                     int64 // of the pending ones
	relayErr                  error
	relayed                   *wire.MsgTx
	noBlock                   *chainhash.Hash // it cannot be read
	noHeader                  *chainhash.Hash // its header cannot be read
	limits                    []time.Duration // that the fetches of blocks had
	filterTime                time.Duration
	matched                   []chainhash.Hash // blocks whose filters were read
	atFilter                  func()           // called once, at the next filter
	atBlock                   func()           // called at each fetch of a block
	blockTime                 time.Duration    // that each block takes
	since                     time.Time        // of the last listing
}

func (w *tBuiltIn) contractSpends(_ context.Context, outs []outPoint, since time.Time) (pending, mined []*wire.MsgTx, err error) {
	w.since = since
	of := func(txs []*wire.MsgTx) (spends []*wire.MsgTx) {
		for _, tx := range txs {
			if slices.ContainsFunc(outs, func(out outPoint) bool { return inputOf(tx, out) >= 0 }) {
				spends = append(spends, tx)
			}
		}
		return spends
	}
	return of(w.pending), of(w.mined), w.listErr
}

func (w *tBuiltIn) relay(_ context.Context, tx *wire.MsgTx) error {
	w.relayed = tx
	return w.relayErr
}

func (w *tBuiltIn) SendRawTransaction(ctx context.Context, tx *wire.MsgTx, high bool) (*chainhash.Hash, error) {
	if w.sendErr != nil {
		return nil, w.sendErr
	}
	return w.rpcWallet.SendRawTransaction(ctx, tx, high)
}

// AbandonTransaction drops what spends the transaction, too, as the wallet does.
func (w *tBuiltIn) AbandonTransaction(_ context.Context, h *chainhash.Hash) error {
	if w.drops++; w.drops == 2 && w.dropErr2 != nil {
		return w.dropErr2
	}
	if w.dropErr != nil {
		return w.dropErr
	}
	n := len(w.pending)
	w.pending = slices.DeleteFunc(slices.Clone(w.pending), func(tx *wire.MsgTx) bool {
		return tx.TxHash() == *h || inputOf(tx, newOutPoint(h, 0)) >= 0
	})
	if len(w.pending) == n {
		return walleterrors.NotExist
	}
	return nil
}

func (w *tBuiltIn) GetTransaction(_ context.Context, h *chainhash.Hash) (*WalletTransaction, error) {
	for _, tx := range w.pending {
		if tx.TxHash() == *h {
			return &WalletTransaction{MsgTx: tx, Confirmations: w.confs}, nil
		}
	}
	return nil, asset.CoinNotFoundError
}

func (w *tBuiltIn) GetBlock(ctx context.Context, h *chainhash.Hash) (*wire.MsgBlock, error) {
	end, _ := ctx.Deadline()
	w.limits = append(w.limits, time.Until(end))
	if w.atBlock != nil {
		w.atBlock()
	}
	if w.noBlock != nil && *h == *w.noBlock {
		return nil, tErr
	}
	select {
	case <-time.After(w.blockTime):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return w.rpcWallet.GetBlock(ctx, h)
}

func (w *tBuiltIn) GetBlockHeader(ctx context.Context, h *chainhash.Hash) (*BlockHeader, error) {
	if w.noHeader != nil && *h == *w.noHeader {
		return nil, tErr
	}
	hdr, err := w.rpcWallet.GetBlockHeader(ctx, h)
	if err != nil {
		return nil, err
	}
	chain := w.chain
	chain.mtx.RLock()
	defer chain.mtx.RUnlock()
	if in := chain.mainchain[int64(hdr.Height)]; in == nil || *in != *h {
		hdr.Confirmations = -1
	}
	return hdr, nil
}

func (w *tBuiltIn) MatchAnyScript(ctx context.Context, h *chainhash.Hash, scripts [][]byte) (bool, error) {
	time.Sleep(w.filterTime) // whatever the context says, as the built-in wallet
	w.matched = append(w.matched, *h)
	if f := w.atFilter; f != nil {
		w.atFilter = nil
		f()
	}
	return w.rpcWallet.MatchAnyScript(ctx, h, scripts)
}

// tRedeemRig is a wallet with swaps of the counterparty to redeem.
type tRedeemRig struct {
	*testing.T
	ew    *ExchangeWallet
	w     *tBuiltIn
	node  *tRPCClient
	swaps []*wire.MsgTx
	reds  []*asset.Redemption
	their *secp256k1.PrivateKey // the counterparty's, for refunds
	stop  func()                // closes the wallet
}

// tKeyAddr is a new key and its address.
func tKeyAddr(t *testing.T) (*secp256k1.PrivateKey, stdaddr.Address) {
	k, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(stdaddr.Hash160(k.PubKey().SerializeCompressed()), tChainParams)
	if err != nil {
		t.Fatal(err)
	}
	return k, addr
}

func tNewRedeemRig(t *testing.T, n int, lockTime time.Time) *tRedeemRig {
	ew, node, shutdown := tNewWalletMonitorBlocks(false)
	t.Cleanup(shutdown)
	r := &tRedeemRig{T: t, ew: ew, node: node, stop: shutdown, w: &tBuiltIn{rpcWallet: ew.wallet.(*rpcWallet), chain: node.blockchain}}
	r.w.spvMode = true
	ew.wallet = r.w
	node.walletTxFn = func() (*walletjson.GetTransactionResult, error) { return nil, asset.CoinNotFoundError }
	var err error
	if node.privWIF, err = dcrutil.NewWIF(randBytes(32), tChainParams.PrivateKeyID, dcrec.STEcdsaSecp256k1); err != nil {
		t.Fatal(err)
	}
	addr, err := stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(stdaddr.Hash160(node.privWIF.PubKey()), tChainParams)
	if err != nil {
		t.Fatal(err)
	}
	r.newAddr()
	var theirAddr stdaddr.Address
	r.their, theirAddr = tKeyAddr(t)
	for i := range n {
		swap, red := tSwapToRedeem(t, addr.String(), theirAddr.String(), lockTime, byte(i))
		r.swaps, r.reds = append(r.swaps, swap), append(r.reds, red)
	}
	return r
}

// newAddr makes the next redemption another transaction.
func (r *tRedeemRig) newAddr() {
	r.node.newAddr, _ = stdaddr.NewAddressPubKeyHashEcdsaSecp256k1V0(randBytes(20), tChainParams)
}

// out is the contract of the swap.
func (r *tRedeemRig) out(i int) outPoint {
	h := r.swaps[i].TxHash()
	return newOutPoint(&h, 1)
}

// tSwapToRedeem is a swap of the counterparty that pays the address, at output 1.
func tSwapToRedeem(t *testing.T, addr, sender string, lockTime time.Time, i byte) (*wire.MsgTx, *asset.Redemption) {
	secret := randBytes(32)
	secretHash := sha256.Sum256(secret)
	contract, err := dexmon.MakeContract(addr, sender, secretHash[:], lockTime.Unix(), tChainParams)
	if err != nil {
		t.Fatal(err)
	}
	scriptAddr, _ := stdaddr.NewAddressScriptHashV0(contract, tChainParams)
	_, pkScript := scriptAddr.PaymentScript()
	swap := wire.NewMsgTx()
	swap.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: uint32(i)}, 1, nil))
	swap.AddTxOut(wire.NewTxOut(1e8, tP2PKHScript))
	value := 5e8 + int64(i) // not two alike
	swap.AddTxOut(wire.NewTxOut(value, pkScript))
	h := swap.TxHash()
	return swap, &asset.Redemption{Secret: secret, Spends: &asset.AuditInfo{
		Coin:       newOutput(&h, 1, uint64(value), wire.TxTreeRegular),
		Contract:   contract,
		Recipient:  addr,
		Expiration: time.Unix(lockTime.Unix(), 0),
		SecretHash: secretHash[:],
	}}
}

const tRedeemRate = 33 // atoms/B, not the wallet's own

// redeem calls Redeem for the swaps, and returns the transaction that it sends.
func (r *tRedeemRig) redeem(idx ...int) (tx *wire.MsgTx, ids []dex.Bytes, coin asset.Coin, fee uint64, err error) {
	r.node.sentRawTx = nil
	r.newAddr()
	form := &asset.RedeemForm{FeeSuggestion: tRedeemRate}
	for _, i := range idx {
		form.Redemptions = append(form.Redemptions, r.reds[i])
	}
	ids, coin, fee, err = r.ew.Redeem(form)
	return r.node.sentRawTx, ids, coin, fee, err
}

// made is a redemption of ours that nothing has of yet.
func (r *tRedeemRig) made(idx ...int) *wire.MsgTx {
	r.Helper()
	tx, _, _, _, err := r.redeem(idx...)
	if err != nil {
		r.Fatal(err)
	}
	r.node.sentRawTx = nil
	clear(r.ew.mempoolRedeems)
	return tx
}

// spend is the counterparty's spend of the swap: a valid refund with the swap's lock time.
func (r *tRedeemRig) spend(i int, lockTime int64) *wire.MsgTx {
	r.Helper()
	out, contract := r.out(i), r.reds[i].Spends.Contract
	tx := wire.NewMsgTx()
	tx.LockTime = uint32(lockTime)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&out.txHash, out.vout, wire.TxTreeRegular), int64(r.reds[i].Spends.Coin.Value()), nil))
	tx.TxIn[0].Sequence = wire.MaxTxInSequenceNum - 1
	tx.AddTxOut(wire.NewTxOut(4e8, tP2PKHScript))
	sig, err := sign.RawTxInSignature(tx, 0, contract, txscript.SigHashAll, r.their.Serialize(), dcrec.STEcdsaSecp256k1)
	if err != nil {
		r.Fatal(err)
	}
	if tx.TxIn[0].SignatureScript, err = dexmon.RefundP2SHContract(contract, sig, r.their.PubKey().SerializeCompressed()); err != nil {
		r.Fatal(err)
	}
	return tx
}

// mine makes a chain of 20 blocks with the transactions.
func (r *tRedeemRig) mine(txs map[int64]*wire.MsgTx) {
	const tip = 20
	chain := r.node.blockchain
	for h := int64(1); h <= tip; h++ {
		b := &wire.MsgBlock{Header: wire.BlockHeader{PrevBlock: *chain.mainchain[h-1], Height: uint32(h), VoteBits: 1,
			Timestamp: time.Now().Add(-time.Duration(tip-h) * 5 * time.Minute)}}
		hash := b.BlockHash()
		chain.mtx.Lock()
		chain.mainchain[h], chain.verboseBlocks[hash] = &hash, b
		chain.mtx.Unlock()
		tx := txs[h]
		if tx == nil {
			tx = dummyTx()
		}
		chain.addRawTx(h, tx)
	}
	r.ew.currentTip.Store(&block{hash: chain.mainchain[tip], height: tip})
}

func tFee(tx *wire.MsgTx) uint64 {
	fee := -tx.TxOut[0].Value
	for _, in := range tx.TxIn {
		fee += in.ValueIn
	}
	return uint64(fee)
}

// TestRedeemFoundAgain checks what Redeem does with a spend of the contract that the
// wallet has: a redemption of ours is returned, also if it is mined, and not sent a
// second time, and any other pending one is dropped.
func TestRedeemFoundAgain(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		set                       func(r *tRedeemRig, ours *wire.MsgTx)
		found                     bool // ours is returned, else another is sent
		pending                   int  // left in the wallet
		listErr, dropErr, sendErr error
		relayErr, err             error
	}{
		{name: "none", set: func(r *tRedeemRig, _ *wire.MsgTx) {}},
		{name: "pending", set: func(r *tRedeemRig, ours *wire.MsgTx) { r.w.pending = []*wire.MsgTx{ours} }, found: true, pending: 1},
		{name: "mined", set: func(r *tRedeemRig, ours *wire.MsgTx) { r.w.mined = []*wire.MsgTx{ours} }, found: true},
		{name: "mined, a second one pending", set: func(r *tRedeemRig, ours *wire.MsgTx) {
			r.w.mined, r.w.pending = []*wire.MsgTx{ours}, []*wire.MsgTx{r.made(0)}
		}, found: true},
		{name: "mined, with a script that the wallet has wrong", set: func(r *tRedeemRig, ours *wire.MsgTx) {
			ours.TxIn[0].SignatureScript, ours.TxIn[0].ValueIn = nil, 0
			r.w.mined = []*wire.MsgTx{ours}
		}, found: true},
		{name: "refund mined", set: func(r *tRedeemRig, _ *wire.MsgTx) {
			r.w.mined = []*wire.MsgTx{r.spend(0, r.reds[0].Spends.Expiration.Unix())}
		}},
		{name: "refund pending", set: func(r *tRedeemRig, _ *wire.MsgTx) {
			refund := r.spend(0, r.reds[0].Spends.Expiration.Unix())
			if err := r.ew.checkSpend(refund, 0, r.reds[0].Spends.Contract); err != nil {
				r.Fatalf("not a valid refund: %v", err)
			}
			r.w.pending = []*wire.MsgTx{refund}
		}},
		{name: "refund pending, second form", set: func(r *tRedeemRig, _ *wire.MsgTx) {
			r.w.pending = []*wire.MsgTx{r.spend(0, r.reds[0].Spends.Expiration.Unix())}
			script, contract := r.w.pending[0].TxIn[0].SignatureScript, r.reds[0].Spends.Contract
			zero := bytes.LastIndex(script, contract) - 3 // before OP_PUSHDATA1 and the length
			if script[zero] != txscript.OP_0 {
				r.Fatalf("not the expected byte: %x", script[zero])
			}
			r.w.pending[0].TxIn[0].SignatureScript = slices.Concat(script[:zero], []byte{txscript.OP_DATA_1, 0x80}, script[zero+1:])
			if err := r.ew.checkSpend(r.w.pending[0], 0, contract); err != nil {
				r.Fatalf("not a valid refund: %v", err)
			}
		}},
		{name: "refund pending, third form", set: func(r *tRedeemRig, _ *wire.MsgTx) {
			r.w.pending = []*wire.MsgTx{r.spend(0, r.reds[0].Spends.Expiration.Unix())}
			r.w.pending[0].TxIn[0].SignatureScript = append([]byte{txscript.OP_1}, r.w.pending[0].TxIn[0].SignatureScript...)
		}},
		{name: "ours pending, second form", set: func(r *tRedeemRig, ours *wire.MsgTx) {
			ours.TxIn[0].SignatureScript = append([]byte{txscript.OP_1}, ours.TxIn[0].SignatureScript...)
			r.w.pending = []*wire.MsgTx{ours}
		}},
		{name: "wrong signature pending", set: func(r *tRedeemRig, ours *wire.MsgTx) {
			ours.TxOut[0].Value--
			r.w.pending = []*wire.MsgTx{ours}
		}},
		{name: "wrong value pending", set: func(r *tRedeemRig, ours *wire.MsgTx) {
			ours.TxIn[0].ValueIn--
			r.w.pending = []*wire.MsgTx{ours}
		}},
		{name: "higher value pending", set: func(r *tRedeemRig, ours *wire.MsgTx) {
			ours.TxIn[0].ValueIn++
			r.w.pending = []*wire.MsgTx{ours}
		}},
		{name: "not dropped", set: func(r *tRedeemRig, _ *wire.MsgTx) { r.w.pending = []*wire.MsgTx{r.spend(0, 0)} },
			pending: 1, dropErr: tErr, err: tErr},
		{name: "gone before it is dropped", set: func(r *tRedeemRig, _ *wire.MsgTx) { r.w.pending = []*wire.MsgTx{r.spend(0, 0)} },
			pending: 1, dropErr: walleterrors.NotExist, err: walleterrors.NotExist},
		{name: "wallet not read", set: func(r *tRedeemRig, ours *wire.MsgTx) { r.w.pending = []*wire.MsgTx{ours} },
			pending: 1, listErr: tErr, err: tErr},
		{name: "refused beside another spend", set: func(*tRedeemRig, *wire.MsgTx) {}, sendErr: walleterrors.DoubleSpend},
		{name: "refused beside another spend, no peers", set: func(*tRedeemRig, *wire.MsgTx) {},
			sendErr: walleterrors.DoubleSpend, relayErr: tErr, err: walleterrors.DoubleSpend},
		{name: "refused", set: func(*tRedeemRig, *wire.MsgTx) {}, sendErr: tErr, err: tErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := tNewRedeemRig(t, 1, time.Now().Add(time.Hour))
			ours := r.made(0)
			fee, hash := tFee(ours), ours.TxHash()
			tt.set(r, ours)
			r.w.listErr, r.w.dropErr, r.w.sendErr, r.w.relayErr = tt.listErr, tt.dropErr, tt.sendErr, tt.relayErr
			sent, ids, coin, gotFee, err := r.redeem(0)
			if !errors.Is(err, tt.err) {
				t.Fatalf("error %v", err)
			}
			if len(r.w.limits) != 0 { // nothing but the contracts asked for
				t.Errorf("%d blocks fetched", len(r.w.limits))
			}
			if len(r.w.pending) != tt.pending {
				t.Errorf("%d pending spends left", len(r.w.pending))
			}
			if relayed := r.w.relayed != nil; relayed != (tt.sendErr == walleterrors.DoubleSpend) {
				t.Errorf("given to the peers: %t", relayed)
			}
			if d := r.reds[0].Spends.Expiration.Sub(r.w.since) - ContractSearchLimit; d < time.Hour-time.Minute || d > time.Hour {
				t.Errorf("listed since %v", r.w.since)
			}
			if tt.err != nil {
				if sent != nil || len(r.ew.mempoolRedeems) != 0 {
					t.Error("sent or watched")
				}
				return
			}
			if (sent == nil) != (tt.found || tt.sendErr != nil) {
				t.Fatalf("sent %v", sent)
			}
			if r.w.relayed != nil {
				sent = r.w.relayed
			}
			if sent != nil {
				fee, hash = tFee(sent), sent.TxHash()
				if rate := fee / uint64(sent.SerializeSize()); rate < tRedeemRate || rate > tRedeemRate+1 {
					t.Errorf("fee rate %d", rate)
				}
			}
			if len(ids) != 1 || !bytes.Equal(ids[0], toCoinID(&hash, 0)) || !bytes.Equal(coin.ID(), ids[0]) || gotFee != fee {
				t.Errorf("coins %v, output %v, fee %d, want those of %s, fee %d", ids, coin, gotFee, hash, fee)
			}
			if m := r.ew.mempoolRedeems[[32]byte(r.reds[0].Spends.SecretHash)]; m == nil || m.txHash != hash || time.Since(m.firstSeen) > time.Minute {
				t.Errorf("watched: %+v", m)
			}
		})
	}
}

// TestRedeemAfterLockTime checks that a pending refund is not taken for our redemption
// once its lock time has passed.
func TestRedeemAfterLockTime(t *testing.T) {
	r := tNewRedeemRig(t, 1, time.Now().Add(-time.Hour))
	r.w.pending = []*wire.MsgTx{r.spend(0, r.reds[0].Spends.Expiration.Unix())}
	if sent, _, _, _, err := r.redeem(0); err != nil || sent == nil || len(r.w.pending) != 0 {
		t.Errorf("sent %v, %d pending, error %v", sent, len(r.w.pending), err)
	}
}

// TestRedeemWalletClosed checks that the look at the chain ends with the wallet.
func TestRedeemWalletClosed(t *testing.T) {
	r := tNewRedeemRig(t, 2, time.Now().Add(time.Hour))
	r.w.pending = []*wire.MsgTx{r.made(0, 1)}
	r.mine(map[int64]*wire.MsgTx{5: r.swaps[0], 6: r.swaps[1]})
	r.w.blockTime = time.Minute
	own, cancel := r.ew.spentCheckContext()
	defer cancel()
	r.w.atBlock = r.stop
	start := time.Now()
	r.redeem(1)
	if took := time.Since(start); took > confCheckTimeout/2 || len(r.w.limits) == 0 {
		t.Errorf("%d fetches, ended after %v", len(r.w.limits), took)
	}
	if !errors.Is(own.Err(), context.Canceled) {
		t.Errorf("the look at the contract itself goes on: %v", own.Err())
	}
}

// TestRedeemRest checks a redemption of several contracts of which some are redeemed
// already: one new transaction has the others, and each contract gets its own coin.
func TestRedeemRest(t *testing.T) {
	r := tNewRedeemRig(t, 5, time.Now().Add(time.Hour))
	mined, pending := r.made(1), r.made(4, 3)
	r.w.mined, r.w.pending = []*wire.MsgTx{mined}, []*wire.MsgTx{pending}
	sent, ids, coin, fee, err := r.redeem(0, 1, 2, 3, 4)
	if err != nil || sent == nil || len(sent.TxIn) != 2 {
		t.Fatalf("sent %v, error %v", sent, err)
	}
	if want := tFee(mined) + tFee(pending) + tFee(sent); fee != want {
		t.Errorf("fee %d, want %d", fee, want)
	}
	if h := sent.TxHash(); !bytes.Equal(coin.ID(), toCoinID(&h, 0)) {
		t.Errorf("output %s", coin)
	}
	for i, tx := range []*wire.MsgTx{sent, mined, sent, pending, pending} {
		hash := tx.TxHash()
		in := inputOf(tx, r.out(i))
		if in < 0 || !bytes.Equal(ids[i], toCoinID(&hash, uint32(in))) {
			t.Errorf("contract %d: coin %x, input %d of %s", i, ids[i], in, hash)
		}
		if m := r.ew.mempoolRedeems[[32]byte(r.reds[i].Spends.SecretHash)]; m == nil || m.txHash != hash {
			t.Errorf("contract %d: watched %+v", i, m)
		}
	}
	if want := time.Now().Add(-ContractSearchLimit); r.w.since.After(want) || r.w.since.Before(want.Add(-time.Minute)) {
		t.Errorf("listed since %v", r.w.since)
	}
	if _, _, _, _, err := r.redeem(0, 2, 0); err == nil {
		t.Error("one contract twice")
	}
	// One of a pending pair: the other's value is not known here.
	if sent, ids, _, fee, err := r.redeem(3); err != nil || sent != nil || !bytes.Equal(ids[0], func() dex.Bytes { h := pending.TxHash(); return toCoinID(&h, 1) }()) || fee != 0 {
		t.Errorf("one of a pair: sent %v, coins %v, fee %d, error %v", sent, ids, fee, err)
	}
}

// TestRedeemPartMined checks that a pending redemption of two contracts asked for is
// dropped if one of them is redeemed in a block, and only the other is redeemed again.
func TestRedeemPartMined(t *testing.T) {
	r := tNewRedeemRig(t, 2, time.Now().Add(time.Hour))
	mined, pair := r.made(0), r.made(0, 1)
	h := mined.TxHash()
	r.w.mined = []*wire.MsgTx{mined}
	for range 20 { // the contracts are looked at in any order
		r.w.pending = []*wire.MsgTx{pair}
		sent, ids, _, _, err := r.redeem(0, 1)
		if err != nil || sent == nil || len(sent.TxIn) != 1 || inputOf(sent, r.out(1)) != 0 || len(r.w.pending) != 0 || !bytes.Equal(ids[0], toCoinID(&h, 0)) {
			t.Fatalf("sent %v, coins %v, %d pending, error %v", sent, ids, len(r.w.pending), err)
		}
	}
}

// TestRedeemBatchedSwap checks a pending redemption of two contracts of one swap
// transaction, one of them refunded and only the other asked for.
func TestRedeemBatchedSwap(t *testing.T) {
	lockTime := time.Now().Add(time.Hour)
	for asked := range 2 {
		r := tNewRedeemRig(t, 2, lockTime)
		batch := wire.NewMsgTx()
		batch.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 9}, 1, nil))
		batch.AddTxOut(r.swaps[1].TxOut[1])
		batch.AddTxOut(r.swaps[0].TxOut[1])
		h := batch.TxHash()
		r.reds[0].Spends.Coin = newOutput(&h, 1, 5e8, wire.TxTreeRegular)
		r.reds[1].Spends.Coin = newOutput(&h, 0, 5e8+1, wire.TxTreeRegular)
		pair := r.made(0, 1)
		refund := wire.NewMsgTx()
		refund.LockTime = uint32(lockTime.Unix())
		refund.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&h, uint32(asked), wire.TxTreeRegular), 5e8, randBytes(100)))
		refund.AddTxOut(wire.NewTxOut(4e8, tP2PKHScript))
		r.mine(map[int64]*wire.MsgTx{5: batch, 18: refund})
		r.w.pending = []*wire.MsgTx{pair}
		// The refund is of output 1 for contract 1, at output 0, and the other way round.
		if sent, _, _, _, err := r.redeem(1 - asked); err != nil || sent != nil || len(r.w.pending) != 1 {
			t.Errorf("contract %d itself is refunded: sent %v, %d pending, error %v", 1-asked, sent, len(r.w.pending), err)
		}
		if sent, _, _, _, err := r.redeem(asked); err != nil || sent == nil || len(sent.TxIn) != 1 || len(r.w.pending) != 0 {
			t.Errorf("the other contract is refunded: sent %v, %d pending, error %v", sent, len(r.w.pending), err)
		}
	}
}

// TestRedeemLinkedSpends checks that two pending spends of our contracts are dropped
// if one also spends the other, which the wallet then drops with it.
func TestRedeemLinkedSpends(t *testing.T) {
	r := tNewRedeemRig(t, 2, time.Now().Add(time.Hour))
	past := time.Now().Add(-10 * time.Hour)
	r.reds[0].Spends.Expiration, r.reds[1].Spends.Expiration = past, past.Add(time.Hour)
	first, second := r.spend(0, 0), r.spend(1, 0)
	h := first.TxHash()
	second.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&h, 0, wire.TxTreeRegular), 4e8, nil))
	r.w.pending = []*wire.MsgTx{first, second}
	sent, _, _, _, err := r.redeem(0, 1)
	if err != nil || sent == nil || len(sent.TxIn) != 2 || len(r.w.pending) != 0 {
		t.Errorf("sent %v, %d pending, error %v", sent, len(r.w.pending), err)
	}
	if !r.w.since.Equal(past.Add(-ContractSearchLimit)) { // the first lock time that has passed
		t.Errorf("listed since %v", r.w.since)
	}
	r.w.pending, r.w.drops, r.w.dropErr2 = []*wire.MsgTx{first, r.spend(1, 0)}, 0, tErr
	if sent, _, _, _, err := r.redeem(0, 1); !errors.Is(err, tErr) || sent != nil {
		t.Errorf("the second not dropped: sent %v, error %v", sent, err)
	}
}

// TestRedeemPair checks a pending redemption of two contracts when only the second is
// asked for: it is dropped, and the second redeemed on its own, only once it can not be
// mined. Until then, also if that is not known, it is kept, as we may have spent from it.
func TestRedeemPair(t *testing.T) {
	const tip = 20
	for _, tt := range []struct {
		name    string
		spender string // of the first contract
		height  int64
		noBlock bool
		broken  bool // the first input
		notSwap bool // what the first input spends
		dropErr error
		dropped bool
	}{
		{name: "unspent"},
		{name: "refunded", spender: "refund", height: tip - 1, dropped: true},
		{name: "refunded, not dropped", spender: "refund", height: tip - 1, dropErr: tErr},
		{name: "refunded in the last block", spender: "refund", height: tip},
		{name: "refunded, block not read", spender: "refund", height: tip - 1, noBlock: true},
		{name: "redeemed on its own", spender: "redeem", height: tip, dropped: true},
		{name: "mined itself", spender: "pair", height: tip},
		{name: "wrong signature", broken: true, dropped: true},
		{name: "not a swap", notSwap: true, dropped: true},
	} {
		for how, call := range map[string]func(r *tRedeemRig, pair dex.Bytes) (dex.Bytes, error){
			"Redeem": func(r *tRedeemRig, _ dex.Bytes) (dex.Bytes, error) {
				_, ids, _, _, err := r.redeem(1)
				if err != nil {
					return nil, err
				}
				return ids[0], nil
			},
			"ConfirmRedemption": func(r *tRedeemRig, pair dex.Bytes) (dex.Bytes, error) {
				r.node.sentRawTx = nil
				r.newAddr()
				st, err := r.ew.ConfirmRedemption(pair, r.reds[1], 20)
				if err != nil {
					return nil, err
				}
				return st.CoinID, nil
			},
		} {
			for lock, lockTime := range map[string]time.Time{"before": time.Now().Add(time.Hour), "after": time.Now().Add(-time.Hour)} {
				t.Run(tt.name+"/"+how+"/"+lock+" the lock time", func(t *testing.T) {
					r := tNewRedeemRig(t, 2, lockTime)
					pair, single := r.made(0, 1), r.made(0)
					if tt.broken {
						pair.TxIn[0].SignatureScript = r.spend(0, 0).TxIn[0].SignatureScript
					}
					if tt.notSwap {
						pair.TxIn[0].SignatureScript = []byte{txscript.OP_DATA_1, txscript.OP_1}
					}
					r.mine(map[int64]*wire.MsgTx{5: r.swaps[0], 6: r.swaps[1], tt.height: map[string]*wire.MsgTx{
						"refund": r.spend(0, lockTime.Unix()), "redeem": single, "pair": pair}[tt.spender]})
					if tt.noBlock {
						r.w.noBlock = r.node.blockchain.mainchain[tt.height]
					}
					r.w.pending, r.w.dropErr = []*wire.MsgTx{pair}, tt.dropErr

					pairHash := pair.TxHash()
					pairID := toCoinID(&pairHash, 1)
					got, err := call(r, pairID)
					if tt.dropErr != nil && how == "Redeem" { // it may be mined by now
						if !errors.Is(err, tErr) || r.node.sentRawTx != nil {
							t.Fatalf("error %v, sent %v", err, r.node.sentRawTx)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if !tt.dropped {
						if !bytes.Equal(got, pairID) || r.node.sentRawTx != nil || len(r.w.pending) != 1 {
							t.Fatalf("coin %x, sent %v, %d pending", got, r.node.sentRawTx, len(r.w.pending))
						}
						if tt.noBlock {
							// Core's trade waits, but not for long, and not again before the next block.
							for _, limit := range r.w.limits {
								if lock == "before" && (limit <= 0 || limit > confCheckTimeout) {
									t.Errorf("a block has %v", limit)
								}
							}
							// The contract itself has more, after its lock time.
							if l := r.w.limits; how == "ConfirmRedemption" && lock == "after" && (len(l) == 0 || l[0] <= confCheckTimeout) {
								t.Errorf("the blocks have %v", l)
							}
							looks := len(r.w.limits)
							if looks == 0 {
								t.Fatal("no look")
							}
							if _, err := call(r, pairID); err != nil || how == "ConfirmRedemption" && len(r.w.limits) != looks {
								t.Errorf("looked again at the same block, error %v", err)
							}
						}
						return
					}
					sent := r.node.sentRawTx
					if sent == nil || len(sent.TxIn) != 1 || sent.TxIn[0].PreviousOutPoint.Hash != r.swaps[1].TxHash() || len(r.w.pending) != 0 {
						t.Fatalf("sent %v, %d pending", sent, len(r.w.pending))
					}
					if h := sent.TxHash(); !bytes.Equal(got, toCoinID(&h, 0)) {
						t.Errorf("coin %x, want %s", got, h)
					}
				})
			}
		}
	}
}

// TestRedeemGroupLimit checks that the look at the other contracts of a pending
// redemption has one time limit for all of them, as core's trade waits for it, that the
// look at the contract itself counts in it, and that a later block finishes it.
func TestRedeemGroupLimit(t *testing.T) {
	conf := confCheckTimeout
	t.Cleanup(func() { confCheckTimeout = conf })
	for name, lockTime := range map[string]time.Time{"before the lock time": time.Now().Add(time.Hour), "after it": time.Now().Add(-time.Hour)} {
		t.Run(name, func(t *testing.T) {
			r := tNewRedeemRig(t, 5, lockTime)
			group := r.made(0, 1, 2, 3, 4)
			txs := map[int64]*wire.MsgTx{18: r.spend(4, lockTime.Unix())}
			for i, swap := range r.swaps {
				txs[int64(i+2)] = swap
			}
			for h := int64(8); h < 18; h++ { // each is fetched for the second contract
				txs[h] = wire.NewMsgTx()
				txs[h].AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: uint32(100 + h)}, 1, nil))
				txs[h].AddTxOut(wire.NewTxOut(1e5, r.swaps[1].TxOut[1].PkScript))
			}
			r.mine(txs)
			h := group.TxHash()
			id := toCoinID(&h, 0)
			confirm := func(limit, blockTime time.Duration) (coin dex.Bytes, blocks int) {
				confCheckTimeout, r.w.blockTime, r.w.limits = limit, blockTime, nil
				st, err := r.ew.ConfirmRedemption(id, r.reds[0], 20)
				if err != nil {
					t.Fatal(err)
				}
				tip := r.ew.cachedBestBlock()
				hash, _ := r.node.blockchain.addRawTx(tip.height+1, dummyTx())
				r.ew.currentTip.Store(&block{hash: hash, height: tip.height + 1})
				return st.CoinID, len(r.w.limits)
			}
			r.w.pending = []*wire.MsgTx{group}
			// The first block takes most of the limit, the second one what is left.
			for try := 1; try <= 2; try++ {
				if coin, blocks := confirm(400*time.Millisecond, 300*time.Millisecond); !bytes.Equal(coin, id) || blocks == 0 || blocks > 2 {
					t.Errorf("try %d: coin %x, %d blocks", try, coin, blocks)
				}
			}
			if coin, _ := confirm(conf, 0); bytes.Equal(coin, id) || len(r.w.pending) != 0 {
				t.Errorf("with time enough: coin %x, %d pending", coin, len(r.w.pending))
			}
		})
	}
}

// TestRedeemSlowScan checks that the look at the other contracts comes to its end over
// some calls, though each scan of the filters takes longer than the limit.
func TestRedeemSlowScan(t *testing.T) {
	lockTime := time.Now().Add(time.Hour)
	r := tNewRedeemRig(t, 2, lockTime)
	r.w.pending = []*wire.MsgTx{r.made(0, 1)}
	r.mine(map[int64]*wire.MsgTx{2: r.swaps[0], 3: r.swaps[1], 18: r.spend(0, lockTime.Unix())})
	conf := confCheckTimeout
	t.Cleanup(func() { confCheckTimeout = conf })
	confCheckTimeout, r.w.filterTime, r.w.blockTime = 100*time.Millisecond, 10*time.Millisecond, 30*time.Millisecond
	for try := 1; ; try++ {
		sent, _, _, _, err := r.redeem(1)
		if err != nil || try > 50 { // each gets further
			t.Fatalf("try %d: %d pending, error %v", try, len(r.w.pending), err)
		}
		if sent != nil {
			break
		}
	}
}

// TestScanResumed checks that a scan for a transaction looks at the blocks since the
// last one, which ended with an error, and then goes on at the block that ended it.
func TestScanResumed(t *testing.T) {
	for _, tt := range []struct {
		name       string
		stops      []int64 // where the first scans end, each followed by a new block
		header     bool    // they end at the header
		unreadable bool    // the last of these blocks stays so
		during     bool    // the new block comes during the scan
		reorg      int64   // from this height
		mined      int64   // the swap, 0 for never
		want       []int64 // the first blocks of the last scan
	}{
		{name: "not mined", stops: []int64{10}, want: []int64{21, 10, 9}},
		{name: "mined below", stops: []int64{10}, mined: 4, want: []int64{21, 10, 9}},
		{name: "mined since", stops: []int64{10}, mined: 21, want: []int64{21}},
		{name: "mined since, block still not read", stops: []int64{10}, unreadable: true, mined: 21, want: []int64{21}},
		{name: "header not read", stops: []int64{10}, header: true, mined: 4, want: []int64{21, 10, 9}},
		{name: "stopped at the tip", stops: []int64{20}, mined: 4, want: []int64{21, 20, 19}},
		{name: "stopped twice", stops: []int64{10, 6}, mined: 4, want: []int64{22, 6, 5}},
		{name: "stopped twice at one block", stops: []int64{10, 10}, mined: 4, want: []int64{22, 10, 9}},
		{name: "new block not read", stops: []int64{10, 21}, mined: 21, want: []int64{22, 21}},
		{name: "mined during the scan", stops: []int64{10}, during: true, mined: 21, want: []int64{21}},
		{name: "mined after a reorganization above", stops: []int64{5}, reorg: 10, mined: 12, want: []int64{21, 20, 19}},
		{name: "mined after a reorganization below", stops: []int64{10}, reorg: 8, mined: 12, want: []int64{21, 20, 19}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := tNewRedeemRig(t, 1, time.Now().Add(time.Hour))
			txs := make(map[int64]*wire.MsgTx)
			for _, h := range tt.stops { // each pays the script, so the filter matches
				other := wire.NewMsgTx()
				other.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 100 + uint32(h)}, 1, nil))
				other.AddTxOut(wire.NewTxOut(1e5, r.swaps[0].TxOut[1].PkScript))
				txs[h] = other
			}
			if tt.mined < 20 && tt.reorg == 0 {
				txs[tt.mined] = r.swaps[0]
			}
			r.mine(txs)
			chain := r.node.blockchain
			genesis := &tV2CFilterBuilder{}
			genesis.data.AddRegularPkScript(tP2PKHScript)
			chain.v2CFilterBuilders[*chain.mainchain[0]] = genesis
			look := func() error {
				r.w.matched = nil
				_, _, _, err := r.ew.contractSpender(tCtx, r.reds[0].Spends)
				return err
			}
			add := func(h int64) {
				tx := dummyTx()
				if h == tt.mined {
					tx = r.swaps[0]
				}
				hash, _ := chain.addRawTx(h, tx)
				r.ew.currentTip.Store(&block{hash: hash, height: h})
			}
			tip := int64(20)
			for _, h := range tt.stops {
				if tt.header {
					r.w.noHeader = chain.mainchain[h]
				} else {
					r.w.noBlock = chain.mainchain[h]
				}
				tip++
				if tt.during {
					r.w.atFilter = func() { add(tip) }
				}
				if err := look(); !errors.Is(err, tErr) {
					t.Fatalf("stop at %d: error %v", h, err)
				}
				if tt.reorg > 0 {
					chain.mtx.Lock()
					for h := tt.reorg; h < tip; h++ {
						delete(chain.mainchain, h)
					}
					chain.mtx.Unlock()
					for h := tt.reorg; h < tip; h++ {
						add(h)
					}
				}
				if !tt.during {
					add(tip)
				}
			}
			r.w.noHeader = nil
			if !tt.unreadable {
				r.w.noBlock = nil
			}

			if err := look(); (tt.mined == 0) != errors.Is(err, asset.CoinNotFoundError) || tt.mined != 0 && err != nil {
				t.Fatalf("error %v", err)
			}
			for i, h := range tt.want {
				if len(r.w.matched) <= i || r.w.matched[i] != *chain.mainchain[h] {
					t.Fatalf("read %v, wanted block %d as number %d", r.w.matched, h, i)
				}
			}
			if tt.mined == 0 {
				if err := look(); !errors.Is(err, asset.CoinNotFoundError) || len(r.w.matched) != 0 {
					t.Errorf("all blocks known: %d read again, error %v", len(r.w.matched), err)
				}
				return
			}
			if at := r.ew.externalTxCache[r.swaps[0].TxHash()].block; at.height != tt.mined || *at.hash != *chain.mainchain[tt.mined] {
				t.Errorf("found in block %d (%s)", at.height, at.hash)
			}
		})
	}
}

// TestScanAfterDisapproval has a swap whose block could not be read, was then
// disapproved, and is followed by another one with the swap.
func TestScanAfterDisapproval(t *testing.T) {
	r := tNewRedeemRig(t, 1, time.Now().Add(time.Hour))
	r.mine(map[int64]*wire.MsgTx{20: r.swaps[0]})
	chain, op := r.node.blockchain, newOutPoint(r.swaps[0].CachedTxHash(), 1)
	look := func() (uint32, error) {
		confs, _, err := r.ew.lookupTxOutWithBlockFilters(tCtx, op, r.swaps[0].TxOut[1].PkScript, time.Now().Add(-time.Hour))
		return confs, err
	}
	r.w.noBlock = chain.mainchain[20]
	if _, err := look(); !errors.Is(err, tErr) {
		t.Fatalf("error %v", err)
	}
	r.w.noBlock = nil
	b := &wire.MsgBlock{Header: wire.BlockHeader{PrevBlock: *chain.mainchain[20], Height: 21, Timestamp: time.Now()}}
	hash := b.BlockHash()
	chain.mtx.Lock()
	chain.mainchain[21], chain.verboseBlocks[hash] = &hash, b
	chain.mtx.Unlock()
	chain.addRawTx(21, dummyTx())
	hash22, _ := chain.addRawTx(22, r.swaps[0])
	r.ew.currentTip.Store(&block{hash: hash22, height: 22})
	if confs, err := look(); confs != 1 || err != nil {
		t.Errorf("%d confirmations, error %v", confs, err)
	}
}

// TestRedeemSomeNotChecked checks that Redeem has one time limit for all pending
// redemptions, and that a contract that can not be checked does not hide another one
// that is spent.
func TestRedeemSomeNotChecked(t *testing.T) {
	lockTime := time.Now().Add(time.Hour)
	r := tNewRedeemRig(t, 5, lockTime)
	first, second := r.made(0, 1), r.made(2, 3, 4)
	r.w.pending = []*wire.MsgTx{first, second}
	r.mine(map[int64]*wire.MsgTx{2: r.swaps[0], 3: r.swaps[1], 4: r.swaps[2], 5: r.swaps[3], 6: r.swaps[4], 18: r.spend(4, lockTime.Unix())})

	conf := confCheckTimeout
	t.Cleanup(func() { confCheckTimeout = conf })
	confCheckTimeout, r.w.blockTime = 400*time.Millisecond, 300*time.Millisecond
	if sent, _, _, _, err := r.redeem(0, 2); err != nil || sent != nil || len(r.w.pending) != 2 {
		t.Fatalf("sent %v, %d pending, error %v", sent, len(r.w.pending), err)
	}
	if n := len(r.w.limits); n == 0 || n > 2 { // none begins once the time is up
		t.Errorf("the blocks have %v", r.w.limits)
	}

	confCheckTimeout, r.w.blockTime = conf, 0
	r.w.noBlock = r.node.blockchain.mainchain[5]
	if sent, ids, _, _, err := r.redeem(2); err != nil || sent == nil || len(sent.TxIn) != 1 || len(ids) != 1 || len(r.w.pending) != 1 {
		t.Errorf("sent %v, %d pending, error %v", sent, len(r.w.pending), err)
	}
}

// TestConfirmFindsEarlier checks ConfirmRedemption with a coin that the wallet does not
// have, beside an earlier redemption, and that a mined one is not looked at.
func TestConfirmFindsEarlier(t *testing.T) {
	r := tNewRedeemRig(t, 2, time.Now().Add(-time.Hour))
	pair := r.made(0, 1)
	h := pair.TxHash()
	r.mine(map[int64]*wire.MsgTx{5: r.swaps[0], 6: r.swaps[1]})
	r.w.pending = []*wire.MsgTx{pair}
	st, err := r.ew.ConfirmRedemption(toCoinID(tTxHash, 0), r.reds[1], 20)
	if err != nil || !bytes.Equal(st.CoinID, toCoinID(&h, 1)) || r.node.sentRawTx != nil {
		t.Fatalf("status %+v, sent %v, error %v", st, r.node.sentRawTx, err)
	}
	if l := r.w.limits; len(l) == 0 || l[0] <= confCheckTimeout {
		t.Errorf("the blocks have %v", l)
	}
	r.w.confs, r.w.limits, r.w.drops = 1, nil, 0
	pair.TxIn[1].SignatureScript = nil // the wallet can have it wrong
	if st, err = r.ew.ConfirmRedemption(st.CoinID, r.reds[1], 20); err != nil || st.Confs != 1 || len(r.w.limits) != 0 || r.w.drops != 0 {
		t.Errorf("mined: status %+v, %d blocks, %d drops, error %v", st, len(r.w.limits), r.w.drops, err)
	}
}

// TestConfirmGroupRPC checks that over RPC, where a look at the chain has no time limit,
// a pending redemption is kept without one before the lock time.
func TestConfirmGroupRPC(t *testing.T) {
	r := tNewRedeemRig(t, 2, time.Now().Add(time.Hour))
	pair := r.made(0, 1)
	pair.TxIn[1].SignatureScript = nil
	r.mine(map[int64]*wire.MsgTx{5: r.swaps[0], 6: r.swaps[1], 18: r.spend(0, r.reds[0].Spends.Expiration.Unix())})
	r.w.pending = []*wire.MsgTx{pair}
	r.ew.wallet = tNoList{r.w}
	h := pair.TxHash()
	id := toCoinID(&h, 1)
	if st, err := r.ew.ConfirmRedemption(id, r.reds[1], 20); err != nil || !bytes.Equal(st.CoinID, id) || len(r.w.limits) != 0 || r.w.drops != 0 {
		t.Errorf("status %+v, %d blocks, %d drops, error %v", st, len(r.w.limits), r.w.drops, err)
	}
}

// tNoList hides what only a built-in wallet has.
type tNoList struct{ Wallet }

// TestConfirmBrokenRedeem checks that a pending redemption on record with a wrong
// signature, which no node takes, is dropped, and the contract redeemed again.
func TestConfirmBrokenRedeem(t *testing.T) {
	r := tNewRedeemRig(t, 1, time.Now().Add(time.Hour))
	tx := r.made(0)
	r.w.pending = []*wire.MsgTx{tx}
	h := tx.TxHash()
	id := toCoinID(&h, 0)
	if st, err := r.ew.ConfirmRedemption(id, r.reds[0], 20); err != nil || !bytes.Equal(st.CoinID, id) || r.node.sentRawTx != nil {
		t.Fatalf("a good one: %+v, error %v", st, err)
	}
	tx.TxIn[0].SignatureScript = r.spend(0, 0).TxIn[0].SignatureScript
	r.mine(map[int64]*wire.MsgTx{2: r.swaps[0]})
	r.newAddr()
	st, err := r.ew.ConfirmRedemption(id, r.reds[0], 20)
	if err != nil || r.node.sentRawTx == nil || bytes.Equal(st.CoinID, id) || len(r.w.pending) != 0 {
		t.Fatalf("a broken one: %+v, error %v", st, err)
	}
}

// TestRedeemTwice checks on a wallet itself, the native one's and the host's, that a
// second Redeem returns the first one's transaction, and that another pending spend of
// the contract does not keep the wallet from taking a redemption.
func TestRedeemTwice(t *testing.T) {
	for name, host := range map[string]bool{"native": false, "host": true} {
		t.Run(name, func(t *testing.T) {
			ew, _, shutdown := tNewHostWallet()
			defer shutdown()
			w := tOpenWallet(t, tChainParams, []byte("pw"))
			if err := w.Unlock(tCtx, []byte("pw"), nil); err != nil {
				t.Fatal(err)
			}
			acct, err := w.NextAccount(tCtx, "dex")
			if err != nil {
				t.Fatal(err)
			}
			peers := &tPeers{tDcrWallet: new(tDcrWallet)}
			spvw := &spvWallet{dcrWallet: &extendedWallet{w}, chainParams: tChainParams, log: tLogger, spv: peers}
			spvw.accts.Store(XCWalletAccounts{PrimaryAccount: "dex"})
			ew.wallet = spvw
			if host {
				ew.wallet = &hostSPVWallet{spvWallet: spvw, w: w, acct: acct}
			}
			ew.currentTip.Store(&block{hash: &tChainParams.GenesisHash})
			addr, err := w.NewExternalAddress(tCtx, acct)
			if err != nil {
				t.Fatal(err)
			}
			redeem := func(reds ...*asset.Redemption) []dex.Bytes {
				t.Helper()
				ids, _, _, err := ew.Redeem(&asset.RedeemForm{Redemptions: reds, FeeSuggestion: 20})
				if err != nil {
					t.Fatal(err)
				}
				return ids
			}
			_, a := tSwapToRedeem(t, addr.String(), tPKHAddr.String(), time.Now().Add(time.Hour), 1)
			_, b := tSwapToRedeem(t, addr.String(), tPKHAddr.String(), time.Now().Add(time.Hour), 2)
			first := redeem(a)
			if again := redeem(a); !bytes.Equal(again[0], first[0]) || len(peers.got) != 1 {
				t.Errorf("a second redemption: %x, %d sent", again[0], len(peers.got))
			}

			h, _, _ := decodeCoinID(b.Spends.Coin.ID())
			_, script := tPKHAddr.PaymentScript()
			other := func() *wire.MsgTx {
				tx := wire.NewMsgTx()
				tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(h, 1, wire.TxTreeRegular), 5e8, encode.RandomBytes(100)))
				tx.AddTxOut(wire.NewTxOut(1e8, script))
				if err := w.AddTransaction(tCtx, tx, nil); err != nil {
					t.Fatal(err)
				}
				return tx
			}
			other()
			// One that comes in after the wallet is read is not dropped.
			hides := &tHidesOnce{extendedWallet: &extendedWallet{w}, hide: true}
			spvw.dcrWallet = hides
			relayed := redeem(b)
			if relayedHash, _, _ := decodeCoinID(relayed[0]); len(peers.got) != 2 || peers.got[1].TxHash() != *relayedHash {
				t.Fatalf("beside another spend: %d sent", len(peers.got))
			}
			if _, err := ew.wallet.GetTransaction(tCtx, h); !errors.Is(err, asset.CoinNotFoundError) {
				t.Fatal("the swap is in the wallet")
			}
			ids := redeem(a, b)
			own, _, _ := decodeCoinID(ids[1])
			if !bytes.Equal(ids[0], first[0]) || len(peers.got) != 3 || peers.got[2].TxHash() != *own || len(peers.got[2].TxIn) != 1 {
				t.Errorf("the next time: coins %v, %d sent", ids, len(peers.got))
			}
			if _, err := spvw.TxDetails(tCtx, own); err != nil {
				t.Errorf("our redemption is not in the wallet: %v", err)
			}
		})
	}
}

// tHidesOnce does not list the transactions the first time.
type tHidesOnce struct {
	*extendedWallet
	hide bool
}

func (w *tHidesOnce) GetTransactions(ctx context.Context, f func(*wallet.Block) (bool, error), start, end *wallet.BlockIdentifier) error {
	if w.hide {
		w.hide = false
		return nil
	}
	return w.extendedWallet.GetTransactions(ctx, f, start, end)
}
