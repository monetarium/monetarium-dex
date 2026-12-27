//go:build !harness && !botlive

package core

import (
	"testing"
	"time"
	"unsafe"
)

// TestRedeemFeeSuggestionAge checks that the cached fee rate for redeems ages
// while the computer sleeps, and that a clock set back does not keep it.
func TestRedeemFeeSuggestionAge(t *testing.T) {
	const oldRate, newRate = 1, 2
	// A stamp from before a sleep that the monotonic clock did not count: old by
	// the wall clock, just now by the other.
	slept := time.Now().Add(-freshRedeemFeeAge)
	// The layout of a time.Time with a monotonic reading, which ext holds.
	(*struct {
		wall uint64
		ext  int64
		loc  *time.Location
	})(unsafe.Pointer(&slept)).ext += int64(freshRedeemFeeAge)
	if mono, wall := time.Since(slept), time.Since(slept.Round(0)); mono > freshRedeemFeeAge/2 || wall < freshRedeemFeeAge {
		t.Fatalf("stamp %v old by the monotonic clock and %v by the wall clock", mono, wall)
	}

	toWallet, tWallet := newTWallet(tUTXOAssetA.ID)
	toWallet.Wallet = &TFeeRater{tWallet, newRate}
	tracker := &trackedTrade{wallets: &walletSet{toWallet: toWallet}, readyToTick: true}
	for _, tt := range []struct {
		name  string
		stamp time.Time
		want  uint64
	}{
		{"just now", time.Now(), oldRate},
		{"a second short of too old", time.Now().Add(time.Second - freshRedeemFeeAge), oldRate},
		{"slept", slept, newRate},
		{"clock set back", time.Now().Add(time.Hour).Round(0), newRate},
	} {
		tracker.redeemFeeSuggestion.rate, tracker.redeemFeeSuggestion.stamp = oldRate, tt.stamp
		tracker.cacheRedemptionFeeSuggestion()
		if rate := tracker.redeemFeeSuggestion.get(); rate != tt.want {
			t.Errorf("%s: rate %d, want %d", tt.name, rate, tt.want)
		}
	}
}
