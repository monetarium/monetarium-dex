//go:build !harness && !botlive

package core

import (
	"testing"

	"decred.org/dcrdex/dex/msgjson"
)

// TestFailedReconnectLoginUnauths checks that a reconnect whose login succeeds
// leaves the account logged in, and one whose login fails leaves it logged
// out, so the next initializeDEXConnection (a Login after Logout) sends its
// connect request instead of taking the account as already logged in.
func TestFailedReconnectLoginUnauths(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	tCore := rig.core
	dc := rig.dc
	dc.acct.authMtx.Lock()
	dc.acct.isAuthed = true // logged in before the connection dropped
	dc.acct.authMtx.Unlock()

	rig.queueConfig()
	rig.queueConnect(nil, nil, nil)
	tCore.handleReconnect(tDexHost)
	rig.ws.mtx.Lock()
	loginSent := len(rig.ws.handlers[msgjson.ConnectRoute]) == 0
	rig.ws.mtx.Unlock()
	if !loginSent || !dc.acct.authed() {
		t.Fatalf("a reconnect whose login succeeded: connect sent %v, logged in %v", loginSent, dc.acct.authed())
	}

	rig.queueConfig()
	rig.queueConnect(msgjson.NewError(1, "test error"), nil, nil)
	tCore.handleReconnect(tDexHost)
	if dc.acct.authed() {
		t.Fatal("the account reads as logged in after a reconnect whose login failed")
	}

	rig.queueConnect(nil, nil, nil)
	tCore.initializeDEXConnection(dc, rig.crypter)
	rig.ws.mtx.Lock()
	loginSent = len(rig.ws.handlers[msgjson.ConnectRoute]) == 0
	rig.ws.mtx.Unlock()
	if !loginSent || !dc.acct.authed() {
		t.Fatalf("the next login: connect sent %v, logged in %v", loginSent, dc.acct.authed())
	}
}
