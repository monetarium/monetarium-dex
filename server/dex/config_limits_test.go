package dex

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
)

// TestBroadcastTimeoutLimits checks that the server refuses to start with a
// broadcast timeout its clients refuse: they get it in whole milliseconds and
// take 1 s to 24 h.
func TestBroadcastTimeoutLimits(t *testing.T) {
	for _, tt := range []struct {
		timeout time.Duration
		ok      bool
	}{
		{-time.Second, false},
		{0, false},
		{999 * time.Millisecond, false},
		{time.Second, true},
		{12 * time.Minute, true},
		{24 * time.Hour, true},
		{24*time.Hour + time.Millisecond/2, true}, // sent as 86400000 ms
		{24*time.Hour + time.Millisecond, false},
	} {
		// An unknown asset stops NewDEX before it needs anything else.
		_, err := NewDEX(context.Background(), &DexConf{BroadcastTimeout: tt.timeout, Assets: []*Asset{{Symbol: "nope"}}})
		if err == nil {
			t.Fatalf("%v: no error", tt.timeout)
		}
		if refused := strings.Contains(err.Error(), "broadcast timeout"); refused == tt.ok {
			t.Errorf("%v: error %q, want refused %v", tt.timeout, err, !tt.ok)
		}
	}
}

// TestParcelQuantityOverflow checks that the server refuses a market whose lot
// size times parcel size is 0 or overflows. Clients divide by that product and
// refuse a config where it is 0, which a zero size or a wrap can give; any
// other wrap gives a parcel far smaller than the market's.
func TestParcelQuantityOverflow(t *testing.T) {
	for _, tt := range []struct {
		lotSize    uint64
		parcelSize uint32
		refusal    string // "" if accepted
	}{
		{1e8, 1, ""},
		{math.MaxUint64 / math.MaxUint32, math.MaxUint32, ""}, // the product is MaxUint64
		{0, 1, "NO lot size"},
		{1e8, 0, "parcel size cannot be zero"},
		{1 << 33, 1 << 31, "overflows"}, // wraps to 0
		{math.MaxUint64/math.MaxUint32 + 1, math.MaxUint32, "overflows"},
		{1<<63 + 1, 2, "overflows"}, // wraps to 2
	} {
		conf := fmt.Sprintf(`{
	"markets": [{"base": "VAR_simnet", "quote": "BTC_simnet", "lotSize": %d,
		"parcelSize": %d, "rateStep": 100, "epochDuration": 6000}],
	"assets": {
		"VAR_simnet": {"bip44symbol": "var", "network": "simnet", "maxFeeRate": 100, "swapConf": 1},
		"BTC_simnet": {"bip44symbol": "btc", "network": "simnet", "maxFeeRate": 100, "swapConf": 1}
	}
}`, tt.lotSize, tt.parcelSize)
		_, _, err := loadMarketConf(dex.Simnet, strings.NewReader(conf))
		if tt.refusal == "" && err != nil || tt.refusal != "" && (err == nil || !strings.Contains(err.Error(), tt.refusal)) {
			t.Errorf("lot size %d, parcel size %d: error %v, want %q", tt.lotSize, tt.parcelSize, err, tt.refusal)
		}
	}
}
