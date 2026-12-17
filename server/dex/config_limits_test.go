package dex

import (
	"context"
	"strings"
	"testing"
	"time"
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
