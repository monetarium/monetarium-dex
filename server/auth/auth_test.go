// This code is available on the terms of the project LICENSE.md file,
// also available online at https://blueoakcouncil.org/license/1.0.0.

package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
	"decred.org/dcrdex/server/account"
	"decred.org/dcrdex/server/comms"
	"decred.org/dcrdex/server/db"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

func noop() {}

func randBytes(l int) []byte {
	b := make([]byte, l)
	rand.Read(b)
	return b
}

var randomMatchID = ordertest.RandomMatchID

type ratioData struct {
	oidsCompleted  []order.OrderID
	timesCompleted []int64
	oidsCancels    []order.OrderID
	oidsCanceled   []order.OrderID
	timesCanceled  []int64
	epochGaps      []int32
}

// TStorage satisfies the Storage interface
type TStorage struct {
	acctInfo            *db.Account
	acctInfoErr         error
	acct                *account.Account
	matches             []*db.MatchData
	matchStatuses       []*db.MatchStatus
	userPreimageResults []*db.PreimageResult
	preimageStatsErr    error
	userMatchOutcomes   []*db.MatchOutcome
	orderStatuses       []*db.OrderStatus
	acctErr             error
	regAddr             string
	regAsset            uint32
	regErr              error
	payErr              error
	bonds               []*db.Bond
	ratio               ratioData
	// If set, the first runs in ActiveUserOrderStatuses, and the second stands
	// in for MatchStatuses.
	duringLogin        func() error
	matchStatusesByMkt func(aid account.AccountID, base, quote uint32, matchIDs []order.MatchID) ([]*db.MatchStatus, error)
}

func (s *TStorage) AccountInfo(account.AccountID) (*db.Account, error) {
	return s.acctInfo, s.acctInfoErr
}
func (s *TStorage) Account(acct account.AccountID, lockTimeThresh time.Time) (*account.Account, []*db.Bond) {
	return s.acct, s.bonds
}
func (s *TStorage) setBondTier(tier uint32) {
	s.bonds = []*db.Bond{{Strength: tier, LockTime: time.Now().Unix() * 2}}
}
func (s *TStorage) CreateAccountWithBond(acct *account.Account, bond *db.Bond) error { return nil }
func (s *TStorage) AddBond(acct account.AccountID, bond *db.Bond) error              { return nil }
func (s *TStorage) DeleteBond(assetID uint32, coinID []byte) error                   { return nil }
func (s *TStorage) FetchPrepaidBond([]byte) (uint32, int64, error) {
	return 1, time.Now().Add(time.Hour * 48).Unix(), nil
}
func (s *TStorage) DeletePrepaidBond(coinID []byte) (err error) { return nil }
func (s *TStorage) StorePrepaidBonds(coinIDs [][]byte, strength uint32, lockTime int64) error {
	return nil
}
func (s *TStorage) CompletedAndAtFaultMatchStats(aid account.AccountID, lastN int) ([]*db.MatchOutcome, error) {
	return s.userMatchOutcomes, nil
}
func (s *TStorage) UserMatchFails(aid account.AccountID, lastN int) ([]*db.MatchFail, error) {
	return nil, nil
}
func (s *TStorage) PreimageStats(user account.AccountID, lastN int) ([]*db.PreimageResult, error) {
	return s.userPreimageResults, s.preimageStatsErr
}
func (s *TStorage) ForgiveMatchFail(mid order.MatchID) (bool, error) {
	return false, nil
}
func (s *TStorage) UserOrderStatuses(aid account.AccountID, base, quote uint32, oids []order.OrderID) ([]*db.OrderStatus, error) {
	return s.orderStatuses, nil
}
func (s *TStorage) ActiveUserOrderStatuses(aid account.AccountID) ([]*db.OrderStatus, error) {
	if s.duringLogin != nil {
		if err := s.duringLogin(); err != nil {
			return nil, err
		}
	}
	var activeOrderStatuses []*db.OrderStatus
	for _, orderStatus := range s.orderStatuses {
		if orderStatus.Status == order.OrderStatusEpoch || orderStatus.Status == order.OrderStatusBooked {
			activeOrderStatuses = append(activeOrderStatuses, orderStatus)
		}
	}
	return activeOrderStatuses, nil
}
func (s *TStorage) AllActiveUserMatches(account.AccountID) ([]*db.MatchData, error) {
	return s.matches, nil
}
func (s *TStorage) MatchStatuses(aid account.AccountID, base, quote uint32, matchIDs []order.MatchID) ([]*db.MatchStatus, error) {
	if s.matchStatusesByMkt != nil {
		return s.matchStatusesByMkt(aid, base, quote, matchIDs)
	}
	return s.matchStatuses, nil
}
func (s *TStorage) CreateAccount(acct *account.Account, assetID uint32, addr string) error {
	s.regAddr = addr
	s.regAsset = assetID
	return s.acctErr
}
func (s *TStorage) setRatioData(dat *ratioData) {
	s.ratio = *dat
}
func (s *TStorage) CompletedUserOrders(aid account.AccountID, _ int) (oids []order.OrderID, compTimes []int64, err error) {
	return s.ratio.oidsCompleted, s.ratio.timesCompleted, nil
}
func (s *TStorage) ExecutedCancelsForUser(aid account.AccountID, _ int) (cancels []*db.CancelRecord, err error) {
	for i := range s.ratio.oidsCanceled {
		cancels = append(cancels, &db.CancelRecord{
			ID:        s.ratio.oidsCancels[i],
			TargetID:  s.ratio.oidsCanceled[i],
			MatchTime: s.ratio.timesCanceled[i],
			EpochGap:  s.ratio.epochGaps[i],
		})
	}
	return cancels, nil
}

// TSigner satisfies the Signer interface
type TSigner struct {
	sig *ecdsa.Signature
	//privKey *secp256k1.PrivateKey
	pubkey *secp256k1.PublicKey
}

// Maybe actually change this to an ecdsa.Sign with a private key instead?
func (s *TSigner) Sign(hash []byte) *ecdsa.Signature { return s.sig }
func (s *TSigner) PubKey() *secp256k1.PublicKey      { return s.pubkey }

type tReq struct {
	msg      *msgjson.Message
	respFunc func(comms.Link, *msgjson.Message)
}

// tRPCClient satisfies the comms.Link interface.
type TRPCClient struct {
	id         uint64
	ip         dex.IPKey
	addr       string
	sendErr    error
	sendRawErr error
	requestErr error
	banished   bool
	sends      []*msgjson.Message
	reqs       []*tReq
	on         uint32
	closed     chan struct{}
}

func (c *TRPCClient) ID() uint64    { return c.id }
func (c *TRPCClient) IP() dex.IPKey { return c.ip }
func (c *TRPCClient) Addr() string  { return c.addr }
func (c *TRPCClient) Authorized()   {}
func (c *TRPCClient) Send(msg *msgjson.Message) error {
	c.sends = append(c.sends, msg)
	return c.sendErr
}
func (c *TRPCClient) SendRaw(b []byte) error {
	if c.sendRawErr != nil {
		return c.sendRawErr
	}
	msg, err := msgjson.DecodeMessage(b)
	if err != nil {
		return err
	}
	c.sends = append(c.sends, msg)
	return nil
}
func (c *TRPCClient) SendError(id uint64, msg *msgjson.Error) {
}
func (c *TRPCClient) Request(msg *msgjson.Message, f func(comms.Link, *msgjson.Message), _ time.Duration, _ func()) error {
	c.reqs = append(c.reqs, &tReq{
		msg:      msg,
		respFunc: f,
	})
	return c.requestErr
}
func (c *TRPCClient) RequestRaw(msgID uint64, rawMsg []byte, f func(comms.Link, *msgjson.Message), expireTime time.Duration, expire func()) error {
	return nil
}

func (c *TRPCClient) Done() <-chan struct{} {
	return c.closed
}
func (c *TRPCClient) Disconnect() {
	if atomic.CompareAndSwapUint32(&c.on, 0, 1) {
		close(c.closed)
	}
}
func (c *TRPCClient) Banish() { c.banished = true }
func (c *TRPCClient) getReq() *tReq {
	if len(c.reqs) == 0 {
		return nil
	}
	req := c.reqs[0]
	c.reqs = c.reqs[1:]
	return req
}
func (c *TRPCClient) getSend() *msgjson.Message {
	if len(c.sends) == 0 {
		return nil
	}
	msg := c.sends[0]
	c.sends = c.sends[1:]
	return msg
}

func (c *TRPCClient) CustomID() string {
	return ""
}

func (c *TRPCClient) SetCustomID(string) {}

var tClientID uint64

func tNewRPCClient() *TRPCClient {
	tClientID++
	return &TRPCClient{
		id:     tClientID,
		ip:     dex.NewIPKey("123.123.123.123"),
		addr:   "addr",
		closed: make(chan struct{}),
	}
}

var tAcctID uint64

func newAccountID() account.AccountID {
	tAcctID++
	ib := make([]byte, 8)
	binary.BigEndian.PutUint64(ib, tAcctID)
	var acctID account.AccountID
	copy(acctID[len(acctID)-8:], ib)
	return acctID
}

type tUser struct {
	conn    *TRPCClient
	acctID  account.AccountID
	privKey *secp256k1.PrivateKey
}

// makes a new user with its own account ID, tRPCClient
func tNewUser(t *testing.T) *tUser {
	t.Helper()
	conn := tNewRPCClient()
	privKey, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("error generating private key: %v", err)
	}
	acctID := account.NewID(privKey.PubKey().SerializeCompressed())
	return &tUser{
		conn:    conn,
		acctID:  acctID,
		privKey: privKey,
	}
}

func (u *tUser) randomSignature() *ecdsa.Signature {
	return ecdsa.Sign(u.privKey, randBytes(32))
}

type testRig struct {
	mgr     *AuthManager
	storage *TStorage
	signer  *TSigner
}

var rig *testRig

type tSignable struct {
	b   []byte
	sig []byte
}

func (s *tSignable) SetSig(b []byte)  { s.sig = b }
func (s *tSignable) SigBytes() []byte { return s.sig }
func (s *tSignable) Serialize() []byte {
	return s.b
}

func signMsg(priv *secp256k1.PrivateKey, msg []byte) []byte {
	hash := sha256.Sum256(msg)
	sig := ecdsa.Sign(priv, hash[:])
	return sig.Serialize()
}

func tNewConnect(user *tUser) *msgjson.Connect {
	return &msgjson.Connect{
		AccountID:  user.acctID[:],
		APIVersion: 0,
		Time:       uint64(time.Now().UnixMilli()),
	}
}

func extractConnectResult(t *testing.T, msg *msgjson.Message) *msgjson.ConnectResult {
	t.Helper()
	if msg == nil {
		t.Fatalf("no response from 'connect' request")
	}
	resp, _ := msg.Response()
	result := new(msgjson.ConnectResult)
	err := json.Unmarshal(resp.Result, result)
	if err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	return result
}

func queueUser(t *testing.T, user *tUser) *msgjson.Message {
	t.Helper()
	rig.storage.acct = &account.Account{ID: user.acctID, PubKey: user.privKey.PubKey()}
	connect := tNewConnect(user)
	sigMsg := connect.Serialize()
	sig := signMsg(user.privKey, sigMsg)
	connect.SetSig(sig)
	msg, _ := msgjson.NewRequest(comms.NextID(), msgjson.ConnectRoute, connect)
	return msg
}

func connectUser(t *testing.T, user *tUser) *msgjson.Message {
	t.Helper()
	return tryConnectUser(t, user, false)
}

func tryConnectUser(t *testing.T, user *tUser, wantErr bool) *msgjson.Message {
	t.Helper()
	connect := queueUser(t, user)
	err := rig.mgr.handleConnect(user.conn, connect)
	if (err != nil) != wantErr {
		t.Fatalf("handleConnect: wantErr=%v, got err=%v", wantErr, err)
	}

	// Check the response.
	respMsg := user.conn.getSend()
	if respMsg == nil {
		t.Fatalf("no response from 'connect' request")
	}
	if respMsg.ID != connect.ID {
		t.Fatalf("'connect' response has wrong ID. expected %d, got %d", connect.ID, respMsg.ID)
	}
	return respMsg
}

func makeEnsureErr(t *testing.T) func(rpcErr *msgjson.Error, tag string, code int) {
	return func(rpcErr *msgjson.Error, tag string, code int) {
		t.Helper()
		if rpcErr == nil {
			t.Fatalf("no error for %s ID", tag)
		}
		if rpcErr.Code != code {
			t.Fatalf("wrong error code for %s. expected %d, got %d: %s",
				tag, code, rpcErr.Code, rpcErr.Message)
		}
	}
}

func waitFor(pred func() bool, timeout time.Duration) (fail bool) {
	tStart := time.Now()
	for {
		if pred() {
			return false
		}
		if time.Since(tStart) > timeout {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var (
	tBondConfs       int64 = 5
	tParseBondTxAcct account.AccountID
	tParseBondTxErr  error
)

func tParseBondTx(assetID uint32, ver uint16, rawTx []byte) (bondCoinID []byte, amt int64,
	lockTime int64, acct account.AccountID, err error) {
	return nil, 0, time.Now().Add(time.Minute).Unix(), tParseBondTxAcct, tParseBondTxErr
}

const (
	tRegFee       uint64 = 500_000_000
	tDexPubKeyHex string = "032e3678f9889206dcea4fc281556c9e543c5d5ffa7efe8d11118b52e29c773f27"
)

var tDexPubKeyBytes = []byte{
	0x03, 0x2e, 0x36, 0x78, 0xf9, 0x88, 0x92, 0x06, 0xdc, 0xea, 0x4f, 0xc2,
	0x81, 0x55, 0x6c, 0x9e, 0x54, 0x3c, 0x5d, 0x5f, 0xfa, 0x7e, 0xfe, 0x8d,
	0x11, 0x11, 0x8b, 0x52, 0xe2, 0x9c, 0x77, 0x3f, 0x27,
}

var tRoutes = make(map[string]comms.MsgHandler)

// tLogLines has what was logged since its last reset.
type tLogLines struct {
	mtx   sync.Mutex
	lines []string
}

var tLog tLogLines

func (l *tLogLines) Write(line []byte) (int, error) {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	l.lines = append(l.lines, string(line))
	return len(line), nil
}

func (l *tLogLines) reset() {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	l.lines = nil
}

func (l *tLogLines) with(part string) (lines []string) {
	l.mtx.Lock()
	defer l.mtx.Unlock()
	for _, line := range l.lines {
		if strings.Contains(line, part) {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestMain(m *testing.M) {
	doIt := func() int {
		UseLogger(dex.NewLogger("AUTH_TEST", dex.LevelTrace, io.MultiWriter(os.Stdout, &tLog)))
		ctx, shutdown := context.WithCancel(context.Background())
		defer shutdown()
		storage := &TStorage{}
		// secp256k1.PrivKeyFromBytes
		dexKey, _ := secp256k1.ParsePubKey(tDexPubKeyBytes)
		signer := &TSigner{pubkey: dexKey}
		authMgr := NewAuthManager(&Config{
			Storage:    storage,
			Signer:     signer,
			BondExpiry: 86400,
			BondAssets: map[string]*msgjson.BondAsset{
				"dcr": {
					Version: 0,
					ID:      42,
					Confs:   uint32(tBondConfs),
					Amt:     tRegFee * 10,
				},
			},
			BondTxParser:    tParseBondTx,
			UserUnbooker:    func(account.AccountID) {},
			MiaUserTimeout:  90 * time.Second, // TODO: test
			CancelThreshold: 0.9,
			TxDataSources:   make(map[uint32]TxDataSource),
			Route: func(route string, handler comms.MsgHandler) {
				tRoutes[route] = handler
			},
		})
		go authMgr.Run(ctx)
		rig = &testRig{
			storage: storage,
			signer:  signer,
			mgr:     authMgr,
		}
		return m.Run()
	}

	os.Exit(doIt())
}

func userMatchData(takerUser account.AccountID) (*db.MatchData, *order.UserMatch) {
	var baseRate, quoteRate uint64 = 123, 73
	side := order.Taker
	takerSell := true
	feeRateSwap := baseRate // user is selling

	anyID := newAccountID()
	var mid order.MatchID
	copy(mid[:], anyID[:])
	anyID = newAccountID()
	var oid order.OrderID
	copy(oid[:], anyID[:])
	takerUserMatch := &order.UserMatch{
		OrderID:     oid,
		MatchID:     mid,
		Quantity:    1,
		Rate:        2,
		Address:     "makerSwapAddress", // counterparty
		Status:      order.MakerRedeemed,
		Side:        side,
		FeeRateSwap: feeRateSwap,
	}

	var oid2 order.OrderID
	anyID = newAccountID()
	copy(oid2[:], anyID[:])
	matchData := &db.MatchData{
		ID:        mid,
		Taker:     oid,
		TakerAcct: takerUser,
		TakerAddr: "takerSwapAddress",
		TakerSell: takerSell,
		Maker:     oid2,
		MakerAcct: newAccountID(),
		MakerAddr: takerUserMatch.Address,
		Epoch: order.EpochID{
			Dur: 10000,
			Idx: 132412342,
		},
		Quantity:  takerUserMatch.Quantity,
		Rate:      takerUserMatch.Rate,
		BaseRate:  baseRate,
		QuoteRate: quoteRate,
		Active:    true,
		Status:    takerUserMatch.Status,
	}

	//matchTime := matchData.Epoch.End()
	return matchData, takerUserMatch
}

func TestGraceLimit(t *testing.T) {
	tests := []struct {
		name      string
		thresh    float64
		wantLimit int
	}{
		{"0.99 => 99", 0.99, 99}, // 98.99999999999991
		{"0.98 => 49", 0.98, 49}, // 48.99999999999996
		{"0.96 => 24", 0.96, 24}, // 23.99999999999998
		{"0.95 => 19", 0.95, 19}, // 18.999999999999982
		{"0.9 => 9", 0.9, 9},     // 9.000000000000002
		{"0.875 => 7", 0.875, 7}, // exact
		{"0.8 => 4", 0.8, 4},     // 4.000000000000001
		{"0.75 => 3", 0.75, 3},   // exact
		{"0.5 => 1", 0.5, 1},     // exact
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			auth := &AuthManager{
				cancelThresh: tt.thresh,
			}
			got := auth.GraceLimit()
			if got != tt.wantLimit {
				t.Errorf("incorrect grace limit. got %d, want %d", got, tt.wantLimit)
			}
		})
	}
}

var t0 = int64(1601418963000)

func nextTime() int64 {
	t0 += 10
	return t0
}

func newMatchOutcome(status order.MatchStatus, mid order.MatchID, fail bool, val uint64, t int64) *db.MatchOutcome {
	switch status {
	case order.NewlyMatched, order.MakerSwapCast, order.TakerSwapCast:
		if !fail {
			panic("wrong")
		}
	case order.MatchComplete:
		if fail {
			panic("wrong")
		}
	}
	return &db.MatchOutcome{
		Status: status,
		ID:     mid,
		Fail:   fail,
		Time:   t,
		Value:  val,
	}
}

func newPreimageResult(miss bool, t int64) *db.PreimageResult {
	return &db.PreimageResult{
		Miss: miss,
		Time: t,
		ID:   randomOrderID(),
	}
}

func setViolations() (wantScore int32) {
	rig.storage.userMatchOutcomes = []*db.MatchOutcome{
		newMatchOutcome(order.NewlyMatched, randomMatchID(), true, 7, nextTime()),
		newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()), // success
		newMatchOutcome(order.NewlyMatched, randomMatchID(), true, 7, nextTime()),
		newMatchOutcome(order.MakerSwapCast, randomMatchID(), true, 7, nextTime()), // noSwapAsTaker at index 3
		newMatchOutcome(order.TakerSwapCast, randomMatchID(), true, 7, nextTime()),
		newMatchOutcome(order.MakerRedeemed, randomMatchID(), false, 7, nextTime()), // success (for maker)
		newMatchOutcome(order.MakerRedeemed, randomMatchID(), true, 7, nextTime()),
		newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()), // success
		newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()), // success
	}
	t0 -= 4000
	rig.storage.userPreimageResults = []*db.PreimageResult{newPreimageResult(true, nextTime())}
	for range rig.storage.userMatchOutcomes {
		rig.storage.userPreimageResults = append(rig.storage.userPreimageResults, newPreimageResult(false, nextTime()))
	}
	return 4*successScore + 1*preimageMissScore +
		2*noSwapAsMakerScore + noSwapAsTakerScore + noRedeemAsMakerScore + 1*noRedeemAsTakerScore
}

func clearViolations() {
	rig.storage.userMatchOutcomes = []*db.MatchOutcome{}
}

func TestAuthManager_loadUserScore(t *testing.T) {
	// Spot test with all violations set
	wantScore := setViolations()
	defer clearViolations()
	user := tNewUser(t)
	score, err := rig.mgr.loadUserScore(user.acctID)
	if err != nil {
		t.Fatal(err)
	}
	if score != wantScore {
		t.Errorf("wrong score. got %d, want %d", score, wantScore)
	}

	// add one NoSwapAsTaker (match inactive at MakerSwapCast)
	rig.storage.userMatchOutcomes = append(rig.storage.userMatchOutcomes,
		newMatchOutcome(order.MakerSwapCast, randomMatchID(), true, 7, nextTime()))
	wantScore += noSwapAsTakerScore

	score, err = rig.mgr.loadUserScore(user.acctID)
	if err != nil {
		t.Fatal(err)
	}
	if score != wantScore {
		t.Errorf("wrong score. got %d, want %d", score, wantScore)
	}

	tests := []struct {
		name           string
		user           account.AccountID
		matchOutcomes  []*db.MatchOutcome
		preimageMisses []*db.PreimageResult
		wantScore      int32
	}{
		{
			name: "negative",
			user: user.acctID,
			matchOutcomes: []*db.MatchOutcome{
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
			},
			wantScore: 4,
		},
		{
			name:          "nuthin",
			user:          user.acctID,
			matchOutcomes: []*db.MatchOutcome{},
			wantScore:     0,
		},
		{
			name: "balance",
			user: user.acctID,
			matchOutcomes: []*db.MatchOutcome{
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
			},
			preimageMisses: []*db.PreimageResult{
				newPreimageResult(true, nextTime()),
				newPreimageResult(true, nextTime()),
			},
			wantScore: 0,
		},
		{
			name: "tipping red",
			user: user.acctID,
			matchOutcomes: []*db.MatchOutcome{
				newMatchOutcome(order.NewlyMatched, randomMatchID(), true, 7, nextTime()),
				newMatchOutcome(order.MakerSwapCast, randomMatchID(), true, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
				newMatchOutcome(order.NewlyMatched, randomMatchID(), true, 7, nextTime()),
				newMatchOutcome(order.MakerRedeemed, randomMatchID(), true, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
				newMatchOutcome(order.MatchComplete, randomMatchID(), false, 7, nextTime()),
			},
			preimageMisses: []*db.PreimageResult{
				newPreimageResult(true, nextTime()),
				newPreimageResult(false, nextTime()),
			},
			wantScore: 2*noSwapAsMakerScore + 1*noSwapAsTakerScore + 0*noRedeemAsMakerScore +
				1*noRedeemAsTakerScore + 1*preimageMissScore + 5*successScore,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rig.storage.userMatchOutcomes = tt.matchOutcomes
			rig.storage.userPreimageResults = tt.preimageMisses
			score, err := rig.mgr.loadUserScore(tt.user)
			if err != nil {
				t.Fatalf("got err: %v", err)
			}
			if score != tt.wantScore {
				t.Errorf("incorrect user score. got %d, want %d", score, tt.wantScore)
			}
		})
	}
}

func TestConnect(t *testing.T) {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()

	// Before connecting, put an activeOrder and activeMatch in storage.
	matchData, userMatch := userMatchData(user.acctID)
	matchTime := matchData.Epoch.End()

	rig.storage.orderStatuses = []*db.OrderStatus{
		{
			ID:     userMatch.OrderID,
			Status: order.OrderStatusBooked,
		},
	}
	defer func() { rig.storage.orderStatuses = nil }()

	rig.storage.matches = []*db.MatchData{matchData}
	defer func() { rig.storage.matches = nil }()

	epochGaps := []int32{1} // penalized

	rig.storage.setRatioData(&ratioData{
		oidsCompleted:  []order.OrderID{{0x1}},
		timesCompleted: []int64{1234},
		oidsCancels:    []order.OrderID{{0x2}},
		oidsCanceled:   []order.OrderID{{0x1}},
		timesCanceled:  []int64{1235},
		epochGaps:      epochGaps,
	}) // 1:1 = 50%
	defer rig.storage.setRatioData(&ratioData{}) // clean slate

	// TODO: update tests now that there is are no close/ban and unban
	// operations, instead an integral tier.

	// TODO: update tests now that cancel ratio is part of the score equation
	// rather than a hard close operation.

	/* cancel ratio stuff

	// Close account on connect with failing cancel ratio, and no grace period.
	rig.mgr.cancelThresh = 0.2 // thresh below actual ratio, and no grace period with total/(1+total) = 2/3 = 0.66... > 0.2
	tryConnectUser(t, user, false)
	if rig.storage.closedID != user.acctID {
		t.Fatalf("Expected account %v to be closed on connect, got %v", user.acctID, rig.storage.closedID)
	}

	// Make it a free cancel.
	rig.storage.closedID = account.AccountID{} // unclose the account in db
	epochGaps[0] = 2
	connectUser(t, user)
	if rig.storage.closedID == user.acctID {
		t.Fatalf("Expected account %v to NOT be closed with free cancels, but it was.", user)
	}
	epochGaps[0] = 1

	// Try again just meeting cancel ratio.
	rig.storage.closedID = account.AccountID{} // unclose the account in db
	rig.mgr.cancelThresh = 0.6                 // passable threshold for 1 cancel : 1 completion (0.5)

	connectUser(t, user)
	if rig.storage.closedID == user.acctID {
		t.Fatalf("Expected account %v to NOT be closed on connect, but it was.", user)
	}

	// Add another cancel, bringing cancels to 2, completions 1 for a ratio of
	// 2:1 (2/3 = 0.666...), and total/(1+total) = 3/4 = 0.75 > thresh (0.6), so
	// no grace period.
	rig.storage.ratio.oidsCanceled = append(rig.storage.ratio.oidsCanceled, order.OrderID{0x3})
	rig.storage.ratio.oidsCancels = append(rig.storage.ratio.oidsCancels, order.OrderID{0x4})
	rig.storage.ratio.timesCanceled = append(rig.storage.ratio.timesCanceled, 12341234)
	rig.storage.ratio.epochGaps = append(rig.storage.ratio.epochGaps, 1)

	tryConnectUser(t, user, false)
	if rig.storage.closedID != user.acctID {
		t.Fatalf("Expected account %v to be closed on connect, got %v", user.acctID, rig.storage.closedID)
	}

	// Make one a free cancel.
	rig.storage.closedID = account.AccountID{} // unclose the account in db
	rig.storage.ratio.epochGaps[1] = 2
	connectUser(t, user)
	if rig.storage.closedID == user.acctID {
		t.Fatalf("Expected account %v to NOT be closed with free cancels, but it was.", user)
	}
	rig.storage.ratio.epochGaps[1] = 0

	// Try again just meeting cancel ratio.
	rig.storage.closedID = account.AccountID{} // unclose the account in db
	rig.mgr.cancelThresh = 0.7                 // passable threshold for 2 cancel : 1 completion (0.6666..)

	tryConnectUser(t, user, false)
	if rig.storage.closedID == user.acctID {
		t.Fatalf("Expected account %v to NOT be closed on connect, but it was.", user)
	}

	// Test the grace period (threshold <= total/(1+total) and no completions)
	// 2 cancels, 0 success, 2 total
	rig.mgr.cancelThresh = 0.7             // 2/(1+2) = 0.66.. < threshold
	rig.storage.ratio.timesCompleted = nil // no completions
	rig.storage.ratio.oidsCompleted = nil
	tryConnectUser(t, user, false)
	if rig.storage.closedID == user.acctID {
		t.Fatalf("Expected account %v to NOT be closed on connect, but it was.", user)
	}

	// 3 cancels, 0 success, 3 total => rate = 1.0, exceeds threshold
	rig.mgr.cancelThresh = 0.75 // 3/(1+3) == threshold, still in grace period
	rig.storage.ratio.oidsCanceled = append(rig.storage.ratio.oidsCanceled, order.OrderID{0x4})
	rig.storage.ratio.oidsCancels = append(rig.storage.ratio.oidsCancels, order.OrderID{0x5})
	rig.storage.ratio.timesCanceled = append(rig.storage.ratio.timesCanceled, 12341239)
	rig.storage.ratio.epochGaps = append(rig.storage.ratio.epochGaps, 1)

	tryConnectUser(t, user, false)
	if rig.storage.closedID == user.acctID {
		t.Fatalf("Expected account %v to NOT be closed on connect, but it was.", user)
	}

	*/

	// Connect with a violation score above revocation threshold.
	wantScore := setViolations()
	defer clearViolations()

	if wantScore > rig.mgr.penaltyThreshold {
		t.Fatalf("test score of %v is not at least the revocation threshold of %v, revise the test", wantScore, rig.mgr.penaltyThreshold)
	}

	// Test loadUserScore while here.
	score, err := rig.mgr.loadUserScore(user.acctID)
	if err != nil {
		t.Fatal(err)
	}

	if score != wantScore {
		t.Errorf("wrong score. got %d, want %d", score, wantScore)
	}

	// No error, but Penalize account that was not previously closed.
	tryConnectUser(t, user, false)

	makerSwapCastIdx := 3
	rig.storage.userMatchOutcomes = append(rig.storage.userMatchOutcomes[:makerSwapCastIdx], rig.storage.userMatchOutcomes[makerSwapCastIdx+1:]...)
	wantScore -= noSwapAsTakerScore
	if wantScore <= rig.mgr.penaltyThreshold {
		t.Fatalf("test score of %v is not more than the penalty threshold of %v, revise the test", wantScore, rig.mgr.penaltyThreshold)
	}
	score, err = rig.mgr.loadUserScore(user.acctID)
	if err != nil {
		t.Fatal(err)
	}
	if score != wantScore {
		t.Errorf("wrong score. got %d, want %d", score, wantScore)
	}

	// Connect the user.
	respMsg := connectUser(t, user)
	cResp := extractConnectResult(t, respMsg)
	if len(cResp.ActiveOrderStatuses) != 1 {
		t.Fatalf("no active orders")
	}
	msgOrder := cResp.ActiveOrderStatuses[0]
	if msgOrder.ID.String() != userMatch.OrderID.String() {
		t.Fatal("active order ID mismatch: ", msgOrder.ID.String(), " != ", userMatch.OrderID.String())
	}
	if msgOrder.Status != uint16(order.OrderStatusBooked) {
		t.Fatal("active order Status mismatch: ", msgOrder.Status, " != ", order.OrderStatusBooked)
	}
	if len(cResp.ActiveMatches) != 1 {
		t.Fatalf("no active matches")
	}
	msgMatch := cResp.ActiveMatches[0]
	if msgMatch.OrderID.String() != userMatch.OrderID.String() {
		t.Fatal("active match OrderID mismatch: ", msgMatch.OrderID.String(), " != ", userMatch.OrderID.String())
	}
	if msgMatch.MatchID.String() != userMatch.MatchID.String() {
		t.Fatal("active match MatchID mismatch: ", msgMatch.MatchID.String(), " != ", userMatch.MatchID.String())
	}
	if msgMatch.Quantity != userMatch.Quantity {
		t.Fatal("active match Quantity mismatch: ", msgMatch.Quantity, " != ", userMatch.Quantity)
	}
	if msgMatch.Rate != userMatch.Rate {
		t.Fatal("active match Rate mismatch: ", msgMatch.Rate, " != ", userMatch.Rate)
	}
	if msgMatch.Address != userMatch.Address {
		t.Fatal("active match Address mismatch: ", msgMatch.Address, " != ", userMatch.Address)
	}
	if msgMatch.Status != uint8(userMatch.Status) {
		t.Fatal("active match Status mismatch: ", msgMatch.Status, " != ", userMatch.Status)
	}
	if msgMatch.Side != uint8(userMatch.Side) {
		t.Fatal("active match Side mismatch: ", msgMatch.Side, " != ", userMatch.Side)
	}
	if msgMatch.FeeRateQuote != matchData.QuoteRate {
		t.Fatal("active match quote fee rate mismatch: ", msgMatch.FeeRateQuote, " != ", matchData.QuoteRate)
	}
	if msgMatch.FeeRateBase != matchData.BaseRate {
		t.Fatal("active match base fee rate mismatch: ", msgMatch.FeeRateBase, " != ", matchData.BaseRate)
	}
	if msgMatch.ServerTime != uint64(matchTime.UnixMilli()) {
		t.Fatal("active match time mismatch: ", msgMatch.ServerTime, " != ", uint64(matchTime.UnixMilli()))
	}

	// Send a request to the client.
	type tPayload struct {
		A int
	}
	a5 := &tPayload{A: 5}
	reqID := comms.NextID()
	msg, err := msgjson.NewRequest(reqID, "request", a5)
	if err != nil {
		t.Fatalf("NewRequest error: %v", err)
	}
	var responded bool
	rig.mgr.Request(user.acctID, msg, func(comms.Link, *msgjson.Message) {
		responded = true
	})
	req := user.conn.getReq()
	if req == nil {
		t.Fatalf("no request")
	}
	var a tPayload
	err = json.Unmarshal(req.msg.Payload, &a)
	if err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if a.A != 5 {
		t.Fatalf("wrong value for A. expected 5, got %d", a.A)
	}
	// Respond to the DEX's request.
	msg = &msgjson.Message{ID: reqID}
	req.respFunc(user.conn, msg)
	if !responded {
		t.Fatalf("responded flag not set")
	}

	reuser := &tUser{
		acctID:  user.acctID,
		privKey: user.privKey,
		conn:    tNewRPCClient(),
	}
	connectUser(t, reuser)
	a10 := &tPayload{A: 10}
	msg, _ = msgjson.NewRequest(comms.NextID(), "request", a10)
	err = rig.mgr.RequestWithTimeout(reuser.acctID, msg, func(comms.Link, *msgjson.Message) {}, time.Minute, func() {})
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	// The a10 message should be in the new connection
	if user.conn.getReq() != nil {
		t.Fatalf("old connection received a request after reconnection")
	}
	if reuser.conn.getReq() == nil {
		t.Fatalf("new connection did not receive the request")
	}
}

func TestAccountErrors(t *testing.T) {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	connect := queueUser(t, user)

	// Put a match in storage
	matchData, userMatch := userMatchData(user.acctID)
	matchTime := matchData.Epoch.End()
	rig.storage.matches = []*db.MatchData{matchData}

	rig.mgr.handleConnect(user.conn, connect)
	rig.storage.matches = nil

	// Check the response.
	respMsg := user.conn.getSend()
	result := extractConnectResult(t, respMsg)
	if len(result.ActiveMatches) != 1 {
		t.Fatalf("expected 1 match, received %d", len(result.ActiveMatches))
	}
	match := result.ActiveMatches[0]
	if match.OrderID.String() != userMatch.OrderID.String() {
		t.Fatal("wrong OrderID: ", match.OrderID, " != ", userMatch.OrderID)
	}
	if match.MatchID.String() != userMatch.MatchID.String() {
		t.Fatal("wrong MatchID: ", match.MatchID, " != ", userMatch.OrderID)
	}
	if match.Quantity != userMatch.Quantity {
		t.Fatal("wrong Quantity: ", match.Quantity, " != ", userMatch.OrderID)
	}
	if match.Rate != userMatch.Rate {
		t.Fatal("wrong Rate: ", match.Rate, " != ", userMatch.OrderID)
	}
	if match.Address != userMatch.Address {
		t.Fatal("wrong Address: ", match.Address, " != ", userMatch.OrderID)
	}
	if match.Status != uint8(userMatch.Status) {
		t.Fatal("wrong Status: ", match.Status, " != ", userMatch.OrderID)
	}
	if match.Side != uint8(userMatch.Side) {
		t.Fatal("wrong Side: ", match.Side, " != ", userMatch.OrderID)
	}
	if match.FeeRateQuote != matchData.QuoteRate {
		t.Fatal("wrong quote fee rate: ", match.FeeRateQuote, " != ", matchData.QuoteRate)
	}
	if match.FeeRateBase != matchData.BaseRate {
		t.Fatal("wrong base fee rate: ", match.FeeRateBase, " != ", matchData.BaseRate)
	}
	if match.ServerTime != uint64(matchTime.UnixMilli()) {
		t.Fatal("wrong match time: ", match.ServerTime, " != ", uint64(matchTime.UnixMilli()))
	}
	// Make a violation score above penalty threshold reflected by the DB.
	score := setViolations()
	defer clearViolations()

	rig.mgr.removeClient(rig.mgr.user(user.acctID)) // disconnect first, NOTE that link.Disconnect is async
	user.conn = tNewRPCClient()                     // disconnect necessitates new conn ID
	rpcErr := rig.mgr.handleConnect(user.conn, connect)
	if rpcErr != nil {
		t.Fatalf("should be no error for closed account")
	}
	client := rig.mgr.user(user.acctID)
	rig.storage.setBondTier(1)
	if client == nil {
		t.Fatalf("client not found")
	}
	initPenaltyThresh := rig.mgr.penaltyThreshold
	defer func() { rig.mgr.penaltyThreshold = initPenaltyThresh }()
	rig.mgr.penaltyThreshold = score
	if client.tier > 0 {
		t.Errorf("client should have been tier 0")
	}

	// Raise the penalty threshold to ensure automatic reinstatement.
	rig.mgr.penaltyThreshold = score - 1

	rig.mgr.removeClient(rig.mgr.user(user.acctID)) // disconnect first, NOTE that link.Disconnect is async
	user.conn = tNewRPCClient()                     // disconnect necessitates new conn ID
	rpcErr = rig.mgr.handleConnect(user.conn, connect)
	if rpcErr != nil {
		t.Fatalf("should be no error for closed account")
	}
	client = rig.mgr.user(user.acctID)
	if client == nil {
		t.Fatalf("client not found")
	}
	if client.tier < 1 {
		t.Errorf("client should have unbanned automatically")
	}

}

func TestRoute(t *testing.T) {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	connectUser(t, user)

	var translated account.AccountID
	rig.mgr.Route("testroute", func(id account.AccountID, msg *msgjson.Message) *msgjson.Error {
		translated = id
		return nil
	})
	f := tRoutes["testroute"]
	if f == nil {
		t.Fatalf("'testroute' not registered")
	}
	rpcErr := f(user.conn, nil)
	if rpcErr != nil {
		t.Fatalf("rpc error: %s", rpcErr.Message)
	}
	if translated != user.acctID {
		t.Fatalf("account ID not set")
	}

	// Run the route with an unknown client. Should be an UnauthorizedConnection
	// error.
	foreigner := tNewUser(t)
	rpcErr = f(foreigner.conn, nil)
	if rpcErr == nil {
		t.Fatalf("no error for unauthed user")
	}
	if rpcErr.Code != msgjson.UnauthorizedConnection {
		t.Fatalf("wrong error for unauthed user. expected %d, got %d",
			msgjson.UnauthorizedConnection, rpcErr.Code)
	}
}

func TestAuth(t *testing.T) {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	connectUser(t, user)

	msgBytes := randBytes(50)
	sigBytes := signMsg(user.privKey, msgBytes)
	err := rig.mgr.Auth(user.acctID, msgBytes, sigBytes)
	if err != nil {
		t.Fatalf("unexpected auth error: %v", err)
	}

	foreigner := tNewUser(t)
	sigBytes = signMsg(user.privKey, msgBytes)
	err = rig.mgr.Auth(foreigner.acctID, msgBytes, sigBytes)
	if err == nil {
		t.Fatalf("no auth error for foreigner")
	}

	msgBytes = randBytes(50)
	err = rig.mgr.Auth(user.acctID, msgBytes, sigBytes)
	if err == nil {
		t.Fatalf("no error for wrong message")
	}
}

func TestSign(t *testing.T) {
	sig1 := tNewUser(t).randomSignature()
	sig1Bytes := sig1.Serialize()
	rig.signer.sig = sig1
	s := &tSignable{b: randBytes(25)}
	rig.mgr.Sign(s)
	if !bytes.Equal(sig1Bytes, s.SigBytes()) {
		t.Fatalf("incorrect signature. expected %x, got %x", sig1.Serialize(), s.SigBytes())
	}

	// Try two at a time
	s2 := &tSignable{b: randBytes(25)}
	rig.mgr.Sign(s, s2)
}

func TestSend(t *testing.T) {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	connectUser(t, user)
	foreigner := tNewUser(t)

	type tA struct {
		A int
	}
	payload := &tA{A: 5}
	resp, _ := msgjson.NewResponse(comms.NextID(), payload, nil)
	payload = &tA{A: 10}
	req, _ := msgjson.NewRequest(comms.NextID(), "testroute", payload)

	// Send a message to a foreigner
	rig.mgr.Send(foreigner.acctID, resp)
	if foreigner.conn.getSend() != nil {
		t.Fatalf("message magically got through to foreigner")
	}
	if user.conn.getSend() != nil {
		t.Fatalf("foreigner message sent to authed user")
	}

	// Now send to the user
	rig.mgr.Send(user.acctID, resp)
	msg := user.conn.getSend()
	if msg == nil {
		t.Fatalf("no message for authed user")
	}
	tr := new(tA)
	r, _ := msg.Response()
	err := json.Unmarshal(r.Result, tr)
	if err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if tr.A != 5 {
		t.Fatalf("expected A = 5, got A = %d", tr.A)
	}

	// Send a request to a foreigner
	rig.mgr.Request(foreigner.acctID, req, func(comms.Link, *msgjson.Message) {})
	if foreigner.conn.getReq() != nil {
		t.Fatalf("request magically got through to foreigner")
	}
	if user.conn.getReq() != nil {
		t.Fatalf("foreigner request sent to authed user")
	}

	// Send a request to an authed user.
	rig.mgr.Request(user.acctID, req, func(comms.Link, *msgjson.Message) {})
	treq := user.conn.getReq()
	if treq == nil {
		t.Fatalf("no request for user")
	}

	tr = new(tA)
	err = json.Unmarshal(treq.msg.Payload, tr)
	if err != nil {
		t.Fatalf("request unmarshal error: %v", err)
	}
	if tr.A != 10 {
		t.Fatalf("expected A = 10, got A = %d", tr.A)
	}
}

func TestConnectErrors(t *testing.T) {
	user := tNewUser(t)
	rig.storage.acct = nil
	rig.signer.sig = user.randomSignature()

	ensureErr := makeEnsureErr(t)

	// Test an invalid json payload
	msg, err := msgjson.NewRequest(comms.NextID(), "testreq", nil)
	if err != nil {
		t.Fatalf("NewRequest error for invalid payload: %v", err)
	}
	msg.Payload = []byte(`?`)
	rpcErr := rig.mgr.handleConnect(user.conn, msg)
	ensureErr(rpcErr, "invalid payload", msgjson.RPCParseError)

	connect := tNewConnect(user)
	encodeMsg := func() {
		msg, err = msgjson.NewRequest(comms.NextID(), "testreq", connect)
		if err != nil {
			t.Fatalf("NewRequest error for bad account ID: %v", err)
		}
	}
	// connect with an invalid ID
	connect.AccountID = []byte{0x01, 0x02, 0x03, 0x04}
	encodeMsg()
	rpcErr = rig.mgr.handleConnect(user.conn, msg)
	ensureErr(rpcErr, "invalid account ID", msgjson.AuthenticationError)
	connect.AccountID = user.acctID[:]

	// user unknown to storage
	encodeMsg()
	rpcErr = rig.mgr.handleConnect(user.conn, msg)
	ensureErr(rpcErr, "account unknown to storage", msgjson.AccountNotFoundError)
	rig.storage.acct = &account.Account{ID: user.acctID, PubKey: user.privKey.PubKey()}

	// bad signature
	connect.SetSig([]byte{0x09, 0x08})
	encodeMsg()
	rpcErr = rig.mgr.handleConnect(user.conn, msg)
	ensureErr(rpcErr, "bad signature", msgjson.SignatureError)

	// A send error should not return an error, but the client should not be
	// saved to the map.
	// need to "register" the user first
	msgBytes := connect.Serialize()
	connect.SetSig(signMsg(user.privKey, msgBytes))
	encodeMsg()
	user.conn.sendErr = fmt.Errorf("test error")
	rpcErr = rig.mgr.handleConnect(user.conn, msg)
	if rpcErr != nil {
		t.Fatalf("non-nil msgjson.Error after send error: %s", rpcErr.Message)
	}
	user.conn.sendErr = nil
	if rig.mgr.user(user.acctID) != nil {
		t.Fatalf("user registered with send error")
	}
	// clear the response
	if user.conn.getSend() == nil {
		t.Fatalf("no response to clear")
	}

	// success
	rpcErr = rig.mgr.handleConnect(user.conn, msg)
	if rpcErr != nil {
		t.Fatalf("error for good connect: %s", rpcErr.Message)
	}
	// clear the response
	if user.conn.getSend() == nil {
		t.Fatalf("no response to clear")
	}
}

func TestHandleResponse(t *testing.T) {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	connectUser(t, user)
	foreigner := tNewUser(t)
	unknownResponse, err := msgjson.NewResponse(comms.NextID(), 10, nil)
	if err != nil {
		t.Fatalf("error encoding unknown response: %v", err)
	}

	// test foreigner. Really just want to make sure that this returns before
	// trying to run a nil handler function, which would panic.
	rig.mgr.handleResponse(foreigner.conn, unknownResponse)

	// test for a missing handler
	rig.mgr.handleResponse(user.conn, unknownResponse)
	m := user.conn.getSend()
	if m == nil {
		t.Fatalf("no error sent for unknown response")
	}
	resp, _ := m.Response()
	if resp.Error == nil {
		t.Fatalf("error not set in response for unknown response")
	}
	if resp.Error.Code != msgjson.UnknownResponseID {
		t.Fatalf("wrong error code for unknown response. expected %d, got %d",
			msgjson.UnknownResponseID, resp.Error.Code)
	}

	// Check that expired response handlers are removed from the map.
	client := rig.mgr.user(user.acctID)
	if client == nil {
		t.Fatalf("client not found")
	}

	newID := comms.NextID()
	client.logReq(newID, func(comms.Link, *msgjson.Message) {},
		0, func() { t.Log("expired (ok)") })
	// Wait until response handler expires.
	if waitFor(func() bool {
		client.reqMtx.Lock()
		defer client.reqMtx.Unlock()
		return len(client.respHandlers) == 0
	}, 10*time.Second) {
		t.Fatalf("expected 0 response handlers, found %d", len(client.respHandlers))
	}
	client.reqMtx.Lock()
	if client.respHandlers[newID] != nil {
		t.Fatalf("response handler should have been expired")
	}
	client.reqMtx.Unlock()

	// After logging a new request, there should still be exactly one response handler
	// present. A short sleep is added to give a chance for clean-up running in a
	// separate go-routine to finish before we continue asserting on the result.
	newID = comms.NextID()
	client.logReq(newID, func(comms.Link, *msgjson.Message) {}, time.Hour, noop)
	time.Sleep(time.Millisecond)
	client.reqMtx.Lock()
	if len(client.respHandlers) != 1 {
		t.Fatalf("expected 1 response handler, found %d", len(client.respHandlers))
	}
	if client.respHandlers[newID] == nil {
		t.Fatalf("wrong response handler left after cleanup cycle")
	}
	client.reqMtx.Unlock()
}

func TestAuthManager_RecordCancel_RecordCompletedOrder(t *testing.T) {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	connectUser(t, user)

	client := rig.mgr.user(user.acctID)
	if client == nil {
		t.Fatalf("client not found")
	}

	newOrderID := func() (oid order.OrderID) {
		rand.Read(oid[:])
		return
	}

	orderOutcomes := rig.mgr.orderOutcomes[user.acctID]

	oid := newOrderID()
	tCompleted := unixMsNow()
	rig.mgr.RecordCompletedOrder(user.acctID, oid, tCompleted)

	total, cancels := orderOutcomes.counts()
	if total != 1 {
		t.Errorf("got %d total orders, expected %d", total, 1)
	}
	if cancels != 0 {
		t.Errorf("got %d cancels, expected %d", cancels, 0)
	}

	checkOrd := func(ord *oidStamped, oid order.OrderID, cancel bool, timestamp int64) {
		if ord.OrderID != oid {
			t.Errorf("completed order id mismatch. got %v, expected %v",
				ord.OrderID, oid)
		}
		isCancel := ord.target != nil
		if isCancel != cancel {
			t.Errorf("order marked as cancel=%v, expected %v", isCancel, cancel)
		}
		if ord.time != timestamp {
			t.Errorf("completed order time mismatch. got %v, expected %v",
				ord.time, timestamp)
		}
	}

	ord := orderOutcomes.orders[0]
	checkOrd(ord, oid, false, tCompleted.UnixMilli())

	// another
	oid = newOrderID()
	tCompleted = tCompleted.Add(time.Millisecond) // newer
	rig.mgr.RecordCompletedOrder(user.acctID, oid, tCompleted)

	total, cancels = orderOutcomes.counts()
	if total != 2 {
		t.Errorf("got %d total orders, expected %d", total, 2)
	}
	if cancels != 0 {
		t.Errorf("got %d cancels, expected %d", cancels, 0)
	}

	ord = orderOutcomes.orders[1]
	checkOrd(ord, oid, false, tCompleted.UnixMilli())

	// now a cancel
	coid := newOrderID()
	tCompleted = tCompleted.Add(time.Millisecond) // newer
	rig.mgr.RecordCancel(user.acctID, coid, oid, 1, tCompleted)

	total, cancels = orderOutcomes.counts()
	if total != 3 {
		t.Errorf("got %d total orders, expected %d", total, 3)
	}
	if cancels != 1 {
		t.Errorf("got %d cancels, expected %d", cancels, 1)
	}

	ord = orderOutcomes.orders[2]
	checkOrd(ord, coid, true, tCompleted.UnixMilli())
}

func TestMatchStatus(t *testing.T) {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	connectUser(t, user)

	defer func() { rig.storage.matchStatuses = nil }()
	rig.storage.matchStatuses = []*db.MatchStatus{{
		Status:    order.MakerSwapCast,
		IsTaker:   true,
		MakerSwap: []byte{0x01},
	}}

	tTxData := encode.RandomBytes(5)
	rig.mgr.txDataSources[0] = func([]byte) ([]byte, error) {
		return tTxData, nil
	}

	reqPayload := []msgjson.MatchRequest{{MatchID: encode.RandomBytes(32)}}

	req, _ := msgjson.NewRequest(1, msgjson.MatchStatusRoute, reqPayload)

	getStatus := func() *msgjson.MatchStatusResult {
		msgErr := rig.mgr.handleMatchStatus(user.conn, req)
		if msgErr != nil {
			t.Fatalf("handleMatchStatus error: %v", msgErr)
		}

		resp := user.conn.getSend()
		if resp == nil {
			t.Fatalf("no matches sent")
		}

		statuses := []msgjson.MatchStatusResult{}
		err := resp.UnmarshalResult(&statuses)
		if err != nil {
			t.Fatalf("UnmarshalResult error: %v", err)
		}
		if len(statuses) != 1 {
			t.Fatalf("expected 1 match, got %d", len(statuses))
		}
		return &statuses[0]
	}

	// As taker in MakerSwapCast, we expect tx data.
	status := getStatus()
	if !bytes.Equal(status.MakerTxData, tTxData) {
		t.Fatalf("wrong maker tx data. exected %x, got %s", tTxData, status.MakerTxData)
	}

	// As maker, we don't expect any tx data.
	rig.storage.matchStatuses[0].IsTaker = false
	rig.storage.matchStatuses[0].IsMaker = true
	if len(getStatus().TakerTxData) != 0 {
		t.Fatalf("got tx data as maker in MakerSwapCast")
	}

	// As maker in TakerSwapCast, we do expect tx data.
	rig.storage.matchStatuses[0].Status = order.TakerSwapCast
	rig.storage.matchStatuses[0].TakerSwap = []byte{0x01}
	txData := getStatus().TakerTxData
	if !bytes.Equal(txData, tTxData) {
		t.Fatalf("wrong taker tx data. exected %x, got %s", tTxData, txData)
	}

	reqPayload[0].MatchID = []byte{}
	req, _ = msgjson.NewRequest(1, msgjson.MatchStatusRoute, reqPayload)
	msgErr := rig.mgr.handleMatchStatus(user.conn, req)
	if msgErr == nil {
		t.Fatalf("no error for bad match ID")
	}
}

// tTxLookups is a source of tx data that hangs until it is released.
type tTxLookups struct {
	running atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (l *tTxLookups) txData([]byte) ([]byte, error) {
	l.running.Add(1)
	defer l.running.Add(-1)
	l.started <- struct{}{}
	<-l.release
	return []byte{0x02}, nil
}

// TestMatchStatusNodeDown checks that a match_status request is answered without
// the transaction if the asset's node fails, hangs or is slow, that it holds up a
// request only for a short time, and that only one lookup of the coin runs.
func TestMatchStatusNodeDown(t *testing.T) {
	const takerAsset, makerAsset, otherAsset = 42, 0, 2
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	connectUser(t, user)
	statuses, sources, timeout := rig.storage.matchStatuses, rig.mgr.txDataSources, txLookupTimeout
	txLookupTimeout = 200 * time.Millisecond
	defer func() {
		rig.storage.matchStatuses, rig.mgr.txDataSources, txLookupTimeout = statuses, sources, timeout
	}()

	ask := func(t *testing.T, quote uint32) (txData []byte, took time.Duration) {
		t.Helper()
		req, _ := msgjson.NewRequest(1, msgjson.MatchStatusRoute,
			[]msgjson.MatchRequest{{Base: takerAsset, Quote: quote, MatchID: encode.RandomBytes(32)}})
		began := time.Now()
		if msgErr := rig.mgr.handleMatchStatus(user.conn, req); msgErr != nil {
			t.Fatalf("handleMatchStatus error: %v", msgErr)
		}
		took = time.Since(began)
		var results []*msgjson.MatchStatusResult
		if err := user.conn.getSend().UnmarshalResult(&results); err != nil {
			t.Fatal(err)
		}
		if len(results) != len(rig.storage.matchStatuses) {
			t.Fatalf("%d results, want %d", len(results), len(rig.storage.matchStatuses))
		}
		for _, result := range results {
			if !result.Active {
				t.Errorf("result %+v", result)
			}
			txData = append(append(txData, result.MakerTxData...), result.TakerTxData...)
		}
		return txData, took
	}

	for _, status := range []*db.MatchStatus{
		{Status: order.MakerSwapCast, IsTaker: true, TakerSell: true, Active: true, MakerSwap: randBytes(36)},
		{Status: order.TakerSwapCast, IsMaker: true, Active: true, TakerSwap: randBytes(36)},
	} {
		t.Run(status.Status.String(), func(t *testing.T) {
			rig.storage.matchStatuses = []*db.MatchStatus{status}
			hung := &tTxLookups{started: make(chan struct{}, 10), release: make(chan struct{})}
			rig.mgr.txDataSources = map[uint32]TxDataSource{
				makerAsset: func([]byte) ([]byte, error) { return nil, errors.New("test error") },
				otherAsset: func([]byte) ([]byte, error) { return []byte{0x03}, nil },
			}
			if txData, _ := ask(t, makerAsset); len(txData) != 0 {
				t.Fatalf("tx data %x from a failed lookup", txData)
			}
			rig.mgr.txDataSources[makerAsset] = func([]byte) ([]byte, error) { panic("test panic") }
			if txData, _ := ask(t, makerAsset); len(txData) != 0 {
				t.Fatalf("tx data %x from a lookup that panics", txData)
			}

			// The time limit is for all matches of a request together.
			const matches, lookupTime = 50, 20 * time.Millisecond
			rig.storage.matchStatuses = nil
			for range matches {
				other := *status
				other.MakerSwap, other.TakerSwap = randBytes(len(status.MakerSwap)), randBytes(len(status.TakerSwap))
				rig.storage.matchStatuses = append(rig.storage.matchStatuses, &other)
			}
			rig.mgr.txDataSources[makerAsset] = func([]byte) ([]byte, error) {
				time.Sleep(lookupTime)
				return []byte{0x04}, nil
			}
			if txData, took := ask(t, makerAsset); len(txData) == 0 || len(txData) > int(txLookupTimeout/lookupTime) || took >= matches*lookupTime {
				t.Errorf("%d transactions from a slow node after %v", len(txData), took)
			}
			waitTxLookups(t, 0) // the last one may still run
			rig.storage.matchStatuses = []*db.MatchStatus{status}

			// The coin's lookup hangs, and is not late yet.
			rig.mgr.txDataSources[makerAsset] = hung.txData
			coinID := append(status.MakerSwap, status.TakerSwap...)
			earlier, giveUp := context.WithCancel(context.Background())
			defer giveUp()
			go rig.mgr.getTxData(earlier, user.acctID, makerAsset, coinID)
			<-hung.started
			hung.started <- struct{}{}
			ctx, cancel := context.WithTimeout(context.Background(), txLookupTimeout/4)
			defer cancel()
			if _, err := rig.mgr.getTxData(ctx, user.acctID, makerAsset, coinID); err == nil {
				t.Error("tx data while a lookup hangs")
			}
			if txData, took := ask(t, makerAsset); len(txData) != 0 || took > 5*time.Second {
				t.Errorf("tx data %x after %v while a lookup hangs", txData, took)
			}
			for range 5 { // now it is late
				if txData, took := ask(t, makerAsset); len(txData) != 0 || took >= txLookupTimeout {
					t.Errorf("tx data %x after %v while a lookup is late", txData, took)
				}
			}
			if n := hung.running.Load(); n != 1 || len(hung.started) != 1 {
				t.Errorf("%d lookups running, %d started, want 1", n, len(hung.started))
			}
			if txData, _ := ask(t, otherAsset); !bytes.Equal(txData, []byte{0x03}) {
				t.Errorf("tx data %x of another asset", txData)
			}

			// The late result is there for the next request.
			giveUp()
			close(hung.release)
			waitTxLookups(t, 0)
			if txData, _ := ask(t, makerAsset); !bytes.Equal(txData, []byte{0x02}) || len(hung.started) != 1 {
				t.Errorf("tx data %x once the node is back, %d lookups", txData, len(hung.started))
			}
		})
	}
}

// TestLateTxLookup checks that the client whose own lookup hangs gets its answer in
// time, that no more lookups start meanwhile, and that one that fails in the end is
// not taken for a result.
func TestLateTxLookup(t *testing.T) {
	sources, timeout := rig.mgr.txDataSources, txLookupTimeout
	if timeout != 2*time.Second { // the client's other messages wait as long
		t.Errorf("a request waits for %v", timeout)
	}
	txLookupTimeout = 100 * time.Millisecond
	defer func() { rig.mgr.txDataSources, txLookupTimeout = sources, timeout }()
	for name, end := range map[string]func() ([]byte, error){
		"error": func() ([]byte, error) { return nil, errors.New("test error") },
		"panic": func() ([]byte, error) { panic("test panic") },
	} {
		t.Run(name, func(t *testing.T) {
			var lookups atomic.Int32
			release, coinID := make(chan struct{}), randBytes(36)
			rig.mgr.txDataSources = map[uint32]TxDataSource{0: func([]byte) ([]byte, error) {
				if lookups.Add(1) == 1 {
					<-release
					return end()
				}
				return []byte{0x05}, nil
			}}
			for range 3 {
				ctx, cancel := context.WithTimeout(context.Background(), txLookupTimeout)
				answer := make(chan error, 1)
				go func() {
					_, err := rig.mgr.getTxData(ctx, account.AccountID{}, 0, coinID)
					answer <- err
				}()
				select {
				case err := <-answer:
					if err == nil {
						t.Error("no error while the lookup hangs")
					}
				case <-time.After(5 * time.Second):
					t.Error("no answer while the lookup hangs")
				}
				cancel()
			}
			if n := lookups.Load(); n != 1 {
				t.Errorf("%d lookups, want 1", n)
			}

			close(release)
			var txData []byte
			for range 100 {
				if txData, _ = rig.mgr.getTxData(context.Background(), account.AccountID{}, 0, coinID); len(txData) != 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !bytes.Equal(txData, []byte{0x05}) {
				t.Errorf("tx data %x after a late %s", txData, name)
			}
		})
	}
}

// TestKeepLateTx checks how a full store makes room.
func TestKeepLateTx(t *testing.T) {
	const mb = 1 << 20
	one, other := account.AccountID{1}, account.AccountID{2}
	var mgr *AuthManager
	reset := func() {
		mgr = &AuthManager{
			lateTxs:     make(map[account.AccountID]map[string][]byte),
			lateTxsSize: make(map[account.AccountID]int),
		}
	}
	// keep keeps transactions that take size bytes each with their coins.
	keep := func(user account.AccountID, size int, coins ...string) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for _, coin := range coins {
				mgr.keepLateTx(user, coin, make([]byte, size-len(coin)))
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("no end to making room")
		}
	}
	check := func(name string, user account.AccountID, wantTxs, wantTotal int) {
		t.Helper()
		if n := len(mgr.lateTxs[user]); n != wantTxs {
			t.Errorf("%s: %d transactions of the user kept, want %d", name, n, wantTxs)
		}
		var total int
		for holder, txs := range mgr.lateTxs {
			var size int
			for coin, txData := range txs {
				size += len(coin) + len(txData)
			}
			if size == 0 || size != mgr.lateTxsSize[holder] {
				t.Errorf("%s: %d bytes kept for a user, counted %d", name, size, mgr.lateTxsSize[holder])
			}
			total += size
		}
		if total != wantTotal || len(mgr.lateTxs) != len(mgr.lateTxsSize) {
			t.Errorf("%s: %d bytes kept in all, want %d", name, total, wantTotal)
		}
	}

	reset()
	keep(one, 4*mb, "a", "b", "c", "d")
	check("exact fit", one, 4, 16*mb)
	keep(one, 4*mb, "e")
	check("one more", one, 4, 16*mb)
	keep(one, 4*mb, "e")
	check("the same again", one, 4, 16*mb)

	reset()
	keep(one, 300, "a", "b", "c", "d", "e", "f")
	keep(other, 4*mb, "a", "b", "c", "d")
	check("bytes count, not transactions", one, 6, 12*mb+6*300)

	reset()
	keep(one, 300, "a")
	keep(other, 4*mb-75, "a", "b", "c", "d") // now it is full
	keep(one, 300, "b")
	check("not the user's own first", one, 2, 12*mb-3*75+2*300)

	reset()
	for i := range 32 {
		keep(account.AccountID{3, byte(i)}, mb/2, "a")
	}
	keep(one, 4*mb, "a")
	check("many users make room", one, 1, 16*mb)
}

// TestLateTxsKept checks that transactions that come too late are kept, up to 16 MB
// in all, and only those, and that the user who holds the most makes room.
func TestLateTxsKept(t *testing.T) {
	sources, late, sizes := rig.mgr.txDataSources, rig.mgr.lateTxs, rig.mgr.lateTxsSize
	defer func() { rig.mgr.txDataSources, rig.mgr.lateTxs, rig.mgr.lateTxsSize = sources, late, sizes }()
	rig.mgr.lateTxs, rig.mgr.lateTxsSize = make(map[account.AccountID]map[string][]byte), make(map[account.AccountID]int)
	started, release := make(chan struct{}), make(chan struct{})
	data := make(map[string][]byte)
	node := map[uint32]TxDataSource{0: func(coinID []byte) ([]byte, error) {
		started <- struct{}{}
		<-release
		return data[string(coinID)], nil
	}}
	noTx := func([]byte) ([]byte, error) { return nil, errors.New("test error") }
	noNode := map[uint32]TxDataSource{0: noTx, 1: noTx}
	lookUp := func(user account.AccountID, dataSize int, tooLate bool) []byte {
		t.Helper()
		rig.mgr.txDataSources = node
		coinID := randBytes(36)
		data[string(coinID)] = append(randBytes(36), make([]byte, dataSize-36)...)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		answer := make(chan error, 1)
		go func() {
			_, err := rig.mgr.getTxData(ctx, user, 0, coinID)
			answer <- err
		}()
		<-started
		if tooLate {
			cancel()
			if err := <-answer; err == nil {
				t.Fatal("no error from a late lookup")
			}
		}
		release <- struct{}{}
		if !tooLate {
			if err := <-answer; err != nil {
				t.Fatal(err)
			}
		}
		waitTxLookups(t, 0)
		return coinID
	}
	kept := func(user account.AccountID, coinIDs ...[]byte) (n int) {
		t.Helper()
		rig.mgr.txDataSources = noNode
		for _, coinID := range coinIDs {
			txData, err := rig.mgr.getTxData(context.Background(), user, 0, coinID)
			if err != nil {
				continue
			}
			if !bytes.Equal(txData, data[string(coinID)]) {
				t.Fatalf("%d bytes of tx data, want %d", len(txData), len(data[string(coinID)]))
			}
			n++
		}
		waitTxLookups(t, 0)
		return n
	}

	one, other := account.AccountID(randBytes(32)), account.AccountID(randBytes(32))
	if n := kept(one, lookUp(one, 300, false)); n != 0 {
		t.Fatal("a transaction kept that was not late")
	}
	var small, large [][]byte
	for range 100 {
		small = append(small, lookUp(one, 300, true))
	}
	if n := kept(one, small...); n != len(small) {
		t.Fatalf("%d transactions kept, want %d", n, len(small))
	}
	if _, err := rig.mgr.getTxData(context.Background(), one, 1, small[0]); err == nil {
		t.Error("a transaction of another asset")
	}
	others := [][]byte{lookUp(other, 300, true), lookUp(other, 2<<20, true)}
	for range 60 {
		large = append(large, lookUp(one, 3<<19, true))
	}
	if n := kept(other, others...); n != len(others) {
		t.Errorf("%d transactions of another user kept, want %d", n, len(others))
	}
	if n := kept(one, large...); n != 9 { // with the 2 MB of the other user
		t.Errorf("%d large transactions kept, want 9", n)
	}
	if kept(one, large[len(large)-1]) != 1 {
		t.Error("the newest transaction is not kept")
	}
	third := account.AccountID(randBytes(32))
	thirds := lookUp(third, 3<<19, true)
	if kept(third, thirds) != 1 || kept(other, others...) != len(others) || kept(one, large...) != 8 {
		t.Error("the user who holds the most did not make room for a third user")
	}
	for user, txs := range rig.mgr.lateTxs {
		var size int
		for coin, txData := range txs {
			size += len(coin) + len(txData)
		}
		if counted := rig.mgr.lateTxsSize[user]; size != counted {
			t.Errorf("%d bytes kept for a user, counted %d", size, counted)
		}
	}
}

// TestTxLookupJoined checks that a second request for a coin waits for the lookup
// that runs already.
func TestTxLookupJoined(t *testing.T) {
	coinID := randBytes(36)
	node := newTTxNode(coinID)
	newTTxAsk(t, node)
	txLookupTimeout = 10 * time.Second // not late
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		asking := make(chan struct{})
		go func() {
			defer wg.Done()
			close(asking)
			if txData, err := rig.mgr.getTxData(ctx, account.AccountID{}, 0, coinID); err != nil || !bytes.Equal(txData, coinID) {
				t.Errorf("tx data %x, error %v", txData, err)
			}
		}()
		<-asking
		waitCalled(t, node, coinID, 1)
	}
	time.Sleep(100 * time.Millisecond) // for the second request
	node.hangs[string(coinID)] <- nil
	wg.Wait()
	if n := node.called(coinID); n != 1 {
		t.Errorf("%d calls to the node, want 1", n)
	}
}

// tTxNode is a source of tx data whose calls for some coins do not return until
// they are let go. The data of a coin is its ID.
type tTxNode struct {
	mtx   sync.Mutex
	hangs map[string]chan error
	calls map[string]int
}

func newTTxNode(hanging ...[]byte) *tTxNode {
	n := &tTxNode{hangs: make(map[string]chan error), calls: make(map[string]int)}
	for _, coinID := range hanging {
		n.hangs[string(coinID)] = make(chan error)
	}
	return n
}

func (n *tTxNode) txData(coinID []byte) ([]byte, error) {
	n.mtx.Lock()
	n.calls[string(coinID)]++
	hang := n.hangs[string(coinID)]
	n.mtx.Unlock()
	if hang != nil {
		if err := <-hang; err != nil {
			return nil, err
		}
	}
	return coinID, nil
}

func (n *tTxNode) called(coinID []byte) int {
	n.mtx.Lock()
	defer n.mtx.Unlock()
	return n.calls[string(coinID)]
}

// newTTxAsk uses the node for the test. The function it returns has a client ask for
// the status of a taker's matches, one for each of the maker's coins, and returns
// the transactions of the answer.
func newTTxAsk(t *testing.T, node *tTxNode) func(user *tUser, coinIDs ...[]byte) [][]byte {
	statuses, sources, timeout := rig.storage.matchStatuses, rig.mgr.txDataSources, txLookupTimeout
	txLookupTimeout = 100 * time.Millisecond
	rig.mgr.txDataSources = map[uint32]TxDataSource{0: node.txData}
	t.Cleanup(func() {
		for _, hang := range node.hangs {
			close(hang)
		}
		waitTxLookups(t, 0)
		rig.storage.matchStatuses, rig.mgr.txDataSources, txLookupTimeout = statuses, sources, timeout
	})
	return func(user *tUser, coinIDs ...[]byte) (txs [][]byte) {
		t.Helper()
		rig.storage.matchStatuses = nil
		for _, coinID := range coinIDs {
			rig.storage.matchStatuses = append(rig.storage.matchStatuses, &db.MatchStatus{
				Status: order.MakerSwapCast, IsTaker: true, TakerSell: true, Active: true, MakerSwap: coinID})
		}
		req, _ := msgjson.NewRequest(1, msgjson.MatchStatusRoute,
			[]msgjson.MatchRequest{{Base: 42, Quote: 0, MatchID: encode.RandomBytes(32)}})
		if msgErr := rig.mgr.handleMatchStatus(user.conn, req); msgErr != nil {
			t.Fatalf("handleMatchStatus error: %v", msgErr)
		}
		var results []*msgjson.MatchStatusResult
		if err := user.conn.getSend().UnmarshalResult(&results); err != nil {
			t.Fatal(err)
		}
		if len(results) != len(coinIDs) {
			t.Fatalf("%d results, want %d", len(results), len(coinIDs))
		}
		for _, result := range results {
			txs = append(txs, result.MakerTxData)
		}
		return txs
	}
}

// askUntil asks for the coin again until there is a transaction, for some seconds.
func askUntil(ask func(*tUser, ...[]byte) [][]byte, user *tUser, coinID []byte) (tx []byte) {
	for range 100 {
		if tx = ask(user, coinID)[0]; len(tx) != 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return tx
}

// waitTxLookups waits until so many lookups run.
func waitTxLookups(t *testing.T, want int) {
	t.Helper()
	var n int
	for range 500 {
		rig.mgr.txLookupMtx.Lock()
		n = 0
		for _, lookups := range rig.mgr.txLookups {
			n += len(lookups)
		}
		rig.mgr.txLookupMtx.Unlock()
		if n == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d lookups run, want %d", n, want)
}

func connectedTUser(t *testing.T) *tUser {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	connectUser(t, user)
	return user
}

// TestTxLookupsApart checks that a coin for which the node does not answer holds up
// no other lookup, neither another user's nor its own user's.
func TestTxLookupsApart(t *testing.T) {
	stuck, stuckToo, good, others := randBytes(36), randBytes(36), randBytes(36), randBytes(36)
	node := newTTxNode(stuck, stuckToo)
	ask := newTTxAsk(t, node)
	user, other := connectedTUser(t), connectedTUser(t)
	for range 3 {
		if tx := ask(user, stuck)[0]; len(tx) != 0 {
			t.Fatalf("tx data %x from a node that does not answer", tx)
		}
	}
	if tx := askUntil(ask, other, others); !bytes.Equal(tx, others) {
		t.Errorf("another user: tx data %x, want %x", tx, others)
	}
	// The user's own next lookup is not waited for, so that the user's other
	// messages are not held up again.
	if tx := askUntil(ask, user, good); !bytes.Equal(tx, good) {
		t.Errorf("the same user: tx data %x, want %x", tx, good)
	}
	for _, coinID := range [][]byte{stuck, good} {
		if n := node.called(coinID); n != 1 {
			t.Errorf("%d calls to the node for a coin, want 1", n)
		}
	}

	txLookupTimeout = 5 * time.Second
	rig.mgr.txLookupMtx.Lock()
	for _, lookups := range rig.mgr.txLookups {
		for _, lookup := range lookups {
			lookup.started = lookup.started.Add(-2 * txLookupTimeout)
		}
	}
	rig.mgr.txLookupMtx.Unlock()
	began := time.Now()
	ask(user, stuckToo)
	if took := time.Since(began); took >= txLookupTimeout {
		t.Errorf("%v for another coin while a lookup is late", took)
	}
}

// TestTxLookupsTimeUp checks that a request whose time is up still starts lookups,
// and gets what was kept.
func TestTxLookupsTimeUp(t *testing.T) {
	coinIDs := [][]byte{randBytes(36), randBytes(36), randBytes(36)}
	stuck := randBytes(36)
	node := newTTxNode(append(coinIDs, stuck)...)
	ask := newTTxAsk(t, node)
	user := connectedTUser(t)
	ask(user, coinIDs...)
	waitTxLookups(t, len(coinIDs))
	for _, coinID := range coinIDs {
		node.hangs[string(coinID)] <- nil
	}
	waitTxLookups(t, 0)
	if tx := ask(user, stuck, coinIDs[2])[1]; !bytes.Equal(tx, coinIDs[2]) {
		t.Errorf("tx data %x after a slow lookup, want %x", tx, coinIDs[2])
	}
}

// TestTxLookupNeverReturns checks that a call to the node that does not return
// closes the coin for three minutes, that the coin gets one more call then and takes no
// other coin's place, and that a lookup that ends leaves the others there.
func TestTxLookupNeverReturns(t *testing.T) {
	stuck, good := randBytes(36), randBytes(36)
	node := newTTxNode(stuck)
	ask := newTTxAsk(t, node)
	user := connectedTUser(t)
	lookups := func() []*txLookup {
		rig.mgr.txLookupMtx.Lock()
		defer rig.mgr.txLookupMtx.Unlock()
		for _, lookups := range rig.mgr.txLookups {
			return slices.Clone(lookups)
		}
		return nil
	}
	for _, step := range []struct {
		later time.Duration
		want  int
	}{{0, 1}, {170 * time.Second, 1}, {11 * time.Second, 2}, {time.Hour, 2}} {
		rig.mgr.txLookupMtx.Lock()
		for _, lookups := range rig.mgr.txLookups {
			for _, lookup := range lookups {
				lookup.started = lookup.started.Add(-step.later)
			}
		}
		rig.mgr.txLookupMtx.Unlock()
		for range 2 {
			ask(user, stuck)
		}
		waitTxLookups(t, step.want)
		waitCalled(t, node, stuck, step.want)
	}
	if tx := askUntil(ask, user, good); !bytes.Equal(tx, good) {
		t.Errorf("tx data %x of another coin, want %x", tx, good)
	}

	before := lookups()
	node.hangs[string(stuck)] <- nil
	waitTxLookups(t, 1)
	after := lookups()
	for _, lookup := range before {
		select {
		case <-lookup.done:
			if slices.Contains(after, lookup) {
				t.Error("the lookup that ended is still there")
			}
		default:
			if !slices.Contains(after, lookup) {
				t.Error("a running lookup was removed")
			}
		}
	}
	if tx := ask(user, stuck)[0]; !bytes.Equal(tx, stuck) {
		t.Errorf("tx data %x once a call has returned, want %x", tx, stuck)
	}
}

// waitCalled waits until the node was called so many times for the coin.
func waitCalled(t *testing.T, node *tTxNode, coinID []byte, want int) {
	t.Helper()
	for range 500 {
		if node.called(coinID) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d calls to the node, want %d", node.called(coinID), want)
}

// TestTxLookupsBound checks that a user has at most three calls to a node at a time,
// however old they are, and that this is no other user's limit.
func TestTxLookupsBound(t *testing.T) {
	const most = 3 // maxTxLookups
	var coinIDs [][]byte
	for range most + 2 {
		coinIDs = append(coinIDs, randBytes(36))
	}
	node := newTTxNode(coinIDs...)
	ask := newTTxAsk(t, node)
	user, other := connectedTUser(t), connectedTUser(t)
	for range 2 {
		for _, coinID := range coinIDs {
			ask(user, coinID)
		}
		waitTxLookups(t, most)
		rig.mgr.txLookupMtx.Lock()
		for _, lookups := range rig.mgr.txLookups {
			for _, lookup := range lookups {
				lookup.started = lookup.started.Add(-24 * time.Hour)
			}
		}
		rig.mgr.txLookupMtx.Unlock()
	}
	good := randBytes(36)
	if tx := askUntil(ask, other, good); !bytes.Equal(tx, good) {
		t.Errorf("another user: tx data %x, want %x", tx, good)
	}
	node.hangs[string(coinIDs[0])] <- errors.New("test error")
	waitTxLookups(t, most-1)
	ask(user, coinIDs[most])
	waitTxLookups(t, most)
	waitCalled(t, node, coinIDs[most], 1)
}

// TestTxLookupLog checks that a request without some of its transactions logs one
// line.
func TestTxLookupLog(t *testing.T) {
	good := randBytes(36)
	node := newTTxNode()
	ask := newTTxAsk(t, node)
	user := connectedTUser(t)
	txLookupTimeout = 10 * time.Second
	fails := errors.New("test error")
	rig.mgr.txDataSources[0] = func(coinID []byte) ([]byte, error) {
		if bytes.Equal(coinID, good) {
			return coinID, nil
		}
		return nil, fails
	}
	tLog.reset()
	ask(user, good)
	if lines := tLog.with("tx data"); len(lines) != 0 {
		t.Errorf("logged %q", lines)
	}
	ask(user, randBytes(36), good, randBytes(36), randBytes(36))
	if lines := tLog.with("tx data"); len(lines) != 1 || !strings.Contains(lines[0], "3 of 4") {
		t.Errorf("logged %q", lines)
	}
}

func TestOrderStatus(t *testing.T) {
	user := tNewUser(t)
	rig.signer.sig = user.randomSignature()
	connectUser(t, user)

	rig.storage.orderStatuses = []*db.OrderStatus{{}}

	reqPayload := []msgjson.OrderStatusRequest{
		{
			OrderID: encode.RandomBytes(order.OrderIDSize),
		},
	}

	req, _ := msgjson.NewRequest(1, msgjson.OrderStatusRoute, reqPayload)

	msgErr := rig.mgr.handleOrderStatus(user.conn, req)
	if msgErr != nil {
		t.Fatalf("handleOrderStatus error: %v", msgErr)
	}

	resp := user.conn.getSend()
	if resp == nil {
		t.Fatalf("no orders sent")
	}

	var statuses []*msgjson.OrderStatus
	err := resp.UnmarshalResult(&statuses)
	if err != nil {
		t.Fatalf("UnmarshalResult error: %v", err)
	}
	if len(statuses) != 1 {
		t.Fatalf("expected 1 order, got %d", len(statuses))
	}

	reqPayload[0].OrderID = []byte{}
	req, _ = msgjson.NewRequest(1, msgjson.OrderStatusRoute, reqPayload)
	msgErr = rig.mgr.handleOrderStatus(user.conn, req)
	if msgErr == nil {
		t.Fatalf("no error for bad order ID")
	}
}

func Test_checkSigS256(t *testing.T) {
	sig := []byte{0x30, 0, 0x02, 0x01, 9, 0x2, 0x01, 10}
	ecdsa.ParseDERSignature(sig) // panic on line 132: sigStr[2] != 0x02 after trimming to sigStr[:(1+2)]

	sig = []byte{0x30, 1, 0x02, 0x01, 9, 0x2, 0x01, 10}
	ecdsa.ParseDERSignature(sig) // panic on line 139: rLen := int(sigStr[index]) with index=3 and len = 3
}
