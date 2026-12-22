//go:build !spvlive && !harness

package btc

import (
	"errors"
	"fmt"
	"sort"
	"testing"

	"decred.org/dcrdex/client/asset"
	dexbtc "decred.org/dcrdex/dex/networks/btc"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// tReservesWallet is a wallet with bond reserves, whose sends are checked
// against them.
type tReservesWallet struct {
	*intermediaryWallet
	node     *testData
	addr     btcutil.Address
	amounts  []uint64
	total    uint64
	reserves uint64
}

func newTReservesWallet(t *testing.T, segwit bool, walletType string, reserves uint64) *tReservesWallet {
	wallet, node, shutdown := tNewWallet(segwit, walletType)
	t.Cleanup(shutdown)
	node.signFunc = func(tx *wire.MsgTx) {
		signFunc(tx, 0, wallet.segwit)
	}
	node.changeAddr = btcAddr(segwit).String()
	wallet.SetBondReserves(reserves)
	return &tReservesWallet{intermediaryWallet: wallet, node: node, addr: btcAddr(segwit), reserves: reserves}
}

// setOutputs gives the wallet outputs of these amounts.
func (w *tReservesWallet) setOutputs(amounts ...uint64) {
	pkScript, _ := txscript.PayToAddrScript(w.addr)
	w.amounts, w.total, w.node.listUnspent = amounts, 0, nil
	for i, amt := range amounts {
		w.total += amt
		w.node.listUnspent = append(w.node.listUnspent, &ListUnspentResult{
			TxID:          tTxID,
			Vout:          uint32(i),
			Address:       w.addr.String(),
			Amount:        toBTC(amt),
			Confirmations: 1,
			ScriptPubKey:  pkScript,
			SafePtr:       boolPtr(true),
			Spendable:     true,
		})
	}
	w.node.getBalances = &GetBalancesResult{Mine: Balances{Trusted: toBTC(w.total)}}
}

// checkSend sends val and checks that the wallet keeps its reserves: the
// outputs not spent, and the change. It returns the number of inputs.
func (w *tReservesWallet) checkSend(t *testing.T, name string, send func(string, uint64, uint64) (asset.Coin, error), val, feeRate uint64) int {
	t.Helper()
	w.node.sentRawTx = nil
	if _, err := send(w.addr.String(), val, feeRate); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	kept := w.total
	for _, in := range w.node.sentRawTx.TxIn {
		kept -= w.amounts[in.PreviousOutPoint.Index]
	}
	for _, out := range w.node.sentRawTx.TxOut[1:] {
		kept += uint64(out.Value)
	}
	if kept < w.reserves {
		t.Fatalf("%s: wallet keeps %d of %d reserved", name, kept, w.reserves)
	}
	return len(w.node.sentRawTx.TxIn)
}

// TestSendAllAboveReserves checks that a wallet sends all that its Balance calls
// available with bond reserves held, and no more, and keeps its reserves: when
// the output that would pay the send alone leaves an excess too small for
// change, the send takes another input.
func TestSendAllAboveReserves(t *testing.T) {
	runRubric(t, testSendAllAboveReserves)
}

func testSendAllAboveReserves(t *testing.T, segwit bool, walletType string) {
	const feeRate, large, reserves = 10, uint64(50_000_000), uint64(30_000_000)
	w := newTReservesWallet(t, segwit, walletType, reserves)
	inputSize, outSize := uint64(dexbtc.RedeemP2PKHInputSize), uint64(dexbtc.P2PKHOutputSize)
	if segwit {
		inputSize, outSize = dexbtc.RedeemP2WPKHInputTotalSize, dexbtc.P2WPKHOutputSize
	}
	fees := func(inputs uint64) uint64 {
		return (dexbtc.MinimumTxOverhead + 2*outSize + inputs*inputSize) * feeRate
	}
	// The smallest change the tx keeps at feeRate.
	changeScript, _ := txscript.PayToAddrScript(w.addr)
	minChange := uint64(sort.Search(1e6, func(v int) bool {
		return !w.IsDust(wire.NewTxOut(int64(v), changeScript), max(feeRate, w.dustRate))
	}))

	for _, tt := range []struct {
		excess uint64 // how far the small output alone is short of the reserves
		inputs int    // how many inputs a withdraw of all available takes
	}{
		{0, 1},
		{1, 2},
		{minChange - 1, 2},
		{minChange, 1},
	} {
		w.setOutputs(reserves-tt.excess, large)
		bal, err := w.Balance()
		if err != nil {
			t.Fatal(err)
		}
		if bal.Available != w.total-reserves || bal.Available+tt.excess != large {
			t.Fatalf("available %d of %d with %d reserved", bal.Available, w.total, reserves)
		}
		// One input pays a send up to its fee, less what makes a dust excess
		// change; two pay it up to their fee.
		maxSend := bal.Available - fees(1)
		if tt.excess > 0 && tt.excess < minChange {
			maxSend = max(maxSend-(minChange-tt.excess), bal.Available-fees(2))
		}

		for _, s := range []struct {
			name string
			send func(string, uint64, uint64) (asset.Coin, error)
			max  uint64
		}{
			{"withdraw", w.Withdraw, bal.Available},
			{"send", w.Send, maxSend},
		} {
			name := fmt.Sprintf("excess %d: %s of all available", tt.excess, s.name)
			// The estimate prices the same pick, retry included.
			if fee, _, err := w.EstimateSendTxFee(w.addr.String(), s.max, feeRate, s.name == "withdraw", false); s.name == "withdraw" && (err != nil || fee != fees(uint64(tt.inputs))) {
				t.Fatalf("%s: estimate %d, error %v, want %d", name, fee, err, fees(uint64(tt.inputs)))
			}
			w.node.sentRawTx = nil
			if _, err := s.send(w.addr.String(), s.max+1, feeRate); !errors.Is(err, asset.ErrInsufficientBalance) || w.node.sentRawTx != nil {
				t.Fatalf("%s and one more: sent %v, error %v", name, w.node.sentRawTx != nil, err)
			}
			if n := w.checkSend(t, name, s.send, s.max, feeRate); s.name == "withdraw" && n != tt.inputs {
				t.Fatalf("%s took %d inputs, want %d", name, n, tt.inputs)
			}
			if got := uint64(w.node.sentRawTx.TxOut[0].Value); s.name == "withdraw" && got != s.max-fees(uint64(tt.inputs)) {
				t.Fatalf("%s: %d sent, want %d", name, got, s.max-fees(uint64(tt.inputs)))
			}
		}
		// More than the wallet holds is refused the same way.
		if _, err := w.Withdraw(w.addr.String(), w.total, feeRate); !errors.Is(err, asset.ErrInsufficientBalance) {
			t.Fatalf("excess %d: withdraw of the whole balance: %v", tt.excess, err)
		}
	}
}

// TestSendReservesDustRule checks that a send does not count change the
// network's dust rule drops toward the bond reserves, for a clone with a higher
// dust rate (LTC) and one with a constant limit (DOGE), in either input pick.
func TestSendReservesDustRule(t *testing.T) {
	const val, reserves = uint64(10_000_000), uint64(30_000_000)
	for _, tt := range []struct {
		name                string
		dustRate, dustLimit uint64
		feeRate             uint64
		dropped             uint64 // change at feeRate, dropped by the dust rule
	}{
		{"dust rate", 10, 0, 1, 2939},
		{"dust limit", 1, 1_000_000, 100, 999_999},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := newTReservesWallet(t, true, walletTypeRPC, reserves)
			w.dustRate, w.dustLimit = tt.dustRate, tt.dustLimit
			// One output pays val and leaves the smallest change the rule keeps.
			w.setOutputs(val+tt.dropped+1, reserves-tt.dropped-1)
			w.checkSend(t, "kept change", w.Withdraw, val, tt.feeRate)
			if outs := w.node.sentRawTx.TxOut; len(outs) != 2 || uint64(outs[1].Value) != tt.dropped+1 {
				t.Fatalf("kept change: %d outputs, the last of %d; want 2, change of %d", len(outs), outs[len(outs)-1].Value, tt.dropped+1)
			}
			// One leaves an excess that looks like change.
			w.setOutputs(val+tt.dropped, reserves-tt.dropped)
			w.checkSend(t, "first pick", w.Withdraw, val, tt.feeRate)
			// The first output leaves an excess of 1, the second one that looks
			// like change, and the third change.
			first, second := val+1, val+tt.dropped
			w.setOutputs(first, second, val+reserves-first-second)
			w.checkSend(t, "second pick", w.Withdraw, val, tt.feeRate)
		})
	}
}

// TestSendReservesLargerOutput checks that a send to an output larger than the
// change output counts only the change the tx makes toward the bond reserves.
func TestSendReservesLargerOutput(t *testing.T) {
	runRubric(t, testSendReservesLargerOutput)
}

func testSendReservesLargerOutput(t *testing.T, segwit bool, walletType string) {
	const feeRate, val, reserves, excess = 10, uint64(50_000_000), uint64(30_000_000), uint64(100_000)
	w := newTReservesWallet(t, segwit, walletType, reserves)
	p2wsh, err := btcutil.NewAddressWitnessScriptHash(make([]byte, 32), &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	inputSize, outSize := uint64(dexbtc.RedeemP2PKHInputSize), uint64(dexbtc.P2PKHOutputSize)
	if segwit {
		inputSize, outSize = dexbtc.RedeemP2WPKHInputTotalSize, dexbtc.P2WPKHOutputSize
	}
	// The large output pays val and leaves excess over a fee that prices the
	// destination as a change output; the 43-byte P2WSH output costs more.
	fee := (dexbtc.MinimumTxOverhead + 2*outSize + inputSize) * feeRate
	change := excess - (dexbtc.P2WSHOutputSize-outSize)*feeRate

	for _, s := range []struct {
		name     string
		send     func(string, uint64, uint64) (asset.Coin, error)
		subtract bool
		large    uint64
	}{
		{"send", w.Send, false, val + fee + excess},
		{"withdraw", w.Withdraw, true, val + excess},
	} {
		send := func(_ string, val, feeRate uint64) (asset.Coin, error) {
			return s.send(p2wsh.String(), val, feeRate)
		}
		w.setOutputs(reserves-change-1, s.large)
		name := s.name + ": change one short of the reserves"
		if _, _, err := w.EstimateSendTxFee(p2wsh.String(), val, feeRate, s.subtract, false); !errors.Is(err, asset.ErrInsufficientBalance) {
			t.Fatalf("%s: estimate error %v", name, err)
		}
		w.node.sentRawTx = nil
		if _, err := send("", val, feeRate); !errors.Is(err, asset.ErrInsufficientBalance) || w.node.sentRawTx != nil {
			t.Fatalf("%s: sent %v, error %v", name, w.node.sentRawTx != nil, err)
		}
		w.setOutputs(reserves-change, s.large)
		name = s.name + ": change that makes the reserves"
		est, _, err := w.EstimateSendTxFee(p2wsh.String(), val, feeRate, s.subtract, false)
		if err != nil {
			t.Fatalf("%s: estimate error %v", name, err)
		}
		if n := w.checkSend(t, name, send, val, feeRate); n != 1 {
			t.Fatalf("%s: %d inputs, want 1", name, n)
		}
		// A send pays the estimate; a withdraw takes it off the value sent.
		outs := w.node.sentRawTx.TxOut
		if paid := s.large - uint64(outs[0].Value) - uint64(outs[1].Value); !s.subtract && paid != est {
			t.Fatalf("%s: paid %d, estimated %d", name, paid, est)
		}
		if sent := uint64(outs[0].Value); s.subtract && sent != val-est {
			t.Fatalf("%s: sent %d, estimated fee %d", name, sent, est)
		}
	}
}
