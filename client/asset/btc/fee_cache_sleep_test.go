//go:build !spvlive && !harness

package btc

import (
	"context"
	"testing"
	"time"
	"unsafe"

	"decred.org/dcrdex/dex"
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

// TestFeeRateCacheWallClock checks that the cached fee rate and the cached error
// age while the computer sleeps, and that a clock set back does not keep them.
func TestFeeRateCacheWallClock(t *testing.T) {
	const oldRate, newRate = 1, 2
	for _, tt := range []struct {
		name       string
		stamp      func(shelfLife time.Duration) time.Time
		wantCached bool
	}{
		{name: "just now", stamp: func(time.Duration) time.Time { return time.Now() }, wantCached: true},
		{name: "a second short of too old", stamp: func(d time.Duration) time.Time { return time.Now().Add(time.Second - d) }, wantCached: true},
		{name: "slept", stamp: func(d time.Duration) time.Time { return tSleptStamp(t, d) }},
		{name: "clock set back", stamp: func(time.Duration) time.Time { return time.Now().Add(time.Hour).Round(0) }},
	} {
		var calls int
		c := &feeRateCache{
			f:          func(context.Context, dex.Network) (uint64, error) { calls++; return newRate, nil },
			lastRate:   oldRate,
			fetchStamp: tt.stamp(5 * time.Minute),
		}
		wantRate, wantCalls := uint64(newRate), 1
		if tt.wantCached {
			wantRate, wantCalls = oldRate, 0
		}
		if rate, err := c.rate(context.Background(), dex.Mainnet); rate != wantRate || err != nil || calls != wantCalls {
			t.Errorf("%s: rate %d, error %v after %d requests, want rate %d after %d", tt.name, rate, err, calls, wantRate, wantCalls)
		}

		calls = 0
		c.fetchStamp, c.errorStamp, c.lastError = time.Time{}, tt.stamp(time.Minute), tErr
		if _, err := c.rate(context.Background(), dex.Mainnet); (err != nil) != tt.wantCached || calls != wantCalls {
			t.Errorf("%s: error %v after %d requests, want the cached error = %v after %d", tt.name, err, calls, tt.wantCached, wantCalls)
		}
	}
}
