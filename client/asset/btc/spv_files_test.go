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
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightninglabs/neutrino"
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

// openCount is how often this process has the file open.
func openCount(t *testing.T, path string) (n int) {
	t.Helper()
	want, err := os.Stat(path)
	if err != nil {
		return 0
	}
	for fd := range 256 {
		name := fmt.Sprintf("/dev/fd/%d", fd)
		if fi, err := os.Stat(name); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		f, err := os.Open(name) // macOS gives the file's own identity only so
		if err != nil {
			continue
		}
		if fi, err := f.Stat(); err == nil && os.SameFile(fi, want) {
			n++
		}
		f.Close()
	}
	return n
}

// TestShortHeaderFiles checks that files of headers with which the chain service
// fails are refused before it opens them, as it leaves them open, and that those
// it can start with are not refused.
func TestShortHeaderFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cannot list the open files")
	}
	const tip, block, filter = 10, 80, 32
	net := repairTestNet(t)
	sound := newWalletFiles(t, net)
	writeChain(t, sound, net, tip)

	type change func(t *testing.T, dir string)
	resize := func(file string, size int64) change {
		return func(t *testing.T, dir string) {
			if err := os.Truncate(filepath.Join(dir, file), size); err != nil {
				t.Fatal(err)
			}
		}
	}
	remove := func(file string) change {
		return func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, file)); err != nil {
				t.Fatal(err)
			}
		}
	}
	index := func(f func(*bbolt.Bucket) error) change {
		return func(t *testing.T, dir string) {
			updateDB(t, filepath.Join(dir, neutrinoDBName), func(tx *bbolt.Tx) error {
				return f(tx.Bucket([]byte("header-index")))
			})
		}
	}
	// The index of the file goes back to the genesis block.
	toGenesis := func(key string) change {
		return index(func(b *bbolt.Bucket) error { return b.Put([]byte(key), net.GenesisHash[:]) })
	}
	tipEntry := func(f func(root, b *bbolt.Bucket, hash []byte) error) change {
		return index(func(root *bbolt.Bucket) error {
			hash := bytes.Clone(root.Get([]byte("bitcoin")))
			return f(root, root.Bucket(hash[:2]), hash)
		})
	}
	// Old versions wrote the heights to the index itself, not to buckets in it.
	oldIndex := tipEntry(func(root, b *bbolt.Bucket, hash []byte) error {
		height := bytes.Clone(b.Get(hash))
		if err := b.Delete(hash); err != nil {
			return err
		}
		return root.Put(hash, height)
	})
	noNewIndex := index(func(root *bbolt.Bucket) error {
		return root.DeleteBucket(root.Get([]byte("bitcoin"))[:2])
	})
	for _, tt := range []struct {
		name    string
		changes []change
		ok      bool
	}{
		{"sound", nil, true},
		// A program stopped between a write to a file and one to its index: a new
		// header leaves the file longer, a reorg leaves it shorter.
		{"block headers one longer", []change{resize(headersFileName, (tip+2)*block)}, true},
		{"filter headers one longer", []change{resize(filterHeadersFileName, (tip+2)*filter)}, true},
		{"block headers one shorter", []change{resize(headersFileName, tip*block)}, false},
		{"filter headers one shorter", []change{resize(filterHeadersFileName, tip*filter)}, false},

		{"part of a block header more", []change{resize(headersFileName, (tip+1)*block+1)}, true},
		{"part of a filter header more", []change{resize(filterHeadersFileName, (tip+1)*filter+1)}, true},
		{"part of the last block header", []change{resize(headersFileName, (tip+1)*block-1)}, false},
		{"part of the last filter header", []change{resize(filterHeadersFileName, (tip+1)*filter-1)}, false},
		{"part of the first block header", []change{resize(headersFileName, 1), remove(filterHeadersFileName)}, false},
		{"part of the first filter header", []change{resize(filterHeadersFileName, 1)}, false},

		// Filter headers are fetched again; block headers only if there are no
		// filter headers for them.
		{"no filter headers", []change{remove(filterHeadersFileName)}, true},
		{"no block headers", []change{remove(headersFileName)}, false},
		{"neither", []change{remove(headersFileName), remove(filterHeadersFileName)}, true},
		{"no block headers, first filter header", []change{
			remove(headersFileName), resize(filterHeadersFileName, filter), toGenesis("regular"),
		}, true},
		{"filter headers behind", []change{resize(filterHeadersFileName, filter), toGenesis("regular")}, true},
		// The chain service makes these of a wallet with no block headers.
		{"block headers started again", []change{resize(headersFileName, block), toGenesis("bitcoin")}, false},
		{"index of block headers behind", []change{toGenesis("bitcoin")}, false},

		{"index of block headers one behind", []change{index(func(b *bbolt.Bucket) error {
			hash := bytes.Repeat([]byte{1}, 32)
			if err := b.Put(hash, []byte{0, 0, 0, tip - 1}); err != nil {
				return err
			}
			return b.Put([]byte("bitcoin"), hash)
		})}, false},

		{"tip in the index of an old version", []change{oldIndex}, true},
		{"index of an old version", []change{oldIndex, noNewIndex}, true},
		{"index of an old version, block headers one shorter", []change{
			oldIndex, noNewIndex, resize(headersFileName, tip*block),
		}, false},
		{"height too high", []change{tipEntry(func(_, b *bbolt.Bucket, hash []byte) error {
			return b.Put(hash, []byte{0x80, 0, 0, 0})
		})}, false},
		{"tip without a height", []change{tipEntry(func(_, b *bbolt.Bucket, hash []byte) error { return b.Delete(hash) })}, false},
		{"height cut short", []change{tipEntry(func(_, b *bbolt.Bucket, hash []byte) error { return b.Put(hash, []byte{0}) })}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "wallet")
			if err := copyDir(sound, dir); err != nil {
				t.Fatal(err)
			}
			for _, change := range tt.changes {
				change(t, dir)
			}
			// The chain service without the check, to see that both agree.
			unchecked := filepath.Join(t.TempDir(), "wallet")
			if err := copyDir(dir, unchecked); err != nil {
				t.Fatal(err)
			}
			if err := startChainService(t, unchecked, net); (err == nil) != tt.ok {
				t.Errorf("the chain service: %v", err)
			}
			if err := CheckSPVFiles(dir, time.Second); (err == nil) != tt.ok {
				t.Errorf("error %v", err)
			}
			w := openSPVWallet(dir, nil, net, tLogger)
			if _, err := w.Start(); (err == nil) != tt.ok {
				t.Errorf("start: %v", err)
			} else if err == nil {
				w.Stop()
			}
			for _, file := range []string{headersFileName, filterHeadersFileName} {
				path := filepath.Join(dir, file)
				if n := openCount(t, path); n != 0 {
					t.Errorf("%s is open %d times", file, n)
				}
				if fileSize(path) == 0 {
					continue
				}
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				if n := openCount(t, path); n != 1 {
					t.Errorf("%s, opened by the test, counts %d times", file, n)
				}
				f.Close()
			}
		})
	}
}

// startChainService gives the error of a chain service with the wallet's files.
func startChainService(t *testing.T, dir string, net *chaincfg.Params) (err error) {
	t.Helper()
	db, err := walletdb.Open("bdb", filepath.Join(dir, neutrinoDBName), true, dbTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	cl, err := neutrino.NewChainService(neutrino.Config{DataDir: dir, Database: db, ChainParams: *net})
	if err != nil {
		return err
	}
	// Not Stop, which hangs on a service that was not started.
	return CloseHeaderFiles(cl.BlockHeaders, cl.RegFilterHeaders)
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
