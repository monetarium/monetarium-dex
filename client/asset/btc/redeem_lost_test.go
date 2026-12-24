//go:build !spvlive && !harness

package btc

import (
	"bytes"
	"encoding/hex"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
)

// TestConfirmLostRedeem checks that a redeem the wallet does not know is sent
// again while the contract is unspent, and that an SPV wallet does not report it
// as confirmed unless the contract is known to be spent.
func TestConfirmLostRedeem(t *testing.T) {
	runRubric(t, testConfirmLostRedeem)
}

func testConfirmLostRedeem(t *testing.T, segwit bool, walletType string) {
	const tipHeight = 40
	blockAge := func(h int64) time.Duration { return time.Duration(tipHeight-h) * 4 * time.Hour }
	const month = 30 * 24 * time.Hour

	for _, tt := range []struct {
		name           string
		contractHeight int64
		lockTime       time.Duration // from now
		spent          bool
		noAudit        bool
		wantSent       bool
		wantErr        bool
	}{
		{name: "mined 5 days ago", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10), wantSent: true},
		{name: "mined 2 days ago, late lock time", contractHeight: 28, lockTime: month, wantSent: true},
		// A full node knows the output, an SPV scan starts too late for it.
		{name: "mined 5 days ago, late lock time", contractHeight: 10, lockTime: month,
			wantSent: walletType == walletTypeRPC, wantErr: walletType == walletTypeSPV},
		{name: "contract spent", contractHeight: 10, lockTime: 20*time.Hour - blockAge(10), spent: true},
		{name: "no audit since a restart", contractHeight: 10, noAudit: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wallet, node, shutdown := tNewWallet(segwit, walletType)
			shutdown() // no block watcher

			secret, _, pkScript, contract, addr, _, lockTime := makeSwapContract(segwit, tt.lockTime)
			contractTx := makeRawTx([]dex.Bytes{pkScript}, []*wire.TxIn{dummyInput()})
			contractTx.TxOut[0].Value = 5e8
			contractHash := contractTx.TxHash()
			for h := int64(1); h <= tipHeight; h++ {
				tx := dummyTx()
				switch {
				case h == tt.contractHeight:
					tx = contractTx
				case h == tipHeight && tt.spent:
					tx = makeRawTx([]dex.Bytes{randBytes(22)}, []*wire.TxIn{wire.NewTxIn(wire.NewOutPoint(&contractHash, 0), nil, nil)})
					node.txOutRes = nil
				}
				blockHash, block := node.addRawTx(h, tx)
				block.Header.Timestamp = time.Now().Add(-blockAge(h))
				node.getCFilterScripts[*blockHash] = [][]byte{pkScript}
			}

			privBytes, _ := hex.DecodeString("b07209eec1a8fb6cfe5cb6ace36567406971a75c330db7101fb21bc679bc5330")
			privKey, _ := btcec.PrivKeyFromBytes(privBytes)
			node.privKeyForAddr, _ = btcutil.NewWIF(privKey, &chaincfg.MainNetParams, true)
			node.newAddress = tP2PKHAddr
			if segwit {
				node.newAddress = tP2WPKHAddr
			}

			redemption := &asset.Redemption{Secret: secret}
			if !tt.noAudit {
				redemption.Spends = &asset.AuditInfo{
					Coin:       NewOutput(&contractHash, 0, 5e8),
					Contract:   contract,
					Recipient:  addr.String(),
					Expiration: lockTime,
				}
			}
			lostID := ToCoinID(tTxHash, 0)
			st, err := wallet.ConfirmRedemption(lostID, redemption, 0)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error %v, status %+v", err, st)
			}
			if sent := node.sentRawTx != nil; sent != tt.wantSent {
				t.Fatalf("sent again: %t, status %+v", sent, st)
			}
			if tt.wantSent && (node.sentRawTx.TxIn[0].PreviousOutPoint.Hash != contractHash || bytes.Equal(st.CoinID, lostID) || st.Confs != 0) {
				t.Fatalf("sent a transaction that spends %v, status %+v", node.sentRawTx.TxIn[0].PreviousOutPoint, st)
			}
			if tt.spent && st.Confs != st.Req {
				t.Fatalf("%d of %d confirmations", st.Confs, st.Req)
			}
		})
	}
}
