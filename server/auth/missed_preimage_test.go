package auth

import (
	"slices"
	"testing"
	"time"

	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	"decred.org/dcrdex/server/account"
)

// tNoteLink hands on the route of each message sent.
type tNoteLink struct {
	*TRPCClient
	routes chan string
}

func (l *tNoteLink) Send(msg *msgjson.Message) error {
	l.routes <- msg.Route
	return nil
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
	rig.storage.setRatioData(&ratioData{})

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
			{0, 1, []string{penaltyNote, tierNote}},
			{0, 0, []string{scoreNote}},
		}},
		{"exactly to it", 1, []int32{-4, -4}, 5, -18, []step{
			{0, 1, []string{penaltyNote, tierNote}},
			{0, 0, []string{scoreNote}},
		}},
		{"still tier 1", 2, []int32{-11, -4}, 2, -19, []step{
			{1, 0, []string{tierNote}},
			{1, 0, []string{scoreNote}},
		}},
		{"the second penalty", 2, []int32{-11, -11, -11, -4}, 1, -39, []step{
			{0, 1, []string{penaltyNote, tierNote}},
			{0, 0, []string{scoreNote}},
		}},
		{"below tier 1, one more penalty", 1, []int32{-11, -11, -11}, 2, -37, []step{
			{0, 0, []string{scoreNote}}, // -39
			{-1, 1, []string{penaltyNote, tierNote}},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig.storage.setBondTier(tt.bondTier)
			rig.storage.userMatchOutcomes, rig.storage.userPreimageResults = nil, nil
			for _, score := range tt.fails {
				rig.storage.userMatchOutcomes = append(rig.storage.userMatchOutcomes,
					newMatchOutcome(fails[score], randomMatchID(), true, 7, nextTime()))
			}
			for range tt.misses {
				rig.storage.userPreimageResults = append(rig.storage.userPreimageResults, newPreimageResult(true, nextTime()))
			}
			user := tNewUser(t)
			rig.signer.sig = user.randomSignature()
			var unbooked int
			rig.mgr.unbookFun = func(acctID account.AccountID) {
				if acctID == user.acctID {
					unbooked++
				}
			}
			link := &tNoteLink{user.conn, make(chan string, 10)}
			if err := rig.mgr.handleConnect(link, queueUser(t, user)); err != nil {
				t.Fatal(err)
			}
			<-link.routes // the connect response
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
				// Each miss ends with a note about the tier or else the score.
				var notes []string
				for len(notes) == 0 || notes[len(notes)-1] == penaltyNote {
					select {
					case route := <-link.routes:
						notes = append(notes, route)
						continue
					case <-time.After(5 * time.Second):
					}
					break
				}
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
