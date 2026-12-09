// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package dex

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLogFile(t *testing.T) {
	const name = "test.log"
	dir1, dir2 := t.TempDir(), t.TempDir()
	size := func(dir string) int64 {
		t.Helper()
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	write := func(f *LogFile) {
		t.Helper()
		if n, err := f.Write([]byte("line\n")); n != 5 || err != nil {
			t.Fatalf("Write: %d, %v", n, err)
		}
	}

	var f LogFile
	// A failed Open counts no user, so the next Open opens its file.
	notDir := filepath.Join(dir1, "file")
	if err := os.WriteFile(notDir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.Open(filepath.Join(notDir, "logs"), name); err == nil {
		t.Fatal("Open under a file succeeded")
	}
	// Two users: the file stays open until both close it.
	if err := f.Open(dir1, name); err != nil {
		t.Fatal(err)
	}
	if err := f.Open(dir2, name); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	write(&f)
	if size(dir1) != 5 {
		t.Fatalf("log after one of two closes: %d bytes, want 5", size(dir1))
	}
	if _, err := os.Stat(filepath.Join(dir2, name)); !os.IsNotExist(err) {
		t.Fatalf("second Open opened a file in its own dir: %v", err)
	}

	// A writer that outlives its user, as neutrino's and btcwallet's
	// goroutines do, writes across the last Close.
	// It writes at least once before it can see stop, and nothing orders
	// those writes with Close but the LogFile's own mutex.
	stop, started, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		close(started)
		for {
			f.Write([]byte("stray\n"))
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	<-started
	r := f.r
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// A second close of the rotator reports whether the first one released
	// the file: an open handle is what blocks a folder rename on Windows.
	if err := r.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("log file still open after the last Close: %v", err)
	}
	closed := size(dir1)
	write(&f)
	close(stop)
	<-done
	if size(dir1) != closed {
		t.Fatalf("log grew after Close: %d bytes, then %d", closed, size(dir1))
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close with no Open outstanding: %v", err)
	}

	// Opened again, it writes to the new dir.
	if err := f.Open(dir2, name); err != nil {
		t.Fatal(err)
	}
	write(&f)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if size(dir2) != 5 || size(dir1) != closed {
		t.Fatalf("reopened log: %d bytes in the new dir, want 5; old dir %d, want %d", size(dir2), size(dir1), closed)
	}
}
