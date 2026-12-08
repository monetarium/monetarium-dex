// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package dex

import (
	"sync"

	"github.com/jrick/logrotate/rotator"
)

// LogFile is a rotating log file for package loggers that are set once per
// process but should only hold the file open while a user of it runs. Each
// Open needs a Close, and the file closes with the last one. Writes while it
// is closed are dropped, since the packages that log to it (neutrino,
// btcwallet) keep goroutines running after their wallet stops.
type LogFile struct {
	mtx   sync.Mutex
	r     *rotator.Rotator
	opens int
}

// Open opens the file name in dir, or counts one more user of the file
// already open.
func (f *LogFile) Open(dir, name string) error {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	if f.opens == 0 {
		r, err := LogRotator(dir, name)
		if err != nil {
			return err
		}
		f.r = r
	}
	f.opens++
	return nil
}

// Close closes the file when no other Open is outstanding. A Close with no
// Open outstanding does nothing.
func (f *LogFile) Close() error {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	if f.opens == 0 {
		return nil
	}
	f.opens--
	if f.opens > 0 {
		return nil
	}
	r := f.r
	f.r = nil
	return r.Close()
}

// Write writes p to the file, or drops it while the file is closed.
func (f *LogFile) Write(p []byte) (int, error) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	if f.r == nil {
		return len(p), nil
	}
	return f.r.Write(p)
}
