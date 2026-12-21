//go:build !harness && !botlive

package core

import (
	"context"
	"sync"
	"testing"
	"time"

	"decred.org/dcrdex/client/comms"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex/msgjson"
)

// tConfigTimeoutConn is a server connection that is up once dialed and lets its
// first config requests time out.
type tConfigTimeoutConn struct {
	*TWebsocket
	cfg      *comms.WsCfg
	mtx      sync.Mutex
	timeouts int  // config requests still to time out
	drop     bool // the connection goes down when a config request times out
	redial   bool // the connection comes up again before the request times out
	requests int  // config requests made
}

func (conn *tConfigTimeoutConn) Connect(ctx context.Context) (*sync.WaitGroup, error) {
	conn.cfg.ConnectEventFunc(comms.Connected)
	return conn.TWebsocket.Connect(ctx)
}

func (conn *tConfigTimeoutConn) RequestWithTimeout(msg *msgjson.Message, f func(*msgjson.Message), timeout time.Duration, expire func()) error {
	if msg.Route != msgjson.ConfigRoute {
		return conn.TWebsocket.RequestWithTimeout(msg, f, timeout, expire)
	}
	conn.mtx.Lock()
	conn.requests++
	timedOut := conn.timeouts > 0
	if timedOut {
		conn.timeouts--
	}
	conn.mtx.Unlock()
	if !timedOut {
		return conn.TWebsocket.RequestWithTimeout(msg, f, timeout, expire)
	}
	if conn.drop {
		conn.cfg.ConnectEventFunc(comms.Disconnected)
	}
	if conn.redial {
		time.Sleep(time.Millisecond) // a later connect time
		conn.cfg.ConnectEventFunc(comms.Connected)
	}
	expire()
	return nil
}

func (conn *tConfigTimeoutConn) configRequests() int {
	conn.mtx.Lock()
	defer conn.mtx.Unlock()
	return conn.requests
}

// TestServerConfigTimeoutRetry checks that a config request that times out is
// made again while the connection stays up, so a view-only record gets its
// markets, and not once the connection is down or has come up again: the
// reconnect asks then.
func TestServerConfigTimeoutRetry(t *testing.T) {
	defer func(d time.Duration) { configRetryDelay = d }(configRetryDelay)
	configRetryDelay = 10 * time.Millisecond
	const wait = 5 * time.Second

	start := func(t *testing.T, conn *tConfigTimeoutConn) (*Core, <-chan Notification) {
		rig := newTestRig()
		t.Cleanup(rig.shutdown)
		c := rig.core
		c.conns = make(map[string]*dexConnection)
		c.db = &tAcctsDB{TDB: rig.db, accts: []*db.AccountInfo{{Host: tDexHost, DEXPubKey: tDexKey}}}
		rig.ws.queueResponse(msgjson.ConfigRoute, func(msg *msgjson.Message, f msgFunc) error {
			resp, _ := msgjson.NewResponse(msg.ID, rig.dc.cfg, nil)
			f(resp)
			return nil
		})
		conn.TWebsocket = rig.ws
		c.wsConstructor = func(cfg *comms.WsCfg) (comms.WsConn, error) {
			conn.cfg = cfg
			return conn, nil
		}
		_, notes := c.notificationFeed()
		if err := c.initialize(); err != nil {
			t.Fatalf("initialize: %v", err)
		}
		return c, notes
	}

	t.Run("connection up", func(t *testing.T) {
		// The request at start and the first retry time out.
		conn := &tConfigTimeoutConn{timeouts: 2}
		c, notes := start(t, conn)
		for timeout := time.After(wait); ; {
			select {
			case n := <-notes:
				if n.Topic() != TopicServerConfigUpdate {
					continue
				}
			case <-timeout:
				t.Fatalf("no note of the server's config after %d requests", conn.configRequests())
			}
			break
		}
		if x, err := c.Exchange(tDexHost); err != nil || len(x.Markets) == 0 {
			t.Fatalf("exchange %+v, error %v; want its markets", x, err)
		}
		if n := conn.configRequests(); n != 3 {
			t.Fatalf("%d config requests, want 3", n)
		}
	})

	for name, conn := range map[string]*tConfigTimeoutConn{
		"connection down":     {timeouts: 1, drop: true},
		"connection up again": {timeouts: 1, redial: true},
	} {
		t.Run(name, func(t *testing.T) {
			start(t, conn)
			time.Sleep(20 * configRetryDelay)
			if n := conn.configRequests(); n != 1 {
				t.Fatalf("%d config requests, want 1", n)
			}
		})
	}
}
