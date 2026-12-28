//go:build !spvlive && !harness

package btc

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex/encode"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcwallet/wallet"
	"go.etcd.io/bbolt"
)

// newWalletFiles makes a wallet that was started once.
func newWalletFiles(t *testing.T, net *chaincfg.Params) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "wallet")
	if err := createSPVWallet([]byte("pass"), encode.RandomBytes(32), time.Now(), dir, tLogger, 0, 0, net); err != nil {
		t.Fatal(err)
	}
	if err := CheckSPVFiles(dir, time.Second); err != nil {
		t.Fatalf("a new wallet: %v", err)
	}
	w := openSPVWallet(dir, nil, net, tLogger)
	if _, err := w.Start(); err != nil {
		t.Fatal(err)
	}
	w.Stop()
	return dir
}

// updateDB changes a database as the wallet does.
func updateDB(t *testing.T, path string, f func(*bbolt.Tx) error) {
	t.Helper()
	db, err := bbolt.Open(path, 0600, &bbolt.Options{NoFreelistSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(f); err != nil {
		t.Fatal(err)
	}
}

func isBranchPage(page []byte) bool {
	return binary.LittleEndian.Uint16(page[8:]) == 1 // the flags after the page's id
}

func changeFile(t *testing.T, path string, f func([]byte) []byte) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, f(b), 0600); err != nil {
		t.Fatal(err)
	}
}

// TestDamagedWalletFiles checks that a wallet with a damaged database fails to
// start with an error, where opening it would end the program.
func TestDamagedWalletFiles(t *testing.T) {
	net := repairTestNet(t)
	sound := newWalletFiles(t, net)
	before, err := os.ReadFile(filepath.Join(sound, wallet.WalletDBName))
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckSPVFiles(sound, time.Second); err != nil {
		t.Fatalf("a sound wallet: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(sound, wallet.WalletDBName)); !bytes.Equal(after, before) {
		t.Fatal("the check changed the file")
	}
	for _, file := range []string{wallet.WalletDBName, neutrinoDBName} {
		for name, damage := range map[string]func(path string, size int64) error{
			"missing": func(path string, _ int64) error { return os.Remove(path) },
			"empty":   func(path string, _ int64) error { return os.Truncate(path, 0) },
			"half":    func(path string, size int64) error { return os.Truncate(path, size/2) },
			"overwritten": func(path string, size int64) error {
				f, err := os.OpenFile(path, os.O_RDWR, 0)
				if err != nil {
					return err
				}
				defer f.Close()
				metaPages := int64(2 * os.Getpagesize())
				b := make([]byte, size-metaPages)
				rand.Read(b)
				_, err = f.WriteAt(b, metaPages)
				return err
			},
		} {
			t.Run(file+" "+name, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "wallet")
				if err := copyDir(sound, dir); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, file)
				if err := damage(path, fileSize(path)); err != nil {
					t.Fatal(err)
				}
				if err := CheckSPVFiles(dir, time.Second); err == nil {
					t.Fatal("no error") // not started: it could end the test
				} else if errors.Is(err, asset.ErrWalletInUse) {
					t.Fatalf("damage taken for a wallet in use: %v", err)
				}
				if _, err := openSPVWallet(dir, nil, net, tLogger).Start(); err == nil {
					t.Fatal("started")
				}
			})
		}
	}
	// Each of these is refused for one reason only.
	three := func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucket([]byte("test"))
		for _, k := range []string{"test-k1", "test-k2", "test-k3"} {
			if err == nil {
				err = b.Put([]byte(k), []byte{1})
			}
		}
		return err
	}
	index := func(f func(*bbolt.Bucket) error) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			updateDB(t, filepath.Join(dir, neutrinoDBName), func(tx *bbolt.Tx) error {
				return f(tx.Bucket([]byte("header-index")))
			})
		}
	}
	remove := func(t *testing.T, dir, file string) {
		if err := os.Remove(filepath.Join(dir, file)); err != nil {
			t.Fatal(err)
		}
	}
	type damaged struct {
		name   string
		damage func(t *testing.T, dir string)
		ok     bool
	}
	tests := []damaged{
		{"many buckets, one not found by its key", func(t *testing.T, dir string) {
			path := filepath.Join(dir, wallet.WalletDBName)
			updateDB(t, path, func(tx *bbolt.Tx) error {
				b, err := tx.CreateBucket([]byte("test"))
				for i := 0; err == nil && i < 2000; i++ {
					_, err = b.CreateBucket(fmt.Appendf(nil, "test-%04d", i))
				}
				return err
			})
			changeFile(t, path, func(b []byte) []byte {
				for page := range slices.Chunk(b, os.Getpagesize()) {
					if i := bytes.LastIndex(page, []byte("test-")); i > 0 && isBranchPage(page) {
						copy(page[i:], "test-zzzz")
					}
				}
				return b
			})
		}, false},
		// A first start killed after it wrote a file's first header, before its
		// index.
		{"no index bitcoin", index(func(b *bbolt.Bucket) error { return b.Delete([]byte("bitcoin")) }), false},
		{"no index regular", index(func(b *bbolt.Bucket) error { return b.Delete([]byte("regular")) }), false},
		{"index cut short bitcoin", index(func(b *bbolt.Bucket) error { return b.Put([]byte("bitcoin"), []byte{1}) }), false},
		{"index cut short regular", index(func(b *bbolt.Bucket) error { return b.Put([]byte("regular"), []byte{1}) }), false},
		{"no indexes", func(t *testing.T, dir string) {
			updateDB(t, filepath.Join(dir, neutrinoDBName), func(tx *bbolt.Tx) error {
				return tx.DeleteBucket([]byte("header-index"))
			})
		}, false},
		{"block headers only, no neutrino.db", func(t *testing.T, dir string) {
			remove(t, dir, neutrinoDBName)
			remove(t, dir, filterHeadersFileName)
		}, false},
		// A first start killed before it wrote the first filter header. The next one
		// goes on.
		{"no filter headers yet", func(t *testing.T, dir string) {
			index(func(b *bbolt.Bucket) error { return b.Delete([]byte("regular")) })(t, dir)
			if err := os.Truncate(filepath.Join(dir, filterHeadersFileName), 0); err != nil {
				t.Fatal(err)
			}
		}, true},
	}
	for _, file := range []string{wallet.WalletDBName, neutrinoDBName} {
		for name, key := range map[string]string{"keys out of order": "test-k9", "equal keys": "test-k2"} {
			tests = append(tests, damaged{file + " " + name, func(t *testing.T, dir string) {
				path := filepath.Join(dir, file)
				updateDB(t, path, three)
				changeFile(t, path, func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("test-k1"), []byte(key)) })
			}, false})
		}
		tests = append(tests, damaged{file + " without its first pages", func(t *testing.T, dir string) {
			changeFile(t, filepath.Join(dir, file), func(b []byte) []byte {
				clear(b[:2*os.Getpagesize()])
				return b
			})
		}, false}, damaged{file + " only free pages cut off", func(t *testing.T, dir string) {
			path := filepath.Join(dir, file)
			big, size := []byte("big"), int64(0)
			updateDB(t, path, func(tx *bbolt.Tx) error {
				b, err := tx.CreateBucket(big)
				if err != nil {
					return err
				}
				return b.Put(big, make([]byte, 1<<20))
			})
			// The last pages the file has are now free.
			updateDB(t, path, func(tx *bbolt.Tx) error { return tx.DeleteBucket(big) })
			updateDB(t, path, func(tx *bbolt.Tx) error { size = tx.Size(); return nil })
			if err := CheckSPVFiles(dir, time.Second); err != nil {
				t.Fatalf("not cut yet: %v", err)
			}
			if err := os.Truncate(path, size-1); err != nil {
				t.Fatal(err)
			}
		}, false}, damaged{file + " page outside the file", func(t *testing.T, dir string) {
			path := filepath.Join(dir, file)
			updateDB(t, path, func(tx *bbolt.Tx) error {
				b, err := tx.CreateBucket([]byte("test"))
				for i := 0; err == nil && i < 2000; i++ {
					err = b.Put(fmt.Appendf(nil, "test-%04d", i), []byte{1})
				}
				return err
			})
			changeFile(t, path, func(b []byte) []byte {
				for page := range slices.Chunk(b, os.Getpagesize()) {
					if bytes.Contains(page, []byte("test-")) && isBranchPage(page) {
						page[16+8+2] ^= 0x10 // in the id of the first page below it
					}
				}
				return b
			})
		}, false})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "wallet")
			if err := copyDir(sound, dir); err != nil {
				t.Fatal(err)
			}
			tt.damage(t, dir)
			if err := CheckSPVFiles(dir, time.Second); (err == nil) != tt.ok {
				t.Fatalf("error %v", err)
			}
			if !tt.ok {
				return
			}
			w := openSPVWallet(dir, nil, net, tLogger)
			if _, err := w.Start(); err != nil {
				t.Fatal(err)
			}
			w.Stop()
		})
	}
	// With no headers yet the chain service makes a new neutrino.db. A move of the
	// files that stops halfway leaves the filter headers without it.
	for _, tt := range []struct {
		remove string
		ok     bool
	}{{neutrinoDBName, false}, {headersFileName, false}, {filterHeadersFileName, true}} {
		if err := os.Remove(filepath.Join(sound, tt.remove)); err != nil {
			t.Fatal(err)
		}
		if err := CheckSPVFiles(sound, time.Second); (err == nil) != tt.ok {
			t.Fatalf("after the removal of %s: %v", tt.remove, err)
		}
	}
	w := openSPVWallet(sound, nil, net, tLogger)
	if _, err := w.Start(); err != nil {
		t.Fatalf("no chain data yet: %v", err)
	}
	w.Stop()
}

// TestWalletFilesInUse checks that files held by another program are told from
// damaged ones, and are not moved.
func TestWalletFilesInUse(t *testing.T) {
	net := repairTestNet(t)
	for _, file := range []string{wallet.WalletDBName, neutrinoDBName} {
		t.Run(file, func(t *testing.T) {
			dir, backup := newWalletFiles(t, net), t.TempDir()
			held, err := bbolt.Open(filepath.Join(dir, file), 0600, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			if err := CheckSPVFiles(dir, 100*time.Millisecond); !errors.Is(err, asset.ErrWalletInUse) {
				t.Fatalf("the check: %v", err)
			}
			w := &spvWallet{dir: dir, chainParams: net}
			if err := w.moveWalletData(backup); !errors.Is(err, asset.ErrWalletInUse) {
				t.Fatalf("the move: %v", err)
			}
			if fileSize(filepath.Join(dir, file)) == 0 {
				t.Fatal("the file was moved")
			}
			// A start waits for a program that is about to close the file.
			time.AfterFunc(time.Second, func() { held.Close() })
			started := openSPVWallet(dir, nil, net, tLogger)
			if _, err := started.Start(); err != nil {
				t.Fatalf("held for a second: %v", err)
			}
			started.Stop()
			if err := w.moveWalletData(backup); err != nil {
				t.Fatalf("the move of a file no longer in use: %v", err)
			}
		})
	}
}

// TestMoveMissingWalletData checks that a wallet whose folder or log folder is
// gone can be moved, so that it can be made again.
func TestMoveMissingWalletData(t *testing.T) {
	net := repairTestNet(t)
	for _, gone := range []string{".", logDirName, neutrinoDBName} {
		dir, backup := newWalletFiles(t, net), t.TempDir()
		if err := os.RemoveAll(filepath.Join(dir, gone)); err != nil {
			t.Fatal(err)
		}
		w := &spvWallet{dir: dir, chainParams: net}
		if err := w.moveWalletData(backup); err != nil {
			t.Errorf("without %q: %v", gone, err)
		}
		if made, _ := filepath.Glob(filepath.Join(backup, net.Name, "*", gone)); gone == neutrinoDBName && len(made) != 0 {
			t.Errorf("without %q: the backup has one", gone)
		}
		if fileSize(filepath.Join(dir, wallet.WalletDBName)) != 0 {
			t.Errorf("without %q: wallet.db was not moved", gone)
		}
	}
	// Files that cannot be copied or listed are not taken for missing ones.
	dir := newWalletFiles(t, net)
	w := &spvWallet{dir: dir, chainParams: net}
	logs := filepath.Join(dir, logDirName)
	if err := os.RemoveAll(logs); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logs, []byte{1}, 0600); err != nil { // cannot be read as a folder
		t.Fatal(err)
	}
	if err := w.moveWalletData(t.TempDir()); err == nil {
		t.Error("no error of logs that cannot be copied")
	}
	if err := os.Remove(logs); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return // no folder without read permission
	}
	if err := os.Chmod(dir, 0300); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	if err := w.moveWalletData(t.TempDir()); err == nil {
		t.Error("no error of a folder that cannot be listed")
	}
}

// TestMoveTwice checks that a second move right after the first, as of a wallet
// whose creation failed, leaves the first backup as it is.
func TestMoveTwice(t *testing.T) {
	net, backup := repairTestNet(t), t.TempDir()
	w := &spvWallet{dir: newWalletFiles(t, net), chainParams: net}
	const moves = 5 // more than one of them within a second
	for range moves {
		if err := os.WriteFile(filepath.Join(w.dir, wallet.WalletDBName), []byte{1}, 0600); err != nil {
			t.Fatal(err)
		}
		if err := w.moveWalletData(backup); err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(filepath.Join(backup, net.Name, "*", wallet.WalletDBName))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != moves {
		t.Fatalf("%d backups of wallet.db, want %d", len(files), moves)
	}
}

// TestUnreadableRecycledAddrs checks that a wallet loads without its file of
// addresses to use again.
func TestUnreadableRecycledAddrs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recycled-addrs.txt")
	if err := os.Mkdir(path, 0700); err != nil { // cannot be read as a file
		t.Fatal(err)
	}
	ar, err := NewAddressRecycler(path, tLogger)
	if err != nil {
		t.Fatal(err)
	}
	if len(ar.addrs) != 0 {
		t.Fatalf("addresses %v", ar.addrs)
	}
}
