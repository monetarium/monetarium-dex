//go:build !pgonline

package pg

import (
	"testing"

	"decred.org/dcrdex/dex/candles"
)

// TestEpochCaches checks that the epochs loaded at start after the stored
// candles go into every cache that does not hold them, from the epoch that ends
// on the bin boundary, also where two caches' stored candles end on the same
// boundary, and not into a cache whose stored candle holds them.
func TestEpochCaches(t *testing.T) {
	const epoch, fiveMins, hour = uint64(60_000), uint64(300_000), uint64(3_600_000)
	const boundary = 100 * hour
	// Stored candles: the last 5 minutes and the last hour before the
	// boundary, each ending with its last epoch.
	stored := func(binSize uint64) *candles.Cache {
		cache := candles.NewCache(candles.CacheSize, binSize)
		cache.Add(&candles.Candle{StartStamp: boundary - binSize, EndStamp: boundary - epoch, MatchVolume: 1})
		return cache
	}
	fiveMin, oneHour := stored(fiveMins), stored(hour)
	scs := epochCaches([]*candles.Cache{fiveMin, oneHour}, boundary+10*epoch)
	if len(scs) != 2 {
		t.Fatalf("%d caches to load epochs into, want 2", len(scs))
	}
	// The epoch that ends on the boundary is the first of the next bins, as
	// Cache.Add bins it, then one more.
	for _, end := range []uint64{boundary, boundary + epoch} {
		addEpochCandle(scs, &candles.Candle{StartStamp: end - epoch, EndStamp: end, MatchVolume: 10})
	}
	for _, cache := range []*candles.Cache{fiveMin, oneHour} {
		if n, last := len(cache.Candles), cache.Last(); n != 2 || last.MatchVolume != 20 {
			t.Fatalf("%d ms cache: %d candles, the last with volume %d; want 2, the last with 20", cache.BinSize, n, last.MatchVolume)
		}
	}

	// An hourly cache that starts an hour earlier takes the last epoch of the
	// 5-minute cache's stored candle, which the 5-minute cache already holds.
	fiveMin = stored(fiveMins)
	oneHour = candles.NewCache(candles.CacheSize, hour)
	oneHour.Add(&candles.Candle{StartStamp: boundary - 2*hour, EndStamp: boundary - hour - epoch})
	scs = epochCaches([]*candles.Cache{fiveMin, oneHour}, boundary+10*epoch)
	addEpochCandle(scs, &candles.Candle{StartStamp: boundary - 2*epoch, EndStamp: boundary - epoch, MatchVolume: 10})
	if n, vol := len(fiveMin.Candles), fiveMin.Last().MatchVolume; n != 1 || vol != 1 {
		t.Fatalf("5-minute cache given an epoch it holds: %d candles, the last with volume %d; want 1 with 1", n, vol)
	}
	if vol := oneHour.Last().MatchVolume; vol != 10 {
		t.Fatalf("hourly cache: volume %d, want 10", vol)
	}
}
