//go:build !harness && !botlive

package core

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
)

// tContractsDB answers MatchesForCounterContract late, or with an error.
type tContractsDB struct {
	db.DB
	delay time.Duration
	err   error
}

func (d *tContractsDB) MatchesForCounterContract(contract []byte) ([]*db.MetaMatch, error) {
	matches, err := d.DB.MatchesForCounterContract(contract)
	time.Sleep(d.delay)
	return matches, errors.Join(err, d.err)
}

// UpdateMatch stores as late as MatchesForCounterContract answers.
func (d *tContractsDB) UpdateMatch(m *db.MetaMatch) error {
	time.Sleep(d.delay)
	return d.DB.UpdateMatch(m)
}

// newTOtherMatch creates a match of another order, on another server, that waits
// for the audit of the counterparty's contract, for which the wallet finds the
// contract of a. The matches are in one database, which is returned.
func newTOtherMatch(t *testing.T, a *tAudit, side order.MatchSide) (*tAudit, *tContractsDB) {
	t.Helper()
	b, _ := newTFirstAudit(t, side, nil, 0)
	shared := &tContractsDB{DB: a.store(t)}
	b.tracker.db = shared
	a.tracker.db = shared
	if err := shared.UpdateMatch(&b.match.MetaMatch); err != nil {
		t.Fatal(err)
	}
	info := *b.to.auditInfo
	info.Coin, info.Contract = &tCoin{id: a.coinID, val: info.Coin.Value()}, a.contract
	b.to.auditInfo = &info
	b.coinID, b.contract = a.coinID, a.contract
	b.to.setConfs(b.coinID, tUTXOAssetB.SwapConf, nil)
	return b, shared
}

// TestAuditOtherMatchSwap checks that a swap which another match has already is
// refused, whatever the order and the server of that match, our side in it and how
// it ended, and that nothing is sent for it. Another contract in the same coin
// passes, as an account-based asset can have several swaps in one transaction, and
// so does the same contract in another coin, which is another output to redeem.
func TestAuditOtherMatchSwap(t *testing.T) {
	sides := []order.MatchSide{order.Taker, order.Maker}
	for _, tt := range []struct {
		name    string
		status  order.MatchStatus // of the match that has the contract
		change  func(a, b *tAudit)
		refused bool
	}{
		{"same swap", order.TakerSwapCast, func(_, _ *tAudit) {}, true},
		{"same swap, redeemed but not confirmed", order.MatchComplete, func(_, _ *tAudit) {}, true},
		{"same swap, match ended", order.MatchConfirmed, func(_, _ *tAudit) {}, true},
		{"same swap, after the same contract in another coin", order.MatchConfirmed, func(a, _ *tAudit) {
			// An active match is found before the ended one.
			userMatch, metaData := *a.match.UserMatch, *a.match.MetaData
			userMatch.MatchID, userMatch.Status = ordertest.RandomMatchID(), order.TakerSwapCast
			metaData.Proof.MakerSwap, metaData.Proof.TakerSwap = encode.RandomBytes(36), encode.RandomBytes(36)
			if err := a.tracker.db.UpdateMatch(&db.MetaMatch{UserMatch: &userMatch, MetaData: &metaData}); err != nil {
				panic(err)
			}
		}, true},
		{"same swap, other server and market, revoked and refunded", order.TakerSwapCast, func(a, _ *tAudit) {
			a.match.MetaData.DEX, a.match.MetaData.Base = "other.host", a.match.MetaData.Base+1
			a.match.MetaData.Proof.SelfRevoked, a.match.MetaData.Proof.RefundCoin = true, encode.RandomBytes(36)
			if err := a.tracker.db.UpdateMatch(&a.match.MetaMatch); err != nil {
				panic(err)
			}
		}, true},
		{"same swap, before the same contract in another coin", order.MatchConfirmed, func(a, b *tAudit) {
			userMatch, metaData := *a.match.UserMatch, *a.match.MetaData
			userMatch.MatchID, userMatch.Status = ordertest.RandomMatchID(), order.TakerSwapCast
			b.coinID = encode.RandomBytes(36)
			metaData.Proof.MakerSwap, metaData.Proof.TakerSwap = order.CoinID(b.coinID), order.CoinID(b.coinID)
			if err := a.tracker.db.UpdateMatch(&db.MetaMatch{UserMatch: &userMatch, MetaData: &metaData}); err != nil {
				panic(err)
			}
		}, true},
		{"same match ID", order.TakerSwapCast, func(a, b *tAudit) { b.match.MatchID = a.match.MatchID }, true},
		{"other contract", order.TakerSwapCast, func(_, b *tAudit) { b.contract = encode.RandomBytes(75) }, false},
		{"same contract, other coin", order.TakerSwapCast, func(_, b *tAudit) { b.coinID = encode.RandomBytes(36) }, false},
	} {
		for _, firstSide := range sides {
			for _, side := range sides {
				t.Run(fmt.Sprintf("%s/%v then %v", tt.name, firstSide, side), func(t *testing.T) {
					a := newTAudit(t, firstSide, tt.status)
					b, _ := newTOtherMatch(t, a, side)
					tt.change(a, b)
					b.to.setConfs(b.coinID, tUTXOAssetB.SwapConf, nil)
					status := b.match.Status
					err := b.tracker.auditContract(b.match, b.coinID, b.contract, tAuditTxData)
					if refused := errors.Is(err, errAuditRefused); refused != tt.refused || err != nil && !refused {
						t.Fatalf("refused %t, want %t: %v", refused, tt.refused, err)
					}
					b.rig.core.tick(b.tracker)
					if sent := b.from.swapCounter + b.to.redeemCounter; (sent == 0) != tt.refused {
						t.Errorf("%d swaps and redemptions sent", sent)
					}
					if tt.refused && b.match.Status != status {
						t.Errorf("the match moved on, %s", b.state())
					}
				})
			}
		}
	}
}

// TestAuditOtherMatchSameOrder checks that of two equal matches of one order only
// the first accepts the swap, and that one swap of ours is sent. The second match
// accepts another swap, but does not have it replaced by the first match's.
func TestAuditOtherMatchSameOrder(t *testing.T) {
	a := newTAudit(t, order.Taker, order.NewlyMatched)
	a.allowSwap()
	a.store(t)
	userMatch, metaData := *a.match.UserMatch, *a.match.MetaData
	userMatch.MatchID = ordertest.RandomMatchID()
	second := &matchTracker{prefix: a.match.prefix, trade: a.match.trade, activeAsked: time.Now(),
		MetaMatch: db.MetaMatch{UserMatch: &userMatch, MetaData: &metaData}}
	a.tracker.matches[userMatch.MatchID] = second

	if err := a.tracker.auditContract(a.match, a.coinID, a.contract, tAuditTxData); err != nil {
		t.Fatalf("audit error: %v", err)
	}
	if err := a.tracker.auditContract(second, a.coinID, a.contract, tAuditTxData); !errors.Is(err, errAuditRefused) {
		t.Fatalf("the second match's audit: want a refusal, got %v", err)
	}
	// The first match's own record does not count, nor does a repeated audit.
	if err := a.tracker.checkOtherMatches(a.match, a.coinID, a.contract); err != nil {
		t.Errorf("a match's own contract is refused: %v", err)
	}
	if err := a.tracker.auditContract(a.match, a.coinID, a.contract, tAuditTxData); err != nil {
		t.Errorf("the repeated audit: %v", err)
	}
	a.rig.core.tick(a.tracker)
	if a.from.swapCounter != 1 || len(a.from.lastSwaps[0].Contracts) != 1 {
		t.Fatalf("%d swap transactions, want one with one contract", a.from.swapCounter)
	}

	otherCoinID, otherContract := a.otherContract()
	if err := a.tracker.auditContract(second, otherCoinID, otherContract, tAuditTxData); err != nil {
		t.Fatalf("the second match's own swap: %v", err)
	}
	if err := a.tracker.auditContract(second, a.coinID, a.contract, tAuditTxData); !errors.Is(err, errAuditRefused) {
		t.Fatalf("the first match's swap instead: want a refusal, got %v", err)
	}
	if !bytes.Equal(second.MetaData.Proof.CounterContract, otherContract) {
		t.Fatal("the second match's swap is replaced")
	}
}

// TestAuditOtherMatchAtOnce checks that of two audits at the same time that name
// one contract for matches of two orders only one passes.
func TestAuditOtherMatchAtOnce(t *testing.T) {
	a := newTAudit(t, order.Taker, order.NewlyMatched)
	b, shared := newTOtherMatch(t, a, order.Taker)
	shared.delay = 50 * time.Millisecond
	errs := make(chan error, 2)
	for _, x := range []*tAudit{a, b} {
		go func() { errs <- x.tracker.auditContract(x.match, a.coinID, a.contract, tAuditTxData) }()
	}
	var passed, refused int
	for range 2 {
		switch err := <-errs; {
		case err == nil:
			passed++
		case errors.Is(err, errAuditRefused):
			refused++
		default:
			t.Errorf("audit error: %v", err)
		}
	}
	if passed != 1 || refused != 1 {
		t.Fatalf("%d passed and %d refused, want one each", passed, refused)
	}
}

// TestAuditOtherMatchesUnknown checks that the audit does not pass while the other
// matches cannot be read, that this does not count as a refusal, and that the next
// audit passes.
func TestAuditOtherMatchesUnknown(t *testing.T) {
	a := newTAudit(t, order.Taker, order.NewlyMatched)
	shared := &tContractsDB{DB: a.store(t), err: errors.New("test error")}
	a.tracker.db = shared
	err := a.tracker.auditContract(a.match, a.coinID, a.contract, tAuditTxData)
	if err == nil || errors.Is(err, errAuditRefused) || a.match.Status != order.NewlyMatched {
		t.Fatalf("want another error than a refusal, got %v, %s", err, a.state())
	}
	shared.err = nil
	if err := a.tracker.auditContract(a.match, a.coinID, a.contract, tAuditTxData); err != nil {
		t.Fatalf("the next audit: %v", err)
	}
}
