//go:build !harness && !vspd

package mon

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrec"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/wire"

	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// tLockWallet has locks as the wallet does: it drops those of the inputs of a
// transaction that it is told to publish, also if that fails.
type tLockWallet struct {
	Wallet
	locks map[wire.OutPoint]bool
}

func (w *tLockWallet) LockUnspent(ctx context.Context, unlock bool, ops []*wire.OutPoint) error {
	for _, op := range ops {
		w.locks[*op] = !unlock
	}
	return w.Wallet.LockUnspent(ctx, unlock, ops)
}

func (w *tLockWallet) SendRawTransaction(ctx context.Context, tx *wire.MsgTx, high bool) (*chainhash.Hash, error) {
	for _, in := range tx.TxIn {
		w.locks[in.PreviousOutPoint] = false
	}
	return w.Wallet.SendRawTransaction(ctx, tx, high)
}

// TestBeforeSend checks that Swap hands over its signed transaction, and all that
// it returns, before it sends it, that it sends nothing if that fails, that
// SendTransaction sends the same transaction again, and that the inputs are
// locked until the wallet has it.
func TestBeforeSend(t *testing.T) {
	wallet, node, shutdown := tNewWalletMonitorBlocks(false)
	defer shutdown()
	lw := &tLockWallet{wallet.wallet, make(map[wire.OutPoint]bool)}
	wallet.wallet = lw
	node.changeAddr, node.newAddr = tPKHAddr, tPKHAddr
	privBytes, _ := hex.DecodeString("b07209eec1a8fb6cfe5cb6ace36567406971a75c330db7101fb21bc679bc5330")
	var err error
	if node.privWIF, err = dcrutil.NewWIF(privBytes, tChainParams.PrivateKeyID, dcrec.STEcdsaSecp256k1); err != nil {
		t.Fatal(err)
	}

	var inputs asset.Coins
	for vout := range uint32(2) {
		inputs = append(inputs, newOutput(tTxHash, vout, toAtoms(3), wire.TxTreeRegular))
	}
	lock := func() {
		for _, c := range inputs {
			op := c.(*output)
			wallet.fundingCoins[op.pt] = &fundingCoin{op: op, addr: tPKHAddr.String()}
			lw.locks[*op.wireOutPoint()] = true
		}
	}
	check := func(when string, want bool) {
		t.Helper()
		for i, c := range inputs {
			op := c.(*output)
			if _, cached := wallet.fundingCoins[op.pt]; cached != want || lw.locks[*op.wireOutPoint()] != want {
				t.Errorf("%s: input %d: cached %t, locked %t", when, i, cached, lw.locks[*op.wireOutPoint()])
			}
		}
	}
	var rawTx []byte
	var receipts []asset.Receipt
	var change asset.Coin
	var fees uint64
	var refuse error
	contract := &asset.Contract{Address: tPKHAddr.String(), Value: toAtoms(2), SecretHash: randBytes(32), LockTime: uint64(time.Now().Unix())}
	swaps := &asset.Swaps{
		Inputs:     inputs,
		Contracts:  []*asset.Contract{contract, contract},
		LockChange: true,
		FeeRate:    tDCR.MaxFeeRate,
		BeforeSend: func(b []byte, r []asset.Receipt, c asset.Coin, f uint64) error {
			if node.sentRawTx != nil {
				t.Error("sent before it was handed over")
			}
			rawTx, receipts, change, fees = b, r, c, f
			return refuse
		},
	}

	lock()
	refuse = errors.New("not stored")
	if _, _, _, err := wallet.Swap(swaps); !errors.Is(err, refuse) || node.sentRawTx != nil {
		t.Fatalf("refused swap: sent %t, error %v", node.sentRawTx != nil, err)
	}
	check("refused", true)

	refuse, node.sendRawErr = nil, tErr
	if _, _, _, err := wallet.Swap(swaps); err == nil || !strings.Contains(err.Error(), "raw tx") {
		t.Fatalf("a failed send: %v", err)
	}
	check("failed swap", true)

	node.sendRawErr, node.sentRawTx = nil, nil
	rs, c, f, err := wallet.Swap(swaps)
	if err != nil {
		t.Fatal(err)
	}
	check("sent", false)
	sent, err := node.sentRawTx.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sent, rawTx) || f != fees || !bytes.Equal(c.ID(), change.ID()) || c.Value() != change.Value() || len(rs) != 2 || len(receipts) != 2 {
		t.Fatal("not what Swap has sent and returned")
	}
	for i, r := range rs {
		if !bytes.Equal(r.Contract(), receipts[i].Contract()) || !bytes.Equal(r.Coin().ID(), receipts[i].Coin().ID()) {
			t.Errorf("receipt %d is another", i)
		}
	}

	txHash := node.sentRawTx.TxHash()
	tx := rawTx

	// Without change it is nil, not an interface that holds nil.
	last := *contract
	last.Value += c.Value() - 100
	swaps.Contracts, swaps.LockChange, node.sentRawTx = []*asset.Contract{contract, &last}, false, nil
	if _, c, _, err := wallet.Swap(swaps); err != nil || c != nil || change != nil || node.sentRawTx == nil {
		t.Fatalf("change %v and %v, error %v", change, c, err)
	}
	swaps.Contracts = []*asset.Contract{contract, contract}
	rawTx = tx

	var known bool
	node.walletTxFn = func() (*walletjson.GetTransactionResult, error) {
		if !known {
			return nil, asset.CoinNotFoundError
		}
		return &walletjson.GetTransactionResult{Hex: hex.EncodeToString(rawTx)}, nil
	}
	lock()
	node.sendRawErr = tErr
	if _, err := wallet.SendTransaction(rawTx); err == nil {
		t.Fatal("no error for a failed send of a transaction that the wallet does not have")
	}
	check("failed send", true)
	known = true
	coinID, err := wallet.SendTransaction(rawTx)
	if err != nil || !bytes.Equal(coinID, toCoinID(&txHash, 0)) {
		t.Fatalf("a transaction that the wallet has: coin %x, error %v", coinID, err)
	}
	check("a transaction that the wallet has", false)
	lock()
	node.sendRawErr, node.sentRawTx = nil, nil
	if _, err := wallet.SendTransaction(rawTx); err != nil || node.sentRawTx == nil || node.sentRawTx.TxHash() != txHash {
		t.Fatalf("sent again: error %v", err)
	}
	check("sent again", false)

	// Coins that are not the driver's to lock stay as they are.
	node.sendRawErr, known = tErr, false
	if _, err := wallet.SendTransaction(rawTx); err == nil {
		t.Fatal("no error")
	}
	check("not our coins", false)
}
