//go:build !harness && !vspd

package mon

import (
	"encoding/json"
	"sync"
	"testing"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	walletjson "github.com/monetarium/monetarium-wallet/rpc/jsonrpc/types"
)

// TestMarkSubmittedDuringSync marks pending transactions submitted, and adds
// new ones, while the history sync copies them. Run with -race.
func TestMarkSubmittedDuringSync(t *testing.T) {
	wallet, node, shutdown := tNewWallet()
	defer shutdown()
	node.rawRes[methodSyncStatus], node.rawErr[methodSyncStatus] = json.Marshal(&walletjson.SyncStatusResult{
		Synced:               true,
		HeadersFetchProgress: 1,
	})

	db := btc.NewBadgerTxDB(t.TempDir(), tLogger)
	cm := dex.NewConnectionMaster(db)
	if err := cm.ConnectOnce(tCtx); err != nil {
		t.Fatalf("tx history db: %v", err)
	}
	defer cm.Disconnect()
	wallet.txHistoryDB.Store(db)

	for i := range 50 {
		hash := chainhash.Hash{byte(i), 1}
		wallet.addTxToHistory(&asset.WalletTransaction{ID: hash.String()}, &hash, false)
		next := chainhash.Hash{byte(i), 2}
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			wallet.markTxAsSubmitted(&hash)
		}()
		go func() { // a transaction sent while the sync runs
			defer wg.Done()
			wallet.addTxToHistory(&asset.WalletTransaction{ID: next.String()}, &next, false)
		}()
		go func() {
			defer wg.Done()
			wallet.syncTxHistory(tCtx, 1)
		}()
		wg.Wait()
	}
}
