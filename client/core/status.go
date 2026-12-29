// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
)

// statusResolutionID is just a string with the basic information about a match.
// This is used often while logging during status resolution.
func statusResolutionID(dc *dexConnection, trade *trackedTrade, match *matchTracker) string {
	return fmt.Sprintf("host = %s, order = %s, match = %s", dc.acct.host, trade.ID(), match)
}

// resolveMatchConflicts attempts to resolve conflicts between the server's
// reported match status and our own. This involves a 'match_status' request to
// the server and possibly some wallet operations. ResolveMatchConflicts will
// block until resolution is complete, with the exception of the resolvers that
// perform asynchronous contract auditing. Trades are processed concurrently,
// with matches resolved sequentially for a given trade.
func (c *Core) resolveMatchConflicts(dc *dexConnection, statusConflicts map[order.OrderID]*matchStatusConflict) {

	statusRequests := make([]*msgjson.MatchRequest, 0, len(statusConflicts))
	for _, conflict := range statusConflicts {
		for _, match := range conflict.matches {
			statusRequests = append(statusRequests, matchRequest(conflict.trade, match))
		}
	}

	resMap, err := requestMatchStatuses(c.ctx, dc, statusRequests)
	if err != nil {
		c.log.Error(err)
		return
	}

	var wg sync.WaitGroup
	for _, conflict := range statusConflicts {
		wg.Add(1)
		go func(trade *trackedTrade, matches []*matchTracker) {
			defer wg.Done()
			trade.mtx.Lock()
			defer trade.mtx.Unlock()
			for _, match := range matches {
				if srvData := resMap[match.MatchID]; srvData != nil {
					c.resolveConflictWithServerData(dc, trade, match, srvData)
					continue
				}
				// Server reported the match as active in the connect response,
				// but it was revoked in the short period since then.
				c.log.Errorf("Server did not report a status for match during resolution. %s",
					statusResolutionID(dc, trade, match))
				// revokeMatch only returns an error for a missing match ID, and
				// we already checked in compareServerMatches.
				_ = trade.revokeMatch(match.MatchID, false)
			}
		}(conflict.trade, conflict.matches)
	}

	wg.Wait()
}

func matchRequest(trade *trackedTrade, match *matchTracker) *msgjson.MatchRequest {
	return &msgjson.MatchRequest{
		Base:    trade.Base(),
		Quote:   trade.Quote(),
		MatchID: match.MatchID[:],
	}
}

// requestMatchStatuses asks the server for the status of matches. It returns at
// once if the context ends.
func requestMatchStatuses(ctx context.Context, dc *dexConnection, reqs []*msgjson.MatchRequest) (map[order.MatchID]*msgjson.MatchStatusResult, error) {
	var msgStatuses []*msgjson.MatchStatusResult
	errChan := make(chan error, 1)
	go func() {
		errChan <- sendRequest(dc.WsConn, msgjson.MatchStatusRoute, reqs, &msgStatuses, DefaultResponseTimeout)
	}()
	var err error
	select {
	case err = <-errChan:
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err == nil && slices.Contains(msgStatuses, nil) {
		err = errors.New("null match status")
	}
	if err != nil {
		return nil, fmt.Errorf("match_status request error for %s requesting %d match statuses: %w",
			dc.acct.host, len(reqs), err)
	}

	// Index the matches by match ID.
	resMap := make(map[order.MatchID]*msgjson.MatchStatusResult, len(msgStatuses))
	for _, msgStatus := range msgStatuses {
		var matchID order.MatchID
		copy(matchID[:], msgStatus.MatchID)
		resMap[matchID] = msgStatus
	}
	return resMap, nil
}

// askActiveMatches asks the server, in the background, whether matches that are
// ready for our swap are still active, and ticks the trade again on an answer. A
// match that was revoked, or that the server has in another status, is settled
// as after a login. Without an answer no swap goes out, and the next tick asks
// again. Only one question runs for a trade at a time.
//
// Each match has a question of its own: the server gives no answer at all if its
// DB fails for one match, and an answer has the counterparty's transaction, so one
// for many matches could be too large for the connection.
//
// This method accesses match fields and MUST be called with the trackedTrade
// mutex lock held for reads.
func (c *Core) askActiveMatches(t *trackedTrade, matches []*matchTracker) {
	t.activeAskMtx.Lock()
	defer t.activeAskMtx.Unlock()
	if t.endActiveAsk != nil {
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	t.endActiveAsk = cancel

	statuses := make(map[*matchTracker]order.MatchStatus, len(matches))
	for _, match := range matches {
		statuses[match] = match.Status
	}

	go func() {
		var answered, revoked bool
		for match, status := range statuses {
			asked := time.Now().Round(0) // the wall clock, see knownActive
			resMap, err := requestMatchStatuses(ctx, t.dc, []*msgjson.MatchRequest{matchRequest(t, match)})
			if err == nil {
				answered = true
				revoked = c.settleActiveMatch(t, match, status, resMap[match.MatchID], asked) || revoked
				continue
			}
			if ctx.Err() == nil {
				c.log.Errorf("No swap for match %s of order %s yet: %v", match, t.ID(), err)
			}
			if srvErr := (*msgjson.Error)(nil); !errors.As(err, &srvErr) {
				break // no reply, so do not wait for one to each question
			}
		}

		t.activeAskMtx.Lock()
		cancel()
		t.endActiveAsk = nil
		t.activeAskMtx.Unlock()

		if !answered || c.ctx.Err() != nil {
			return
		}
		assets, err := c.tick(t)
		if err != nil {
			c.log.Errorf("tick error for order %v: %v", t.ID(), err)
		}
		if revoked {
			assets.count(t.fromAssetID) // for the unlocked coins
		}
		c.updateBalances(assets)
	}()
}

// stopActiveAsk ends the running question of askActiveMatches, if any.
func (t *trackedTrade) stopActiveAsk() {
	t.activeAskMtx.Lock()
	defer t.activeAskMtx.Unlock()
	if t.endActiveAsk != nil {
		t.endActiveAsk()
	}
}

// settleActiveMatch handles the server's answer about a match, nil if it does
// not list the match. status was ours at the time of asking. The return is
// whether this has revoked the match.
func (c *Core) settleActiveMatch(t *trackedTrade, match *matchTracker, status order.MatchStatus,
	srvData *msgjson.MatchStatusResult, asked time.Time) (revoked bool) {

	release, err := c.holdStop() // a revoked match is stored
	if err != nil {
		return false
	}
	defer release()

	t.mtx.Lock()
	defer t.mtx.Unlock()
	if match.Status != status || match.MetaData.Proof.IsRevoked() {
		return false // it has moved on meanwhile
	}
	fromServer := false
	switch {
	case srvData == nil:
		c.log.Errorf("Server did not report a status for the match. %s", statusResolutionID(t.dc, t, match))
	case srvData.Active && order.MatchStatus(srvData.Status) == status:
		match.exceptionMtx.Lock()
		match.activeAsked = asked
		match.exceptionMtx.Unlock()
		return false
	case !srvData.Active && order.MatchStatus(srvData.Status) < order.MatchComplete:
		fromServer = true
	default:
		c.resolveConflictWithServerData(t.dc, t, match, srvData)
		if !match.MetaData.Proof.IsRevoked() {
			return false
		}
	}
	_ = t.revokeMatch(match.MatchID, fromServer) // errors only for an unknown match
	return true
}

// The matchConflictResolver is unique to a MatchStatus pair and handles
// attempts to resolve a conflict between our match state and the state reported
// by the server. A matchConflictResolver may update the MetaMatch, but need
// not save the changes to persistent storage. Changes will be saved by
// resolveConflictWithServerData.
type matchConflictResolver func(*dexConnection, *trackedTrade, *matchTracker, *msgjson.MatchStatusResult)

// conflictResolvers are the resolvers specified for each MatchStatus combo.
var conflictResolvers = []struct {
	ours, servers order.MatchStatus
	resolver      matchConflictResolver
}{
	// Our status         Server's status      Resolver
	{order.NewlyMatched, order.MakerSwapCast, resolveMissedMakerAudit},
	{order.MakerSwapCast, order.NewlyMatched, resolveServerMissedMakerInit},
	{order.MakerSwapCast, order.TakerSwapCast, resolveMissedTakerAudit},
	{order.TakerSwapCast, order.MakerSwapCast, resolveServerMissedTakerInit},
	{order.TakerSwapCast, order.MakerRedeemed, resolveMissedMakerRedemption},
	{order.MakerRedeemed, order.TakerSwapCast, resolveServerMissedMakerRedeem},
	{order.MakerRedeemed, order.MatchComplete, resolveMatchComplete},
	{order.MatchComplete, order.MakerRedeemed, resolveServerMissedTakerRedeem},
	{order.MatchConfirmed, order.MakerRedeemed, resolveServerMissedTakerRedeem},
}

// conflictResolver is a getter for a matchConflictResolver for the specified
// MatchStatus combination. If there is no resolver for this combination, a
// nil resolver will be returned.
func conflictResolver(ours, servers order.MatchStatus) matchConflictResolver {
	for _, r := range conflictResolvers {
		if r.ours == ours && r.servers == servers {
			return r.resolver
		}
	}
	return nil
}

// resolveConflictWithServerData compares the match status with the server's
// match_status data. The trackedTrade.mtx is locked for the duration of
// resolution. If the conflict cannot be resolved, the match will be
// self-revoked, unless it is a missed audit that did not refuse the contract.
func (c *Core) resolveConflictWithServerData(dc *dexConnection, trade *trackedTrade, match *matchTracker, srvData *msgjson.MatchStatusResult) {
	srvStatus := order.MatchStatus(srvData.Status)
	if srvStatus < order.MatchComplete && !srvData.Active {
		// Server has revoked the match. We'll still go through
		// resolveConflictWithServerData to collect any extra data the
		// server has, but setting ServerRevoked will prevent us from
		// trying to update the state with the server.
		match.MetaData.Proof.ServerRevoked = true
	}

	if srvStatus == match.Status || match.MetaData.Proof.IsRevoked() {
		// On startup, there's no chance for a tick between the connect request
		// and the match_status request, so this would be unlikely. But if not
		// during startup, and a tick has snuck in and resolved our status
		// conflict already (either by refunding or via resendPendingRequests),
		// that's OK.
		return
	}

	logID := statusResolutionID(dc, trade, match)

	if txDataMissing(match, srvData) {
		c.log.Warnf("The server has no transaction for the counterparty's contract yet. %s", logID)
		c.askForTxDataLater(dc, trade, match)
		return
	}

	if resolver := conflictResolver(match.Status, srvStatus); resolver != nil {
		resolver(dc, trade, match, srvData)
	} else {
		// We don't know how to handle this. Self-revoke the match. This condition
		// would be virtually impossible, because it would mean that the client
		// and server were at least two steps out of sync. No swapErr: it would
		// keep us from redeeming.
		match.MetaData.Proof.SelfRevoked = true
		c.log.Errorf("status conflict (%s -> %s) has no handler. %s", match.Status, srvStatus, logID)
	}

	// Store and match data updates in the DB.
	err := c.db.UpdateMatch(&match.MetaMatch)
	if err != nil {
		c.log.Errorf("error updating database after successful match resolution for %s: %v", logID, err)
	}
}

// txDataMissing is whether we missed the audit of the counterparty's contract, and
// the server has the contract now, but not its transaction: its node failed, or
// was slow. The match has to wait for it, though our wallet might find the
// contract by itself: only the audit stores the transaction, and without it the
// wallet might not find the contract after a restart.
func txDataMissing(match *matchTracker, srvData *msgjson.MatchStatusResult) bool {
	switch ours, servers := match.Status, order.MatchStatus(srvData.Status); {
	case match.Side == order.Taker && ours == order.NewlyMatched && servers == order.MakerSwapCast:
		return len(srvData.MakerContract) != 0 && len(srvData.MakerTxData) == 0
	case match.Side == order.Maker && ours == order.MakerSwapCast && servers == order.TakerSwapCast:
		return len(srvData.TakerContract) != 0 && len(srvData.TakerTxData) == 0
	}
	return false
}

// txDataRetry is how long after an answer without the counterparty's transaction
// the server is asked again.
var txDataRetry = 30 * time.Second

// askForTxDataLater asks the server for the status of a match once more, unless
// the match has moved on by then, and again if the request fails. After a lost
// connection or a logout it is the next login that asks.
//
// This method MUST be called with the trackedTrade mutex lock held.
func (c *Core) askForTxDataLater(dc *dexConnection, trade *trackedTrade, match *matchTracker) {
	match.txDataWaits++
	wait, status, retry := match.txDataWaits, match.Status, time.After(txDataRetry)
	connLosses := atomic.LoadUint32(&dc.connLosses)
	loggedOut := func() bool {
		return atomic.LoadUint32(&dc.connLosses) != connLosses || !dc.acct.authed() || dc.acct.locked()
	}
	go func() {
		select {
		case <-retry:
		case <-c.ctx.Done():
			return
		}
		trade.mtx.Lock()
		movedOn := match.Status != status || match.MetaData.Proof.IsRevoked()
		last := match.txDataWaits == wait
		trade.mtx.Unlock()
		if movedOn || !last || loggedOut() {
			return
		}
		asked := time.Now().Round(0)
		resMap, err := requestMatchStatuses(c.ctx, dc, []*msgjson.MatchRequest{matchRequest(trade, match)})
		if err != nil {
			c.log.Error(err)
			if c.ctx.Err() == nil && !loggedOut() {
				trade.mtx.Lock()
				if match.Status == status && !match.MetaData.Proof.IsRevoked() {
					c.askForTxDataLater(dc, trade, match)
				}
				trade.mtx.Unlock()
			}
			return
		}
		if c.settleActiveMatch(trade, match, status, resMap[match.MatchID], asked) {
			c.updateBalances(assetMap{trade.Base(): struct{}{}, trade.Quote(): struct{}{}})
		}
	}()
}

// resolveMissedAudit audits the counterparty's contract from the server's
// match_status data, in the background, unless that is under way: the server can
// tell us of the same swap at each login and each tick, and the audit may wait
// long for the contract or for our wallet.
//
// This function MUST be called with the trackedTrade mutex lock held.
func resolveMissedAudit(dc *dexConnection, trade *trackedTrade, match *matchTracker, coinID, contract, txData []byte) {
	swap := slices.Concat(coinID, contract, txData)
	if bytes.Equal(match.statusAudit, swap) {
		return
	}
	match.statusAudit = swap
	status, logID := match.Status, statusResolutionID(dc, trade, match)
	go func() {
		err := trade.auditContract(match, coinID, contract, txData)
		trade.mtx.Lock()
		defer trade.mtx.Unlock()
		if bytes.Equal(match.statusAudit, swap) {
			match.statusAudit = nil
		}
		if err == nil {
			return
		}
		dc.log.Errorf("auditContract error during match status resolution. %s: %v", logID, err)
		if !errors.Is(err, errAuditRefused) {
			return // most likely not found, or no way to look: the next audit may pass
		}
		if match.Status != status {
			return // moved on by another audit meanwhile
		}
		match.MetaData.Proof.SelfRevoked = true
		err = trade.db.UpdateMatch(&match.MetaMatch)
		if err != nil {
			dc.log.Errorf("Error updating database for match %s: %v", match, err)
		}
	}()
}

// resolveMissedMakerAudit is a matchConflictResolver to handle the case when
// our status is NewlyMatched, but the server is at MakerSwapCast. If we are the
// taker, we likely missed an audit request and we can process the match_status
// data to get caught up.
func resolveMissedMakerAudit(dc *dexConnection, trade *trackedTrade, match *matchTracker, srvData *msgjson.MatchStatusResult) {
	logID := statusResolutionID(dc, trade, match)
	var err error
	defer func() {
		if err != nil {
			match.MetaData.Proof.SelfRevoked = true
			dc.log.Error(err)
		}
	}()

	// We can handle this if we're the taker.
	if match.Side == order.Maker {
		err = fmt.Errorf("Server is reporting match in MakerSwapCast, but we're the maker and haven't sent a swap. %s", logID)
		return
	}
	// We probably missed an audit request.
	if len(srvData.MakerSwap) == 0 {
		err = fmt.Errorf("Server is reporting a match with status MakerSwapCast, but didn't include a coin ID for the swap. %s", logID)
		return
	}
	if len(srvData.MakerContract) == 0 {
		err = fmt.Errorf("Server is reporting a match with status MakerSwapCast, but didn't include the contract data. %s", logID)
		return
	}

	resolveMissedAudit(dc, trade, match, srvData.MakerSwap, srvData.MakerContract, srvData.MakerTxData)
}

// resolveMissedTakerAudit is a matchConflictResolver to handle the case when
// our status is MakerSwapCast, but the server is at TakerSwapCast. If we are
// the maker, we likely missed an audit request and we can process the
// match_status data to get caught up.
func resolveMissedTakerAudit(dc *dexConnection, trade *trackedTrade, match *matchTracker, srvData *msgjson.MatchStatusResult) {
	logID := statusResolutionID(dc, trade, match)
	var err error
	defer func() {
		if err != nil {
			match.MetaData.Proof.SelfRevoked = true
			dc.log.Error(err)
		}
	}()
	// This is nonsensical if we're the taker.
	if match.Side == order.Taker {
		err = fmt.Errorf("Server is reporting match in TakerSwapCast, but we're the taker and haven't sent a swap. %s", logID)
		return
	}
	// We probably missed an audit request.
	if len(srvData.TakerSwap) == 0 {
		err = fmt.Errorf("Server is reporting a match with status TakerSwapCast, but didn't include a coin ID for the swap. %s", logID)
		return
	}
	if len(srvData.TakerContract) == 0 {
		err = fmt.Errorf("Server is reporting a match with status TakerSwapCast, but didn't include the contract data. %s", logID)
		return
	}

	resolveMissedAudit(dc, trade, match, srvData.TakerSwap, srvData.TakerContract, srvData.TakerTxData)
}

// resolveServerMissedMakerInit is a matchConflictResolver to handle the case
// when our status is MakerSwapCast, but the server is at NewlyMatched. If we're
// the maker, we probably encountered an issue while sending our init request,
// so we'll defer to resendPendingRequests to handle it in the next tick.
func resolveServerMissedMakerInit(dc *dexConnection, trade *trackedTrade, match *matchTracker, srvData *msgjson.MatchStatusResult) {
	logID := statusResolutionID(dc, trade, match)
	// If we're not the maker, there's nothing we can do.
	if match.Side != order.Maker {
		dc.log.Errorf("Server reporting no maker swap, but they've already sent us the swap info. self-revoking. %s", logID)
		match.MetaData.Proof.SelfRevoked = true
		return
	}
	// If we don't have a server acknowledgment, that case will be picked up in
	// resendPendingRequests at the next tick.
	if len(match.MetaData.Proof.Auth.InitSig) == 0 {
		return
	}
	// On the other hand, if we do have an acknowledgement from the server,
	// this appears to be a server error, and we should just revoke the match
	// and wait to refund.
	dc.log.Errorf("Server appears to have lost our (maker's) init data after acknowledgement. self-revoking order. %s", logID)
	match.MetaData.Proof.SelfRevoked = true
}

// resolveServerMissedTakerInit is a matchConflictResolver to handle the case
// when our status is TakerSwapCast, but the server is at MakerSwapCast. If
// we're the taker, the server likely missed our init request, so we'll defer to
// resendPendingRequests to handle it in the next tick.
func resolveServerMissedTakerInit(dc *dexConnection, trade *trackedTrade, match *matchTracker, srvData *msgjson.MatchStatusResult) {
	logID := statusResolutionID(dc, trade, match)
	// If we're not the taker, there's nothing we can do.
	if match.Side != order.Taker {
		dc.log.Errorf("Server reporting no taker swap, but they've already sent us the swap info. self-revoking. %s", logID)
		match.MetaData.Proof.SelfRevoked = true
		return
	}
	// If we don't have a server acknowledgment, that case will be picked up in
	// resendPendingRequests at the next tick.
	if len(match.MetaData.Proof.Auth.InitSig) == 0 {
		return
	}
	// On the other hand, if we do have an acknowledgement from the server,
	// this appears to be a server error, and we should just revoke the match
	// and wait to refund.
	dc.log.Errorf("Server appears to have lost our (taker's) init data after acknowledgement. self-revoking order. %s", logID)
	match.MetaData.Proof.SelfRevoked = true
}

// resolveMissedMakerRedemption is a matchConflictResolver to handle the case
// when our status is TakerSwapCast, but the server is at MakerRedeemed. If
// we're the taker, we probably missed the redemption request from the server,
// and we can process the match_status data to get caught up.
func resolveMissedMakerRedemption(dc *dexConnection, trade *trackedTrade, match *matchTracker, srvData *msgjson.MatchStatusResult) {
	logID := statusResolutionID(dc, trade, match)
	var err error
	defer func() {
		if err != nil {
			match.MetaData.Proof.SelfRevoked = true
			dc.log.Error(err)
		}
	}()
	// If we're the maker, this state is nonsense. Just revoke the match for
	// good measure.
	if match.Side == order.Maker {
		coinStr, _ := asset.DecodeCoinID(trade.wallets.toWallet.AssetID, srvData.MakerRedeem)
		err = fmt.Errorf("server reported match status MakerRedeemed, but we're the maker and we don't have redemption data."+
			" self-revoking. %s, reported coin = %s", logID, coinStr)
		return
	}
	// If we're the taker, grab the redemption data and progress the status.
	if len(srvData.MakerRedeem) == 0 {
		err = fmt.Errorf("Server reporting status MakerRedeemed, but not reporting "+
			"a redemption coin ID. self-revoking. %s", logID)
		return
	}
	if len(srvData.Secret) == 0 {
		err = fmt.Errorf("Server reporting status MakerRedeemed, but not reporting "+
			"a secret. self-revoking. %s", logID)
		return
	}
	if err = trade.processMakersRedemption(match, srvData.MakerRedeem, srvData.Secret); err != nil {
		err = fmt.Errorf("error processing maker's redemption data during match status resolution. "+
			"self-revoking. %s", logID)
	}
}

// resolveMatchComplete is a matchConflictResolver to handle the case when our
// status is MakerRedeemed, but the server is at MatchComplete. Since the server
// does not send redemption requests to the maker following taker redeem, this
// indicates the match status was just not updated after sending our redeem.
func resolveMatchComplete(dc *dexConnection, trade *trackedTrade, match *matchTracker, srvData *msgjson.MatchStatusResult) {
	logID := statusResolutionID(dc, trade, match)
	// If we're the taker, this state is nonsense. Just revoke the match for
	// good measure.
	if match.Side == order.Taker {
		match.MetaData.Proof.SelfRevoked = true
		coinStr, _ := asset.DecodeCoinID(trade.wallets.toWallet.AssetID, srvData.TakerRedeem)
		dc.log.Error("server reported match status MatchComplete, but we're the taker and we don't have redemption data."+
			" self-revoking. %s, reported coin = %s", logID, coinStr)
		return
	}
	// As maker, set it to MatchComplete. We no longer expect to receive taker
	// redeem info.
	dc.log.Warnf("Server reporting MatchComplete while we (maker) have it as MakerRedeemed. Resolved. Detail: %v", logID)
	match.Status = order.MatchComplete
}

// resolveServerMissedMakerRedeem is a matchConflictResolver to handle the case
// when our status is MakerRedeemed, but the server is at TakerSwapCast. If
// we're the maker, the server probably missed our redeem request, so we'll
// defer to resendPendingRequests to handle it in the next tick.
func resolveServerMissedMakerRedeem(dc *dexConnection, trade *trackedTrade, match *matchTracker, srvData *msgjson.MatchStatusResult) {
	logID := statusResolutionID(dc, trade, match)
	// If we're not the maker, we can't do anything about this.
	if match.Side != order.Maker {
		dc.log.Errorf("server reporting no maker redeem, but they've already sent us the redemption info. self-revoking. %s", logID)
		match.MetaData.Proof.SelfRevoked = true
		return
	}
	// We are the maker, if we don't have an ack from the server, this will be
	// picked up in resendPendingRequests during the next tick.
	if len(match.MetaData.Proof.Auth.RedeemSig) == 0 {
		return
	}
	// Otherwise, it appears that the server has acked, and then lost our redeem
	// data. Just revoke.
	dc.log.Errorf("server reporting no maker redeem, but we are the maker and we have a valid ack. self-revoking. %s", logID)
	match.MetaData.Proof.SelfRevoked = true
}

// resolveServerMissedTakerRedeem is a matchConflictResolver to handle the case
// when our status is MatchComplete, but the server is at MakerRedeemed. If
// we're the taker, the server probably missed our redeem request, so we'll
// defer to resendPendingRequests to handle it in the next tick.
func resolveServerMissedTakerRedeem(dc *dexConnection, trade *trackedTrade, match *matchTracker, srvData *msgjson.MatchStatusResult) {
	logID := statusResolutionID(dc, trade, match)
	// If we're the Maker, we really are done. The server is in MakerRedeemed as
	// it's waiting on the taker.
	if match.Side == order.Maker {
		return
	}
	// We are the taker. If we don't have an ack from the server, this will be
	// picked up in resendPendingRequests during the next tick.
	if len(match.MetaData.Proof.Auth.RedeemSig) == 0 {
		return
	}
	// Otherwise, it appears that the server has acked, and then lost our redeem
	// data. Just revoke.
	dc.log.Errorf("server reporting no taker redeem, but we are the taker and we have a valid ack. self-revoking. %s", logID)
	match.MetaData.Proof.SelfRevoked = true
}
