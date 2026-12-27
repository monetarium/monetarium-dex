//go:build !harness && !vspd

package mon

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"unsafe"
)

// tSleptStamp is the time of now as it reads after a sleep of d that the
// monotonic clock did not count: d ago by the wall clock, just now by the other.
func tSleptStamp(t *testing.T, d time.Duration) time.Time {
	t.Helper()
	stamp := time.Now().Add(-d)
	// The layout of a time.Time with a monotonic reading, which ext holds.
	(*struct {
		wall uint64
		ext  int64
		loc  *time.Location
	})(unsafe.Pointer(&stamp)).ext += int64(d)
	if mono, wall := time.Since(stamp), time.Since(stamp.Round(0)); mono > d/2 || wall < d {
		t.Fatalf("stamp %v old by the monotonic clock and %v by the wall clock, want 0 and %v", mono, wall, d)
	}
	return stamp
}

// TestOracleFeeWallClock checks that the oracle's fee rate ages while the
// computer sleeps, and that a clock set back does not keep it.
func TestOracleFeeWallClock(t *testing.T) {
	const oldRate, newRate = 30, 20
	var calls int
	oracle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprintf(w, `{%q:0.0002}`, r.URL.Query().Get("nbBlocks"))
	}))
	defer oracle.Close()
	seam := tSPVSignSeam(t, newTSigner(t))
	defer seam.shutdown()
	seam.w.feeOracleURL = oracle.URL + "/?nbBlocks=%d"
	seam.w.config().apiFeeFallback = true

	for _, tt := range []struct {
		name       string
		stamp      time.Time
		wantCached bool
	}{
		{"just now", time.Now(), true},
		{"a second short of too old", time.Now().Add(time.Second - freshFeeAge), true},
		{"slept", tSleptStamp(t, freshFeeAge), false},
		{"clock set back", time.Now().Add(time.Hour).Round(0), false},
	} {
		calls = 0
		seam.w.oracleFees[2] = feeStamped{oldRate, tt.stamp}
		wantRate, wantCalls := uint64(newRate), 1
		if tt.wantCached {
			wantRate, wantCalls = oldRate, 0
		}
		if rate := seam.w.FeeRate(); rate != wantRate || calls != wantCalls {
			t.Errorf("%s: rate %d after %d requests, want %d after %d", tt.name, rate, calls, wantRate, wantCalls)
		}
	}

	// A caller that waited for another one's request takes its rate, though the
	// stamp is later than its own start.
	calls = 0
	seam.w.oracleFeesMtx.Lock()
	rate := make(chan uint64)
	go func() { rate <- seam.w.FeeRate() }()
	time.Sleep(100 * time.Millisecond) // it waits for the lock
	seam.w.oracleFees[2] = feeStamped{oldRate, time.Now()}
	seam.w.oracleFeesMtx.Unlock()
	if rate := <-rate; rate != oldRate || calls != 0 {
		t.Errorf("after a wait: rate %d after %d requests, want %d after 0", rate, calls, oldRate)
	}
}
