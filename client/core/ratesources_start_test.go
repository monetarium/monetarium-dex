//go:build !harness && !botlive

// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package core

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
)

func TestNoRateSourcesAtStart(t *testing.T) {
	var requests atomic.Int32
	saved := fiatRateFetchers
	defer func() { fiatRateFetchers = saved }()
	fiatRateFetchers = make(map[string]rateFetcher, len(saved))
	var token string
	for token = range saved {
		fiatRateFetchers[token] = func(context.Context, dex.Logger, map[uint32]*SupportedAsset) map[uint32]float64 {
			requests.Add(1)
			return nil
		}
	}

	// run starts core on the mock rig, calls afterReady, then stops it and
	// returns the request count. Run returns after the rate goroutine, whose
	// first refresh precedes its ctx check, so every start request is counted.
	run := func(noRateSources bool, afterReady func(*Core)) int32 {
		requests.Store(0)
		rig := newTestRig()
		defer rig.shutdown()
		c := rig.core
		c.cfg.NoRateSources = noRateSources
		c.ready = make(chan struct{})
		c.reFiat = make(chan struct{}, 1)

		ctx, cancel := context.WithCancel(tCtx)
		done := make(chan struct{})
		go func() { c.Run(ctx); close(done) }()
		<-c.Ready()
		afterReady(c)
		cancel()
		<-done
		return requests.Load()
	}
	nothing := func(*Core) {}

	if n := run(false, nothing); n != int32(len(saved)) {
		t.Fatalf("core started without NoRateSources made %d fiat rate requests, want %d", n, len(saved))
	}
	if n := run(true, nothing); n != 0 {
		t.Fatalf("core started with NoRateSources made %d fiat rate requests", n)
	}
	// A source turned on later is still fetched.
	n := run(true, func(c *Core) {
		if err := c.ToggleRateSourceStatus(token, false); err != nil {
			t.Fatalf("enabling %s: %v", token, err)
		}
		for deadline := time.Now().Add(5 * time.Second); requests.Load() == 0 && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
	})
	if n == 0 {
		t.Fatalf("a source turned on after a start with NoRateSources was not fetched")
	}
}
