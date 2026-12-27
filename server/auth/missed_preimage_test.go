package auth

import (
	"slices"
	"testing"
	"time"

	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	"decred.org/dcrdex/server/account"
	"decred.org/dcrdex/server/db"
)

// tNoteLink hands on each message sent.
type tNoteLink struct {
	*TRPCClient
	msgs chan *msgjson.Message
}

func (l *tNoteLink) Send(msg *msgjson.Message) error {
	l.msgs <- msg
	return nil
}

// notes is the routes of the messages sent since the last call, and the tier
// that the last note of the tier tells, or -100 without one.
func (l *tNoteLink) notes() (routes []string, told int64) {
	told = -100
	for {
		select {
		case msg := <-l.msgs:
			routes = append(routes, msg.Route)
			var note msgjson.TierChangedNotification
			if msg.Route == msgjson.TierChangeRoute && msg.Unmarshal(&note) == nil {
				told = note.Tier
			}
		default:
			return
		}
	}
}

// tConnectNoteLink connects a new user with these outcomes in the DB.
func tConnectNoteLink(t *testing.T, matches []*db.MatchOutcome, preimages []*db.PreimageResult) (*tUser, *tNoteLink) {
	t.Helper()
	rig.storage.userMatchOutcomes, rig.storage.userPreimageResults = matches, preimages
	rig.storage.setRatioData(&ratioData{})
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	link := &tNoteLink{user.conn, make(chan *msgjson.Message, 10)}
	if err := rig.mgr.handleConnect(link, queueUser(t, user)); err != nil {
		t.Fatal(err)
	}
	link.notes() // the connect response
	return user, link
}

// TestMissedPreimagePenalty checks that a missed preimage that takes the score
// past the penalty threshold, not only to it, acts at once: the user's tier is
// lowered and they are told, and below tier 1 their orders are unbooked, with
// one penalty note. Further misses do not repeat it until they add up to one
// more penalty.
func TestMissedPreimagePenalty(t *testing.T) {
	const penaltyNote, tierNote, scoreNote = msgjson.PenaltyRoute, msgjson.TierChangeRoute, msgjson.ScoreChangeRoute
	unbook := rig.mgr.unbookFun
	defer func() {
		rig.mgr.unbookFun = unbook
		rig.storage.setBondTier(0)
		rig.storage.userMatchOutcomes, rig.storage.userPreimageResults = nil, nil
	}()

	// Matches the user failed, by their score.
	fails := map[int32]order.MatchStatus{
		noSwapAsTakerScore: order.MakerSwapCast,
		noSwapAsMakerScore: order.NewlyMatched,
	}
	type step struct {
		tier    int64
		unbooks int
		notes   []string
	}
	for _, tt := range []struct {
		name     string
		bondTier uint32
		fails    []int32
		misses   int // before the first step
		score    int32
		steps    []step // one for each miss
	}{
		{"to the threshold", 1, []int32{-11, -4}, 1, -17, []step{
			{1, 0, []string{scoreNote}}, // -19
			{0, 1, []string{tierNote, penaltyNote}},
			{0, 0, []string{scoreNote}},
		}},
		{"exactly to it", 1, []int32{-4, -4}, 5, -18, []step{
			{0, 1, []string{tierNote, penaltyNote}},
			{0, 0, []string{scoreNote}},
		}},
		{"still tier 1", 2, []int32{-11, -4}, 2, -19, []step{
			{1, 0, []string{tierNote}},
			{1, 0, []string{scoreNote}},
		}},
		{"the second penalty", 2, []int32{-11, -11, -11, -4}, 1, -39, []step{
			{0, 1, []string{tierNote, penaltyNote}},
			{0, 0, []string{scoreNote}},
		}},
		{"below tier 1, one more penalty", 1, []int32{-11, -11, -11}, 2, -37, []step{
			{0, 0, []string{scoreNote}}, // -39
			{-1, 1, []string{tierNote, penaltyNote}},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig.storage.setBondTier(tt.bondTier)
			var matches []*db.MatchOutcome
			for _, score := range tt.fails {
				matches = append(matches, newMatchOutcome(fails[score], randomMatchID(), true, 7, nextTime()))
			}
			var preimages []*db.PreimageResult
			for range tt.misses {
				preimages = append(preimages, newPreimageResult(true, nextTime()))
			}
			user, link := tConnectNoteLink(t, matches, preimages)
			var unbooked int
			rig.mgr.unbookFun = func(acctID account.AccountID) {
				if acctID == user.acctID {
					unbooked++
				}
			}
			if score := rig.mgr.user(user.acctID).score; score != tt.score {
				t.Fatalf("score %d at the login, want %d", score, tt.score)
			}

			for i, want := range tt.steps {
				unbooked = 0
				rig.mgr.MissedPreimage(user.acctID, time.Now(), randomOrderID())
				if _, tier := rig.mgr.AcctStatus(user.acctID); tier != want.tier {
					t.Errorf("miss %d: tier %d, want %d", i+1, tier, want.tier)
				}
				if unbooked != want.unbooks {
					t.Errorf("miss %d: orders unbooked %d times, want %d", i+1, unbooked, want.unbooks)
				}
				// All are sent by now, so a later step's cannot overtake them.
				notes, _ := link.notes()
				if !slices.Equal(notes, want.notes) {
					t.Errorf("miss %d: notes %v, want %v", i+1, notes, want.notes)
				}
			}

			// Offline, nothing is unbooked at the miss.
			tDropLink(t, user.acctID, user.conn)
			unbooked = 0
			rig.mgr.MissedPreimage(user.acctID, time.Now(), randomOrderID())
			if unbooked != 0 {
				t.Errorf("offline: orders unbooked %d times", unbooked)
			}
		})
	}
}

// TestTierNoteOrder checks that a user is told of the tier that a preimage gives
// back, and that the last note of an epoch says the tier they have.
func TestTierNoteOrder(t *testing.T) {
	const penaltyNote, tierNote, scoreNote = msgjson.PenaltyRoute, msgjson.TierChangeRoute, msgjson.ScoreChangeRoute
	cancelThresh, unbook := rig.mgr.cancelThresh, rig.mgr.unbookFun
	defer func() {
		rig.mgr.cancelThresh, rig.mgr.unbookFun = cancelThresh, unbook
		rig.storage.setBondTier(0)
		rig.storage.userMatchOutcomes, rig.storage.userPreimageResults = nil, nil
	}()
	rig.storage.setBondTier(1)

	// A score of -19, and as many orders as are scored. The oldest is a success
	// and the next one a miss, nine times: a new miss pushes out the success, and
	// the tier falls, and then a success pushes out the miss.
	var preimages []*db.PreimageResult
	for i := range scoringOrderLimit {
		preimages = append(preimages, newPreimageResult(i%2 == 1 && i < 18, nextTime()))
	}
	user, link := tConnectNoteLink(t, []*db.MatchOutcome{
		newMatchOutcome(order.MakerRedeemed, randomMatchID(), true, 7, nextTime()),
	}, preimages)
	if score := rig.mgr.user(user.acctID).score; score != -19 {
		t.Fatalf("score %d at the login, want -19", score)
	}
	check := func(when string, tier int64, want ...string) {
		t.Helper()
		notes, told := link.notes()
		if !slices.Equal(notes, want) {
			t.Fatalf("%s: notes %v, want %v", when, notes, want)
		}
		if _, has := rig.mgr.AcctStatus(user.acctID); has != tier {
			t.Fatalf("%s: tier %d, want %d", when, has, tier)
		}
		if slices.Contains(want, tierNote) && told != tier {
			t.Fatalf("%s: told last of tier %d, want %d", when, told, tier)
		}
	}
	rig.mgr.MissedPreimage(user.acctID, time.Now(), randomOrderID())
	check("miss", 0, tierNote, penaltyNote)
	rig.mgr.PreimageSuccess(user.acctID, time.Now(), randomOrderID())
	check("success", 1, tierNote)
	// The next oldest is a success, which this one replaces.
	rig.mgr.PreimageSuccess(user.acctID, time.Now(), randomOrderID())
	check("success without a change", 1)
	// This one pushes out a miss, but the tier stays.
	rig.mgr.PreimageSuccess(user.acctID, time.Now(), randomOrderID())
	check("success with a new score", 1)

	// RecordCancel comes just before a miss too, for the revoked order.
	rig.mgr.cancelThresh = 0.3 // no grace
	rig.mgr.RecordCancel(user.acctID, randomOrderID(), randomOrderID(), 1, time.Now())
	check("cancel", 0, tierNote, penaltyNote)

	user, link = tConnectNoteLink(t, nil, nil)
	rig.mgr.RecordCancel(user.acctID, randomOrderID(), randomOrderID(), 1, time.Now())
	check("cancel with a passing score", 1, scoreNote)

	// The miss makes the user's booked order be revoked, which counts as an order
	// but not as a cancel. Here that ends the penalty for the rate of cancels, 3
	// of 4, and gives the tier back.
	rig.mgr.cancelThresh = 0.65
	preimages = nil
	for range 7 {
		preimages = append(preimages, newPreimageResult(true, nextTime()))
	}
	user, link = tConnectNoteLink(t, nil, preimages)
	revoke := func(user account.AccountID) {
		rig.mgr.RecordCancel(user, randomOrderID(), randomOrderID(), db.EpochGapNA, time.Now())
	}
	revoke(user.acctID)
	for range 3 {
		rig.mgr.RecordCancel(user.acctID, randomOrderID(), randomOrderID(), 1, time.Now())
	}
	check("three cancels", 1, scoreNote)
	rig.mgr.unbookFun = revoke
	rig.mgr.MissedPreimage(user.acctID, time.Now(), randomOrderID())
	check("miss that unbooks", 1, tierNote, tierNote, penaltyNote)
}
