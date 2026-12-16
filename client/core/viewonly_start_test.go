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

// tAcctsDB is a TDB with stored accounts.
type tAcctsDB struct {
	*TDB
	accts []*db.AccountInfo
}

func (tdb *tAcctsDB) Accounts() ([]*db.AccountInfo, error) { return tdb.accts, nil }

// tSlowConn is a server connection that answers the handshake only once
// answer is closed, and stays up until its context ends.
type tSlowConn struct {
	*TWebsocket
	dialed chan struct{} // gets a value when the handshake starts
	answer <-chan struct{}
	hold   <-chan struct{} // if not nil, Connect returns only once it is closed
}

func (conn *tSlowConn) Connect(ctx context.Context) (*sync.WaitGroup, error) {
	conn.dialed <- struct{}{}
	select {
	case <-conn.answer:
	case <-ctx.Done():
		if conn.hold != nil {
			<-conn.hold
		}
		return nil, ctx.Err()
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done()
	}()
	return &wg, nil
}

// TestStartServerNoAnswer checks core's start with a stored record whose server
// does not answer: a view-only record connects in the background, listed at
// once, while a record with an account or a bond is waited for.
func TestStartServerNoAnswer(t *testing.T) {
	const wait = 5 * time.Second
	closed := make(chan struct{})
	close(closed)

	start := func(t *testing.T, acct *db.AccountInfo, handshake, config <-chan struct{}) (c *Core, notes <-chan Notification, started, dialed chan struct{}) {
		rig := newTestRig()
		t.Cleanup(rig.shutdown)
		c = rig.core
		c.conns = make(map[string]*dexConnection)
		c.db = &tAcctsDB{TDB: rig.db, accts: []*db.AccountInfo{acct}}
		dialed = make(chan struct{}, 1)
		rig.ws.queueResponse(msgjson.ConfigRoute, func(msg *msgjson.Message, f msgFunc) error {
			<-config
			resp, _ := msgjson.NewResponse(msg.ID, rig.dc.cfg, nil)
			f(resp)
			return nil
		})
		c.wsConstructor = func(*comms.WsCfg) (comms.WsConn, error) {
			return &tSlowConn{rig.ws, dialed, handshake, nil}, nil
		}
		_, notes = c.notificationFeed()
		started = make(chan struct{})
		go func() {
			defer close(started)
			if err := c.initialize(); err != nil {
				t.Errorf("initialize: %v", err)
			}
		}()
		return c, notes, started, dialed
	}
	wantStarted := func(t *testing.T, started <-chan struct{}) {
		t.Helper()
		select {
		case <-started:
		case <-time.After(wait):
			t.Fatal("core's start waits for the server")
		}
	}
	viewOnly := func() *db.AccountInfo { return &db.AccountInfo{Host: tDexHost, DEXPubKey: tDexKey} }

	for _, stage := range []string{"handshake", "config"} {
		t.Run("view-only, no "+stage, func(t *testing.T) {
			answer := make(chan struct{})
			handshake, config := closed, answer
			if stage == "handshake" {
				handshake, config = answer, closed
			}
			c, notes, started, _ := start(t, viewOnly(), handshake, config)
			wantStarted(t, started)
			if x, err := c.Exchange(tDexHost); err != nil || len(x.Markets) != 0 {
				t.Fatalf("before the answer: exchange %+v, error %v; want it listed with no markets", x, err)
			}
			close(answer)
			for timeout := time.After(wait); ; {
				select {
				case n := <-notes:
					if n.Topic() != TopicServerConfigUpdate {
						continue
					}
				case <-timeout:
					t.Fatal("no note of the server's config")
				}
				break
			}
			if x, err := c.Exchange(tDexHost); err != nil || len(x.Markets) == 0 {
				t.Fatalf("after the answer: exchange %+v, error %v; want its markets", x, err)
			}
		})
	}

	for name, acct := range map[string]*db.AccountInfo{
		"account":             {Host: tDexHost, DEXPubKey: tDexKey, EncKeyV2: []byte{1}},
		"view-only with bond": {Host: tDexHost, DEXPubKey: tDexKey, Bonds: []*db.Bond{{AssetID: dcrBondAsset.ID, Amount: dcrBondAsset.Amt}}},
	} {
		t.Run(name, func(t *testing.T) {
			answer := make(chan struct{})
			c, _, started, _ := start(t, acct, answer, closed)
			select {
			case <-started:
				t.Fatal("core's start did not wait for the server")
			case <-time.After(200 * time.Millisecond):
			}
			close(answer)
			wantStarted(t, started)
			if _, err := c.Exchange(tDexHost); err != nil {
				t.Fatal(err)
			}
		})
	}

	// Disconnect does nothing on a connection still being made.
	for name, stop := range map[string]func(*Core, *dexConnection){
		"disabled while connecting": func(c *Core, dc *dexConnection) {
			dc.acct.toggleAccountStatus(true)
			c.stopDEXConnection(dc)
		},
		"replaced while connecting": func(c *Core, dc *dexConnection) {
			dc.connMaster.Disconnect()
			c.addDexConnection(&dexConnection{acct: &dexAccount{host: tDexHost}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			answer := make(chan struct{})
			c, _, started, dialed := start(t, viewOnly(), answer, closed)
			wantStarted(t, started)
			<-dialed
			dc, _, err := c.dex(tDexHost)
			if err != nil {
				t.Fatal(err)
			}
			stop(c, dc)
			close(answer)
			connected := func() bool { // the config is fetched only once connected
				dc.cfgMtx.RLock()
				defer dc.cfgMtx.RUnlock()
				return dc.cfg != nil
			}
			for deadline := time.Now().Add(wait); !connected() || dc.connMaster.On(); {
				if time.Now().After(deadline) {
					t.Fatalf("connected %v, still on %v", connected(), dc.connMaster.On())
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}

	t.Run("core stopped while connecting", func(t *testing.T) {
		rig := newTestRig()
		c := rig.core
		c.conns = make(map[string]*dexConnection)
		c.db = &tAcctsDB{TDB: rig.db, accts: []*db.AccountInfo{viewOnly()}}
		dialed, hold := make(chan struct{}, 1), make(chan struct{})
		c.wsConstructor = func(*comms.WsCfg) (comms.WsConn, error) {
			return &tSlowConn{rig.ws, dialed, make(chan struct{}), hold}, nil
		}
		c.ready = make(chan struct{})
		c.cfg.NoRateSources = true
		ctx, stop := context.WithCancel(tCtx)
		stopped := make(chan struct{})
		go func() { c.Run(ctx); close(stopped) }()
		wantStarted(t, c.Ready())
		<-dialed
		stop()
		select {
		case <-stopped:
			t.Fatal("core stopped before the connection's goroutine")
		case <-time.After(200 * time.Millisecond):
		}
		close(hold)
		select {
		case <-stopped:
		case <-time.After(wait):
			t.Fatal("core does not stop")
		}
		rig.shutdown()
	})

	// The old connection comes up after UpdateCert has stopped it, while the new
	// one is still being made.
	t.Run("new cert while connecting", func(t *testing.T) {
		oldAnswer, newAnswer := make(chan struct{}), make(chan struct{})
		c, _, started, dialed := start(t, viewOnly(), oldAnswer, closed)
		wantStarted(t, started)
		<-dialed
		oldDC, _, err := c.dex(tDexHost)
		if err != nil {
			t.Fatal(err)
		}
		ws := oldDC.WsConn.(*tSlowConn).TWebsocket
		cfg := newTestRig().dc.cfg
		ws.queueResponse(msgjson.ConfigRoute, func(msg *msgjson.Message, f msgFunc) error {
			resp, _ := msgjson.NewResponse(msg.ID, cfg, nil)
			f(resp)
			return nil
		})
		c.db.(*tAcctsDB).acct = viewOnly()
		c.wsConstructor = func(*comms.WsCfg) (comms.WsConn, error) {
			return &tSlowConn{ws, dialed, newAnswer, nil}, nil
		}
		updated := make(chan error, 1)
		go func() { updated <- c.UpdateCert(tDexHost, []byte{2}) }()
		<-dialed
		close(oldAnswer)
		for deadline := time.Now().Add(wait); oldDC.config() == nil; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the old connection did not come up")
			}
		}
		close(newAnswer)
		if err := <-updated; err != nil {
			t.Fatal(err)
		}
		newDC, _, _ := c.dex(tDexHost)
		for deadline := time.Now().Add(wait); oldDC.connMaster.On(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the old connection is still up")
			}
		}
		if newDC == oldDC || !newDC.connMaster.On() {
			t.Fatal("the new connection is not up")
		}
	})
}
