package bolt

import (
	"os"
	"testing"
	"time"

	"decred.org/dcrdex/client/db"
	dbtest "decred.org/dcrdex/client/db/test"
	"decred.org/dcrdex/dex/encode"
	"go.etcd.io/bbolt"
)

// freeSpace fills the DB and frees half of it: the free space makes the DB
// compact itself when it stops, and what is left makes the copy last for many
// stores.
func freeSpace(t *testing.T, boltDB *BoltDB) {
	t.Helper()
	filler, dropped := []byte("filler"), []byte("dropped")
	if err := boltDB.Update(func(tx *bbolt.Tx) error {
		for _, name := range [][]byte{filler, dropped} {
			bkt, err := tx.CreateBucket(name)
			if err != nil {
				return err
			}
			for i := range 32 {
				if err := bkt.Put([]byte{byte(i)}, make([]byte, 1<<17)); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("error filling the DB: %v", err)
	}
	if err := boltDB.Update(func(tx *bbolt.Tx) error { return tx.DeleteBucket(dropped) }); err != nil {
		t.Fatalf("error freeing space: %v", err)
	}
}

// TestStopKeepsStoredBonds stores bonds while the DB stops and compacts itself:
// every bond AddBond took without an error must be in the DB when it is opened
// again.
func TestStopKeepsStoredBonds(t *testing.T) {
	boltDB, shutdown := newTestDB(t)
	acct := dbtest.RandomAccountInfo()
	if err := boltDB.CreateAccount(acct); err != nil {
		t.Fatalf("CreateAccount error: %v", err)
	}

	freeSpace(t, boltDB)
	path := boltDB.Path()
	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat error: %v", err)
	}

	first, stored := make(chan struct{}), make(chan []*db.Bond, 1)
	go func() {
		var bonds []*db.Bond
		for {
			bond := &db.Bond{AssetID: 42, CoinID: encode.Uint32Bytes(uint32(len(bonds)))}
			if err := boltDB.AddBond(acct.Host, bond); err != nil {
				stored <- bonds
				return
			}
			if bonds = append(bonds, bond); len(bonds) == 1 {
				close(first)
			}
		}
	}()
	select {
	case <-first:
	case <-stored:
		t.Fatal("the first bond is not stored")
	}
	shutdown()
	bonds := <-stored

	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat error: %v", err)
	}
	if after.Size() >= before.Size() {
		t.Fatalf("the DB was not compacted: %d bytes before the stop, %d after", before.Size(), after.Size())
	}

	reopened, err := NewDB(path, tLogger)
	if err != nil {
		t.Fatalf("error opening the DB again: %v", err)
	}
	defer reopened.(*BoltDB).Close()
	reAcct, err := reopened.Account(acct.Host)
	if err != nil {
		t.Fatalf("Account error: %v", err)
	}
	if len(reAcct.Bonds) != len(bonds) {
		t.Fatalf("%d bonds stored without an error, %d in the DB after the stop", len(bonds), len(reAcct.Bonds))
	}
}

// TestStopKeepsStoreInProgress stops the DB while a store is in progress: once
// the store returns without an error, it must be in the DB when it is opened
// again.
func TestStopKeepsStoreInProgress(t *testing.T) {
	// A backup would come before the copy, and may take longer than the store.
	boltDB, shutdown := newTestDB(t, Opts{BackupOnShutdown: false})
	freeSpace(t, boltDB)
	name := []byte("in progress")
	begun, stored := make(chan struct{}), make(chan error, 1)
	go func() {
		stored <- boltDB.Update(func(tx *bbolt.Tx) error {
			close(begun)
			time.Sleep(500 * time.Millisecond) // time for a stop that does not wait to make its copy
			_, err := tx.CreateBucket(name)
			return err
		})
	}()
	<-begun
	path := boltDB.Path()
	shutdown()
	if err := <-stored; err != nil {
		t.Fatalf("store error: %v", err)
	}

	reopened, err := NewDB(path, tLogger)
	if err != nil {
		t.Fatalf("error opening the DB again: %v", err)
	}
	defer reopened.(*BoltDB).Close()
	if err := reopened.(*BoltDB).View(func(tx *bbolt.Tx) error {
		if tx.Bucket(name) == nil {
			t.Error("stored without an error, but not in the DB after the stop")
		}
		return nil
	}); err != nil {
		t.Fatalf("View error: %v", err)
	}
}
