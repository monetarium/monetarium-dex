//go:build !harness && !botlive

package core

import (
	"testing"

	"decred.org/dcrdex/dex/msgjson"
)

// TestReconnectResubscribesAfterFailedLogin checks that a reconnect whose login
// fails still resubscribes the order books. They are public, and without a new
// subscription the book stops updating while the connection reads as up.
func TestReconnectResubscribesAfterFailedLogin(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	tCore := rig.core

	snapshot := func(seq uint64) func(*msgjson.Message, msgFunc) error {
		return func(msg *msgjson.Message, f msgFunc) error {
			resp, _ := msgjson.NewResponse(msg.ID, &msgjson.OrderBook{Seq: seq, MarketID: tDcrBtcMktName}, nil)
			f(resp)
			return nil
		}
	}
	rig.ws.queueResponse(msgjson.OrderBookRoute, snapshot(1))
	_, feed, err := tCore.SyncBook(tDexHost, tUTXOAssetA.ID, tUTXOAssetB.ID)
	if err != nil {
		t.Fatalf("SyncBook error: %v", err)
	}
	defer feed.Close()
	<-feed.Next() // the first book

	rig.queueConfig()
	rig.ws.queueResponse(msgjson.ConnectRoute, func(msg *msgjson.Message, f msgFunc) error {
		resp, _ := msgjson.NewResponse(msg.ID, nil, msgjson.NewError(1, "test error"))
		f(resp)
		return nil
	})
	rig.ws.queueResponse(msgjson.OrderBookRoute, snapshot(5))
	tCore.handleReconnect(tDexHost)
	rig.ws.mtx.Lock()
	loginTried := len(rig.ws.handlers[msgjson.ConnectRoute]) == 0
	rig.ws.mtx.Unlock()
	if !loginTried {
		t.Fatal("the reconnect did not try to log in")
	}

	select {
	case u := <-feed.Next():
		if u.Action != FreshBookAction {
			t.Fatalf("got a %s update, want a fresh book", u.Action)
		}
	default:
		t.Fatal("no fresh book after a reconnect whose login failed")
	}
}
