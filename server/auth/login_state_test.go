package auth

import (
	"errors"
	"testing"

	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	"decred.org/dcrdex/server/account"
	"decred.org/dcrdex/server/db"
)

// TestRevokeDuringLogin checks that a user is told of the matches that were
// revoked after the login listed them as active and before the user could be
// sent a message, and only of those.
func TestRevokeDuringLogin(t *testing.T) {
	defer func() { rig.storage.matches, rig.storage.matchStatusesByMkt = nil, nil }()
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()

	newMatch := func(base, quote uint32) *db.MatchData {
		match, _ := userMatchData(user.acctID)
		match.Base, match.Quote = base, quote
		return match
	}
	revoked, otherMkt, own := newMatch(42, 0), newMatch(42, 2), newMatch(42, 0)
	own.MakerAcct = user.acctID // both sides are the user's
	completed, active := newMatch(42, 0), newMatch(42, 0)
	asMaker := newMatch(42, 0)
	asMaker.MakerAcct, asMaker.TakerAcct = user.acctID, newAccountID()

	statuses := map[*db.MatchData]*db.MatchStatus{
		revoked:   {Status: order.NewlyMatched},
		otherMkt:  {Status: order.MakerRedeemed},
		own:       {Status: order.MakerSwapCast},
		asMaker:   {Status: order.TakerSwapCast},
		completed: {Status: order.MatchComplete},
		active:    {Status: order.MakerSwapCast, Active: true},
	}
	rig.storage.matches = nil
	for match := range statuses {
		rig.storage.matches = append(rig.storage.matches, match)
	}
	rig.storage.matchStatusesByMkt = func(aid account.AccountID, base, quote uint32, matchIDs []order.MatchID) (res []*db.MatchStatus, _ error) {
		if aid != user.acctID {
			t.Errorf("statuses read for account %v, want %v", aid, user.acctID)
		}
		if rig.mgr.user(user.acctID) == nil {
			t.Error("statuses read before the user could be sent a message")
		}
		for match, status := range statuses {
			for _, matchID := range matchIDs {
				if match.ID == matchID && match.Base == base && match.Quote == quote {
					status.ID = matchID
					res = append(res, status)
				}
			}
		}
		return res, nil
	}

	connectUser(t, user)
	type side struct {
		oid order.OrderID
		mid order.MatchID
	}
	want := map[side]bool{
		{revoked.Taker, revoked.ID}:   true,
		{otherMkt.Taker, otherMkt.ID}: true,
		{own.Taker, own.ID}:           true,
		{own.Maker, own.ID}:           true,
		{asMaker.Maker, asMaker.ID}:   true,
	}
	for msg := user.conn.getSend(); msg != nil; msg = user.conn.getSend() {
		var rev msgjson.RevokeMatch
		if err := msg.Unmarshal(&rev); err != nil || msg.Route != msgjson.RevokeMatchRoute {
			t.Fatalf("unexpected message %s, unmarshal error %v", msg, err)
		}
		var got side
		copy(got.oid[:], rev.OrderID)
		copy(got.mid[:], rev.MatchID)
		if !want[got] {
			t.Fatalf("unexpected or repeated revoke_match for match %v, order %v", got.mid, got.oid)
		}
		if len(rev.Sig) == 0 {
			t.Fatal("revoke_match is not signed")
		}
		delete(want, got)
	}
	if len(want) != 0 {
		t.Fatalf("no revoke_match for %d sides", len(want))
	}

	// The login stands if the statuses of a market cannot be read, and those of
	// the other market are still read. The order of the markets is random.
	readStatuses := rig.storage.matchStatusesByMkt
	rig.storage.matchStatusesByMkt = func(aid account.AccountID, base, quote uint32, matchIDs []order.MatchID) ([]*db.MatchStatus, error) {
		if quote == otherMkt.Quote {
			return nil, errors.New("test error")
		}
		return readStatuses(aid, base, quote, matchIDs)
	}
	for range 10 {
		connectUser(t, user)
		if rig.mgr.user(user.acctID) == nil {
			t.Fatal("offline after an error reading the statuses")
		}
		if n := len(user.conn.sends); n != 4 {
			t.Fatalf("%d messages after an error for one market, want 4", n)
		}
		user.conn.sends = nil
	}
}
