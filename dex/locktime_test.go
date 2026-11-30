// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package dex

import (
	"testing"
	"time"
)

func TestTestnetLockTimes(t *testing.T) {
	// Linker flags must not reach mainnet or testnet, only simnet (regtest).
	saved := testLockTime
	defer func() { testLockTime = saved }()
	testLockTime.taker, testLockTime.maker = time.Minute, 2*time.Minute

	for _, tt := range []struct {
		net          Network
		taker, maker time.Duration
	}{
		{Mainnet, 8 * time.Hour, 20 * time.Hour},
		{Testnet, 4 * time.Hour, 10 * time.Hour},
		{Simnet, time.Minute, 2 * time.Minute}, // Regtest is the same network
	} {
		if got := LockTimeTaker(tt.net); got != tt.taker {
			t.Errorf("%s taker: got %v, want %v", tt.net, got, tt.taker)
		}
		if got := LockTimeMaker(tt.net); got != tt.maker {
			t.Errorf("%s maker: got %v, want %v", tt.net, got, tt.maker)
		}
	}
}
