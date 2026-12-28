package btc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"decred.org/dcrdex/client/asset"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightninglabs/neutrino/headerfs"
	"go.etcd.io/bbolt"
)

// The chain service's files of headers, whose indexes are in neutrino.db.
const (
	headersFileName       = "block_headers.bin"
	filterHeadersFileName = "reg_filter_headers.bin"
)

// CheckSPVFiles is to be called before a native wallet's databases are opened.
// Opening a damaged one can panic in a goroutine of bbolt, or fault, either of
// which ends the program; here most such damage is an error. If another program
// holds a file, the error is asset.ErrWalletInUse, after the timeout.
func CheckSPVFiles(dir string, timeout time.Duration) error {
	if err := checkDB(filepath.Join(dir, wallet.WalletDBName), timeout, nil); err != nil {
		return err
	}
	// The chain service makes a new neutrino.db, but panics if there are headers
	// without the index of them in it, as a first start killed at the wrong moment
	// leaves them.
	neutrinoDB := filepath.Join(dir, neutrinoDBName)
	if fileSize(neutrinoDB) == 0 {
		if fileSize(filepath.Join(dir, headersFileName)) == 0 && fileSize(filepath.Join(dir, filterHeadersFileName)) == 0 {
			return nil
		}
		return fmt.Errorf("%s is missing or empty", neutrinoDBName)
	}
	return checkDB(neutrinoDB, timeout, func(tx *bbolt.Tx) error {
		return checkHeaderFiles(dir, tx.Bucket([]byte("header-index")))
	})
}

// checkHeaderFiles refuses files of headers that end before their index does, or
// block headers behind the filter headers. The chain service fails on them too,
// but leaves the files open, and on Windows an open file cannot be moved away to
// repair the wallet. A file may be longer than its index, as a header is written
// before its index is: the chain service cuts it to the index, so the heights of
// the two tips are compared, not the files.
func checkHeaderFiles(dir string, index *bbolt.Bucket) error {
	var blocks int64
	for _, f := range []struct {
		name, tip  string
		headerSize int64
	}{
		{headersFileName, "bitcoin", headerfs.BlockHeaderSize},
		{filterHeadersFileName, "regular", headerfs.RegularFilterHeaderSize},
	} {
		size := fileSize(filepath.Join(dir, f.name))
		if size == 0 {
			continue // the chain service starts it again from the genesis block
		}
		height, ok := indexedHeight(index, f.tip)
		if !ok {
			return fmt.Errorf("%s has no index in %s", f.name, neutrinoDBName)
		}
		if size/f.headerSize <= height {
			return fmt.Errorf("%s is damaged: cut short", f.name)
		}
		if f.name == headersFileName {
			blocks = height
		} else if height > blocks {
			return fmt.Errorf("%s is missing or behind %s", headersFileName, f.name)
		}
	}
	return nil
}

// indexedHeight is the height of the block whose hash the index has as the tip.
func indexedHeight(index *bbolt.Bucket, tip string) (int64, bool) {
	if index == nil {
		return 0, false
	}
	hash := index.Get([]byte(tip))
	if len(hash) != chainhash.HashSize {
		return 0, false
	}
	var height []byte
	if b := index.Bucket(hash[:2]); b != nil {
		height = b.Get(hash)
	}
	if height == nil {
		height = index.Get(hash) // where old versions wrote it
	}
	if len(height) != 4 {
		return 0, false
	}
	return int64(binary.BigEndian.Uint32(height)), true
}

// fileSize is zero for a missing file.
func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// guarded makes a panic of f an error. A file cut short, or on a failing disk,
// faults where it is mapped.
func guarded(path string, f func() error) (err error) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s is damaged: %v", filepath.Base(path), r)
		}
	}()
	return f()
}

// openDB opens a database to read it only. The caller makes sure it is not
// empty, or bbolt tries to initialize it.
func openDB(path string, timeout time.Duration) (db *bbolt.DB, err error) {
	err = guarded(path, func() (err error) {
		db, err = bbolt.Open(path, 0600, &bbolt.Options{ReadOnly: true, Timeout: timeout})
		return err
	})
	if errors.Is(err, bbolt.ErrTimeout) {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), asset.ErrWalletInUse)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", filepath.Base(path), err)
	}
	return db, nil
}

// checkDB visits every key of a database, then calls more, if not nil.
func checkDB(path string, timeout time.Duration, more func(*bbolt.Tx) error) error {
	if fileSize(path) == 0 {
		return fmt.Errorf("%s is missing or empty", filepath.Base(path))
	}
	db, err := openDB(path, timeout)
	if err != nil {
		return err
	}
	defer db.Close()

	var visit func(b *bbolt.Bucket) error
	visit = func(b *bbolt.Bucket) error {
		var last []byte
		return b.ForEach(func(k, v []byte) error {
			if last != nil && bytes.Compare(last, k) >= 0 {
				return fmt.Errorf("%s is damaged: keys out of order", filepath.Base(path))
			}
			last = k
			if v != nil {
				return nil
			}
			nested := b.Bucket(k)
			if nested == nil {
				return fmt.Errorf("%s is damaged: a bucket is not found by its key", filepath.Base(path))
			}
			return visit(nested)
		})
	}
	return guarded(path, func() error {
		return db.View(func(tx *bbolt.Tx) error {
			// If only free pages are cut off, all keys are there, but a write to
			// one of these pages ends the program.
			if fileSize(path) < tx.Size() {
				return fmt.Errorf("%s is damaged: cut short", filepath.Base(path))
			}
			if err := visit(tx.Cursor().Bucket()); err != nil || more == nil {
				return err
			}
			return more(tx)
		})
	})
}

// checkNotInUse gives asset.ErrWalletInUse if another program holds one of the
// wallet's databases. A damaged one can be held too.
func checkNotInUse(dir string) error {
	for _, name := range []string{wallet.WalletDBName, neutrinoDBName} {
		path := filepath.Join(dir, name)
		if fileSize(path) == 0 {
			continue
		}
		db, err := openDB(path, time.Second)
		if errors.Is(err, asset.ErrWalletInUse) {
			return err
		}
		if err == nil {
			db.Close()
		}
	}
	return nil
}
