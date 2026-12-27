package auth

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	"decred.org/dcrdex/server/account"
	"decred.org/dcrdex/server/db"
)

// tDropLink closes the user's link and waits until the user is offline.
func tDropLink(t *testing.T, acctID account.AccountID, conn *TRPCClient) {
	t.Helper()
	conn.Disconnect()
	if waitFor(func() bool { return rig.mgr.user(acctID) == nil }, 10*time.Second) {
		t.Fatal("still online after the link went down")
	}
}

// tNumOutcomes is how many of the user's three lists of outcomes are stored.
func tNumOutcomes(user account.AccountID) (n int) {
	rig.mgr.violationMtx.Lock()
	defer rig.mgr.violationMtx.Unlock()
	if rig.mgr.matchOutcomes[user] != nil {
		n++
	}
	if rig.mgr.preimgOutcomes[user] != nil {
		n++
	}
	if rig.mgr.orderOutcomes[user] != nil {
		n++
	}
	return n
}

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

// TestOutcomesDuringLogin checks that an online user always has their outcomes,
// and an offline user has none, whichever link goes down during a login and
// however the login ends.
func TestOutcomesDuringLogin(t *testing.T) {
	defer func() { rig.storage.duringLogin, rig.storage.matchStatusesByMkt = nil, nil }()
	rig.storage.userMatchOutcomes, rig.storage.userPreimageResults = nil, nil
	rig.storage.setRatioData(&ratioData{})

	// login logs the user in on a new link and runs f during the login, in the
	// first read after the outcomes. An error of f fails the login.
	login := func(t *testing.T, user *tUser, f func() error) *TRPCClient {
		t.Helper()
		conn := tNewRPCClient()
		var fErr error
		rig.storage.duringLogin = func() error {
			rig.storage.duringLogin = nil
			if f != nil {
				fErr = f()
			}
			return fErr
		}
		msgErr := rig.mgr.handleConnect(conn, queueUser(t, user))
		if (msgErr != nil) != (fErr != nil) {
			t.Fatalf("handleConnect error %v, want %v", msgErr, fErr)
		}
		return conn
	}
	onlineUser := func(t *testing.T) *tUser {
		user := tNewUser(t)
		rig.signer.sig = user.randomSignature()
		user.conn = login(t, user, nil)
		return user
	}
	wantOutcomes := func(t *testing.T, user *tUser, want int) {
		t.Helper()
		if n := tNumOutcomes(user.acctID); n != want {
			t.Fatalf("%d lists of outcomes, want %d", n, want)
		}
	}
	bond := &db.Bond{CoinID: []byte{1}, Strength: 1, LockTime: time.Now().Unix() * 2}

	t.Run("old link down, bond expires", func(t *testing.T) {
		user := onlineUser(t)
		conn := login(t, user, func() error { tDropLink(t, user.acctID, user.conn); return nil })
		wantOutcomes(t, user, 3)
		conn.sendErr = errors.New("test error") // the bondexpired message ends the link
		client := rig.mgr.user(user.acctID)
		client.mtx.Lock()
		client.bonds = []*db.Bond{{Strength: 1, LockTime: 1}}
		client.mtx.Unlock()
		rig.mgr.checkBonds()
		if waitFor(func() bool { return rig.mgr.user(user.acctID) == nil }, 10*time.Second) {
			t.Fatal("no message about the expired bond")
		}
	})

	t.Run("old link down, bond added", func(t *testing.T) {
		user := onlineUser(t)
		login(t, user, func() error { tDropLink(t, user.acctID, user.conn); return nil })
		if rep := rig.mgr.addBond(user.acctID, bond); rep == nil || rep.BondedTier < 1 {
			t.Fatalf("wrong reputation %v", rep)
		}
		wantOutcomes(t, user, 3)
	})

	// The link goes down in addBond after it found the user online.
	t.Run("bond added, no outcomes", func(t *testing.T) {
		user := onlineUser(t)
		rig.mgr.violationMtx.Lock()
		delete(rig.mgr.matchOutcomes, user.acctID)
		delete(rig.mgr.preimgOutcomes, user.acctID)
		delete(rig.mgr.orderOutcomes, user.acctID)
		rig.mgr.violationMtx.Unlock()
		rig.mgr.addBond(user.acctID, bond)
	})

	t.Run("outcomes recorded during the login", func(t *testing.T) {
		rig.storage.setBondTier(1)
		defer rig.storage.setBondTier(0)
		user := onlineUser(t)
		conn := login(t, user, func() error {
			mmid := db.MarketMatchID{MatchID: randomMatchID(), Base: 42}
			rig.mgr.registerMatchOutcome(user.acctID, NoSwapAsTaker, mmid, 1, time.Now())
			tDropLink(t, user.acctID, user.conn)
			rig.mgr.registerPreimageOutcome(user.acctID, true, order.OrderID{1}, time.Now())
			rig.mgr.recordOrderDone(user.acctID, order.OrderID{2}, nil, 0, time.Now().UnixMilli())
			return nil
		})
		wantOutcomes(t, user, 3)
		rig.mgr.violationMtx.Lock()
		defer rig.mgr.violationMtx.Unlock()
		if n := rig.mgr.matchOutcomes[user.acctID].binViolations()[ViolationNoSwapAsTaker]; n != 1 {
			t.Errorf("%d match violations, want 1", n)
		}
		if n := rig.mgr.preimgOutcomes[user.acctID].misses(); n != 1 {
			t.Errorf("%d preimage misses, want 1", n)
		}
		if n, _ := rig.mgr.orderOutcomes[user.acctID].counts(); n != 1 {
			t.Errorf("%d finished orders, want 1", n)
		}

		// They count for the score, and the user is told after the answer.
		score := rig.mgr.userScore(user.acctID)
		if client := rig.mgr.user(user.acctID); score == 0 || client.score != score {
			t.Errorf("score %d, want %d and not 0", client.score, score)
		}
		if n := len(conn.sends); n != 2 || conn.sends[1].Route != msgjson.ScoreChangeRoute {
			t.Errorf("%d messages, want the answer and a scorechange", n)
		}
	})

	// Orders are unbooked if the tier falls below 1. A violation costs 11 points
	// and 20 points cost a tier.
	for _, tt := range []struct {
		name       string
		bondTier   uint32
		violations int32
		wantTier   int64
		wantRoutes []string
		unbooked   int
	}{
		{"to 1", 2, 2, 1, []string{msgjson.TierChangeRoute}, 0},
		{"to 0", 1, 2, 0, []string{msgjson.PenaltyRoute, msgjson.TierChangeRoute}, 1},
	} {
		t.Run("tier lost during the login, "+tt.name, func(t *testing.T) {
			rig.storage.setBondTier(tt.bondTier)
			defer rig.storage.setBondTier(0)
			var unbooked []account.AccountID
			unbookFun := rig.mgr.unbookFun
			rig.mgr.unbookFun = func(acctID account.AccountID) { unbooked = append(unbooked, acctID) }
			defer func() { rig.mgr.unbookFun = unbookFun }()
			user := onlineUser(t)
			conn := login(t, user, func() error {
				for range tt.violations {
					mmid := db.MarketMatchID{MatchID: randomMatchID(), Base: 42}
					rig.mgr.registerMatchOutcome(user.acctID, NoSwapAsTaker, mmid, 1, time.Now())
				}
				return nil
			})
			if tier := rig.mgr.user(user.acctID).tier; tier != tt.wantTier {
				t.Errorf("tier %d, want %d", tier, tt.wantTier)
			}
			var routes []string
			for _, msg := range conn.sends[1:] { // after the answer
				routes = append(routes, msg.Route)
				var penalty msgjson.PenaltyNote
				var change msgjson.TierChangedNotification
				switch msg.Route {
				case msgjson.PenaltyRoute:
					if err := msg.Unmarshal(&penalty); err != nil || penalty.Penalty.Rule != account.FailureToAct {
						t.Errorf("wrong penalty %v, error %v", penalty.Penalty, err)
					}
				case msgjson.TierChangeRoute:
					err := msg.Unmarshal(&change)
					if err != nil || change.Tier != tt.wantTier || change.Reputation.Score != -11*tt.violations {
						t.Errorf("wrong tierchange %+v, error %v", change, err)
					}
				}
			}
			if !slices.Equal(routes, tt.wantRoutes) {
				t.Errorf("messages %v, want %v", routes, tt.wantRoutes)
			}
			if len(unbooked) != tt.unbooked || slices.ContainsFunc(unbooked, func(a account.AccountID) bool { return a != user.acctID }) {
				t.Errorf("orders unbooked for %v, want %d of %v", unbooked, tt.unbooked, user.acctID)
			}
		})
	}

	// A tier that rises and stays below 1 is no reason to unbook orders.
	t.Run("tier raised during the login", func(t *testing.T) {
		rig.storage.setBondTier(1)
		defer rig.storage.setBondTier(0)
		for range 2 { // -11 each
			rig.storage.userMatchOutcomes = append(rig.storage.userMatchOutcomes,
				&db.MatchOutcome{ID: randomMatchID(), Fail: true, Status: order.MakerSwapCast})
		}
		for i := range 9 { // -2 each
			rig.storage.userPreimageResults = append(rig.storage.userPreimageResults,
				&db.PreimageResult{ID: order.OrderID{byte(i)}, Miss: true})
		}
		defer func() { rig.storage.userMatchOutcomes, rig.storage.userPreimageResults = nil, nil }()
		unbookFun := rig.mgr.unbookFun
		rig.mgr.unbookFun = func(account.AccountID) { t.Error("orders unbooked") }
		defer func() { rig.mgr.unbookFun = unbookFun }()
		user := onlineUser(t)
		if tier := rig.mgr.user(user.acctID).tier; tier != -1 {
			t.Fatalf("tier %d before the login, want -1", tier)
		}
		conn := login(t, user, func() error {
			rig.mgr.registerMatchOutcome(user.acctID, SwapSuccess, db.MarketMatchID{MatchID: randomMatchID(), Base: 42}, 1, time.Now())
			return nil
		})
		if tier := rig.mgr.user(user.acctID).tier; tier != 0 {
			t.Fatalf("tier %d after the login, want 0", tier)
		}
		if n := len(conn.sends); n != 2 || conn.sends[1].Route != msgjson.TierChangeRoute {
			t.Errorf("%d messages, want the answer and a tierchange", n)
		}
	})

	// Only the login that is the user's current one counts.
	t.Run("replaced or closed login", func(t *testing.T) {
		rig.storage.setBondTier(1)
		defer rig.storage.setBondTier(0)
		unbookFun := rig.mgr.unbookFun
		rig.mgr.unbookFun = func(account.AccountID) { t.Error("orders unbooked") }
		defer func() { rig.mgr.unbookFun = unbookFun }()
		user := onlineUser(t)
		replaced := rig.mgr.user(user.acctID)
		conn := login(t, user, nil)
		for range 10 {
			mmid := db.MarketMatchID{MatchID: randomMatchID(), Base: 42}
			rig.mgr.registerMatchOutcome(user.acctID, NoSwapAsTaker, mmid, 1, time.Now())
		}
		rig.mgr.updateScore(replaced)
		if n := len(conn.sends); n != 1 {
			t.Errorf("%d messages, want the answer only", n)
		}

		// Nor does one whose link is down. The failing login keeps the outcomes.
		current := rig.mgr.user(user.acctID)
		login(t, user, func() error {
			for range 10 {
				mmid := db.MarketMatchID{MatchID: randomMatchID(), Base: 42}
				rig.mgr.registerMatchOutcome(user.acctID, NoSwapAsTaker, mmid, 1, time.Now())
			}
			tDropLink(t, user.acctID, conn)
			rig.mgr.updateScore(current)
			return errors.New("test error")
		})
	})

	t.Run("failed login, offline", func(t *testing.T) {
		user := tNewUser(t)
		login(t, user, func() error { return errors.New("test error") })
		wantOutcomes(t, user, 0)
	})

	t.Run("failed login, old link down", func(t *testing.T) {
		user := onlineUser(t)
		login(t, user, func() error {
			tDropLink(t, user.acctID, user.conn)
			return errors.New("test error")
		})
		wantOutcomes(t, user, 0)
	})

	t.Run("failed login, online on the old link", func(t *testing.T) {
		user := onlineUser(t)
		login(t, user, func() error { return errors.New("test error") })
		wantOutcomes(t, user, 3)
	})

	t.Run("two logins, one fails", func(t *testing.T) {
		user := onlineUser(t)
		conn := login(t, user, func() error {
			tDropLink(t, user.acctID, user.conn)
			login(t, user, func() error { return errors.New("test error") })
			wantOutcomes(t, user, 3)
			return nil
		})
		wantOutcomes(t, user, 3)
		tDropLink(t, user.acctID, conn)
		wantOutcomes(t, user, 0)
	})

	t.Run("new link down before the login ends", func(t *testing.T) {
		user := onlineUser(t)
		conn := tNewRPCClient()
		match, _ := userMatchData(user.acctID)
		rig.storage.matches = []*db.MatchData{match}
		defer func() { rig.storage.matches = nil }()
		rig.storage.matchStatusesByMkt = func(account.AccountID, uint32, uint32, []order.MatchID) ([]*db.MatchStatus, error) {
			tDropLink(t, user.acctID, conn)
			return nil, nil
		}
		if err := rig.mgr.handleConnect(conn, queueUser(t, user)); err != nil {
			t.Fatal(err)
		}
		if rig.mgr.user(user.acctID) != nil {
			t.Fatal("the link did not go down")
		}
		wantOutcomes(t, user, 0)
	})

	rig.mgr.violationMtx.Lock()
	defer rig.mgr.violationMtx.Unlock()
	if n := len(rig.mgr.logins); n != 0 {
		t.Fatalf("%d users left with a running login", n)
	}
}

// tAcctStorage has an account for each of several users.
type tAcctStorage struct {
	*TStorage
	accts map[account.AccountID]*account.Account
}

func (s *tAcctStorage) Account(acctID account.AccountID, _ time.Time) (*account.Account, []*db.Bond) {
	return s.accts[acctID], nil
}

// TestLoginsAtOnce logs a user in while another one logs in and the first one's
// bonds are added. The race detector finds a missing lock.
// With one user, it would miss the lock on the users in loginDone.
func TestLoginsAtOnce(t *testing.T) {
	const n = 200
	storage := &tAcctStorage{rig.storage, make(map[account.AccountID]*account.Account)}
	users := []*tUser{tNewUser(t), tNewUser(t)}
	msgs, conns := make([]*msgjson.Message, len(users)), make([][]*TRPCClient, len(users))
	for i, user := range users {
		rig.signer.sig = user.randomSignature()
		msgs[i] = queueUser(t, user)
		storage.accts[user.acctID] = rig.storage.acct
		for range n {
			conns[i] = append(conns[i], tNewRPCClient())
		}
	}
	rig.mgr.storage = storage
	defer func() { rig.mgr.storage = rig.storage }()

	var logins, bonds sync.WaitGroup
	for i := range users {
		logins.Add(1)
		go func() {
			defer logins.Done()
			for _, conn := range conns[i] {
				if err := rig.mgr.handleConnect(conn, msgs[i]); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	done := make(chan struct{})
	bonds.Add(1)
	go func() {
		defer bonds.Done()
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
				rig.mgr.addBond(users[0].acctID, &db.Bond{CoinID: []byte{byte(i)}, Strength: 1, LockTime: time.Now().Unix() * 2})
			}
		}
	}()
	logins.Wait()
	close(done)
	bonds.Wait()
	for _, user := range users {
		if num := tNumOutcomes(user.acctID); num != 3 {
			t.Errorf("%d lists of outcomes, want 3", num)
		}
	}
}

// TestFreeCancelsScore checks that cancels cost nothing on a server that does
// not limit them.
func TestFreeCancelsScore(t *testing.T) {
	orders := newLatestOrders(cancelThreshWindow)
	for i := range cancelThreshWindow {
		orders.add(&oidStamped{OrderID: order.OrderID{byte(i)}, time: int64(i), target: &order.OrderID{}})
	}
	defer func() { rig.mgr.freeCancels = false }()
	for _, free := range []bool{false, true} {
		rig.mgr.freeCancels = free
		if score, _, _ := rig.mgr.integrateOutcomes(nil, nil, orders); (score == 0) != free {
			t.Errorf("score %d with free cancels = %t", score, free)
		}
	}
}

// TestForgiveMatchFailError checks that an error reading the outcomes for a
// pardon changes neither the user's outcomes nor their score and tier.
func TestForgiveMatchFailError(t *testing.T) {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	rig.storage.userMatchOutcomes = []*db.MatchOutcome{{ID: randomMatchID(), Fail: true, Status: order.MakerSwapCast}}
	defer func() { rig.storage.userMatchOutcomes, rig.storage.preimageStatsErr = nil, nil }()
	connectUser(t, user)
	client := rig.mgr.user(user.acctID)
	outcomes := func() *latestMatchOutcomes {
		rig.mgr.violationMtx.Lock()
		defer rig.mgr.violationMtx.Unlock()
		return rig.mgr.matchOutcomes[user.acctID]
	}
	list, tier, score := outcomes(), client.tier, client.score
	if score == 0 {
		t.Fatal("no penalty to pardon")
	}

	rig.storage.preimageStatsErr = errors.New("test error")
	if _, _, err := rig.mgr.ForgiveMatchFail(user.acctID, randomMatchID()); err == nil {
		t.Fatal("no error")
	}
	if outcomes() != list {
		t.Error("the stored outcomes were replaced")
	}
	if client.tier != tier || client.score != score {
		t.Errorf("tier %d and score %d, want %d and %d", client.tier, client.score, tier, score)
	}
}
