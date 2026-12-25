package auth

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/server/comms"
)

// TestRequestsAcrossLogin checks that a request sent before the user logs in
// again, on the same link or on a new one, ends exactly once in the
// AuthManager: its response finds the handler, or it expires. Requests and
// expiries that still hold the user's clientInfo of before the login run beside
// those of the new one.
func TestRequestsAcrossLogin(t *testing.T) {
	for _, newLink := range []bool{false, true} {
		t.Run(fmt.Sprintf("new link=%t", newLink), func(t *testing.T) {
			user := tNewUser(t)
			rig.signer.sig = user.randomSignature()
			connectUser(t, user)
			before := rig.mgr.user(user.acctID)

			var answered, expired atomic.Int32
			handler := func(comms.Link, *msgjson.Message) { answered.Add(1) }
			expire := func() { expired.Add(1) }
			ended := func(wantAnswered, wantExpired int32) {
				t.Helper()
				time.Sleep(10 * time.Millisecond) // for a second end
				if a, e := answered.Swap(0), expired.Swap(0); a != wantAnswered || e != wantExpired {
					t.Fatalf("%d answered and %d expired, want %d and %d", a, e, wantAnswered, wantExpired)
				}
			}

			toAnswer, toExpire := comms.NextID(), comms.NextID()
			before.logReq(toAnswer, handler, time.Hour, expire)
			before.logReq(toExpire, handler, 50*time.Millisecond, expire)
			if newLink {
				user.conn = tNewRPCClient()
			}
			connectUser(t, user)
			after := rig.mgr.user(user.acctID)
			if after == before {
				t.Fatal("the login made no new clientInfo")
			}

			respond := func(id uint64) {
				resp, _ := msgjson.NewResponse(id, true, nil)
				rig.mgr.handleResponse(user.conn, resp)
			}
			respond(toAnswer)
			respond(toAnswer) // unknown by now
			waitFor(func() bool { return expired.Load() > 0 }, 10*time.Second)
			respond(toExpire) // unknown by now
			ended(1, 1)

			const n = 500
			var wg sync.WaitGroup
			for _, client := range []*clientInfo{before, after} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range n {
						id := comms.NextID()
						client.logReq(id, handler, time.Millisecond, expire)
						// The response may come as the request expires.
						wg.Add(1)
						time.AfterFunc(time.Millisecond, func() {
							defer wg.Done()
							if h := after.respHandler(id); h != nil {
								h.f(user.conn, nil)
							}
						})
					}
				}()
			}
			wg.Wait()
			waitFor(func() bool { return answered.Load()+expired.Load() >= 2*n }, 10*time.Second)
			time.Sleep(10 * time.Millisecond) // for a second end
			if a, e := answered.Load(), expired.Load(); a+e != 2*n {
				t.Fatalf("%d answered and %d expired, want %d in all", a, e, 2*n)
			}
		})
	}
}
