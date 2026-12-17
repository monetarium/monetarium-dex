//go:build !harness && !botlive

package core

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/client/db/bolt"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/server/account"
)

// tAcctDB is a TDB that keeps its accounts and bonds in a bolt DB.
type tAcctDB struct {
	*TDB
	bolt db.DB
}

func (d *tAcctDB) Accounts() ([]*db.AccountInfo, error)         { return d.bolt.Accounts() }
func (d *tAcctDB) Account(host string) (*db.AccountInfo, error) { return d.bolt.Account(host) }
func (d *tAcctDB) CreateAccount(ai *db.AccountInfo) error       { return d.bolt.CreateAccount(ai) }
func (d *tAcctDB) UpdateAccountInfo(ai *db.AccountInfo) error   { return d.bolt.UpdateAccountInfo(ai) }
func (d *tAcctDB) AddBond(host string, b *db.Bond) error        { return d.bolt.AddBond(host, b) }
func (d *tAcctDB) ConfirmBond(h string, id uint32, c []byte) error {
	return d.bolt.ConfirmBond(h, id, c)
}
func (d *tAcctDB) BondRefunded(h string, id uint32, c []byte) error {
	return d.bolt.BondRefunded(h, id, c)
}

// TestSkippedBondRestore follows the live bond of a suspended account through a
// restore that stores a view-only record before discovery: discovery skips the
// account's key, the user posts a first bond with the next key, and core
// restarts. Core then takes the skipped bond for the new account's: it offers it
// to the server, which refuses it, counts it for renewal, and refunds it.
func TestSkippedBondRestore(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	c := rig.core
	acctDB, err := bolt.NewDB(filepath.Join(t.TempDir(), "dex.db"), tLogger)
	if err != nil {
		t.Fatal(err)
	}
	c.db = &tAcctDB{rig.db, acctDB}
	bondExpiry := dex.BondExpiry(c.net)
	rig.dc.cfg.BondExpiry = uint64(bondExpiry)
	wallet, tWallet := newTWallet(dcrBondAsset.ID)
	tWallet.bal = &asset.Balance{Available: 4e9}
	c.wallets[dcrBondAsset.ID] = wallet
	restart := func() {
		c.connMtx.Lock()
		c.conns = make(map[string]*dexConnection)
		c.connMtx.Unlock()
		c.loggedIn = false
		rig.queueConfig()
		if err := c.initialize(); err != nil {
			t.Fatal(err)
		}
	}
	conn := func() *dexConnection {
		c.connMtx.RLock()
		defer c.connMtx.RUnlock()
		return c.conns[tDexHost]
	}

	skipped, own := []byte{0x01}, tWallet.bondTxCoinID
	lockTime := time.Now().Add(MinBondLifetime(c.net, bondExpiry) - time.Hour) // posted an hour before the restore
	tWallet.findBond = tFoundBond(skipped)
	tWallet.findBond.LockTime = lockTime
	tWallet.feeCoinSent = own
	tWallet.setConfs(skipped, 100, nil)
	tWallet.setConfs(own, 100, nil)

	connect := func(bond []byte, expiry time.Time, penalties uint16) {
		rig.ws.queueResponse(msgjson.ConnectRoute, func(msg *msgjson.Message, f msgFunc) error {
			req := new(msgjson.Connect)
			msg.Unmarshal(req)
			sign(tDexPriv, req)
			resp, _ := msgjson.NewResponse(msg.ID, &msgjson.ConnectResult{
				Sig:         req.Sig,
				ActiveBonds: []*msgjson.Bond{{AssetID: dcrBondAsset.ID, CoinID: bond, Amount: dcrBondAsset.Amt, Expiry: uint64(expiry.Unix())}},
				Reputation:  &account.Reputation{BondedTier: 1, Penalties: penalties},
			}, nil)
			f(resp)
			return nil
		})
	}
	unknown := func() {
		rig.queueConnect(msgjson.NewError(msgjson.AccountNotFoundError, "no account"), nil, nil)
	}

	// The restore: a fresh profile, the view-only record, then discovery.
	c.conns = make(map[string]*dexConnection)
	if err := c.Login(tPW); err != nil {
		t.Fatal(err)
	}
	rig.queueConfig()
	if err := c.AddDEX(nil, tDexHost, []byte{0x1}); err != nil {
		t.Fatal(err)
	}
	connect(skipped, lockTime, 1)
	unknown()
	if _, paid, err := c.DiscoverAccount(tDexHost, tPW, []byte{0x1}); err != nil || paid {
		t.Fatalf("discovery: paid %v, error %v", paid, err)
	}

	// The first bond, with the next key. PostBond discovers once more.
	connect(skipped, lockTime, 1)
	unknown()
	rig.queuePrevalidateBond()
	rig.queuePostBond(&msgjson.PostBondResult{AssetID: dcrBondAsset.ID, Amount: dcrBondAsset.Amt,
		Reputation: &account.Reputation{BondedTier: 1}})
	connect(own, lockTime, 0)
	feed := c.NotificationFeed()
	if _, err := c.PostBond(&PostBondForm{Addr: tDexHost, AppPass: tPW, Asset: &dcrBondAsset.ID, Bond: dcrBondAsset.Amt}); err != nil {
		t.Fatal(err)
	}
	for timeout := time.After(5 * time.Second); ; { // the note is the first bond goroutine's last act
		select {
		case n := <-feed.C:
			if n.Topic() != TopicAccountRegistered {
				continue
			}
		case <-timeout:
			t.Fatal("account not registered")
		}
		break
	}

	// The restart and login. The server refuses the skipped key's bond.
	restart()
	connect(own, lockTime, 0)
	posted := make(chan []byte, 5)
	rig.ws.queueResponse(msgjson.PostBondRoute, func(msg *msgjson.Message, f msgFunc) error {
		req := new(msgjson.PostBond)
		msg.Unmarshal(req)
		posted <- req.CoinID
		resp, _ := msgjson.NewResponse(msg.ID, nil, msgjson.NewError(msgjson.BondError,
			"invalid bond transaction - account commitment does not match pubkey"))
		f(resp)
		return nil
	})
	if err := c.Login(tPW); err != nil {
		t.Fatal(err)
	}
	for timeout := time.After(5 * time.Second); ; {
		select {
		case n := <-feed.C:
			if n.Topic() != TopicBondPostError {
				continue
			}
			const want = "postbond request error (will retry): rpc error: error code 66: " +
				"invalid bond transaction - account commitment does not match pubkey (*core.Error)"
			if n.Subject() != "Bond post error" || n.Details() != want {
				t.Fatalf("notice %q: %q", n.Subject(), n.Details())
			}
		case <-timeout:
			t.Fatal("no bond post error")
		}
		break
	}
	if coin := <-posted; !bytes.Equal(coin, skipped) {
		t.Fatalf("offered bond %x", coin)
	}

	// Both bonds count as the new account's. Its renewal comes a pending buffer
	// before its own bond expires, unless the skipped bond is the newer one:
	// then it comes a buffer before that one expires, so after the own bond's
	// expiry by the time between the two, less the buffer. With one penalty comp,
	// core takes the skipped bond for a penalized tier and posts one bond more, a
	// buffer before the older of the two expires.
	acct := conn().acct
	acct.authMtx.Lock()
	if live := len(acct.bonds); live != 2 || acct.targetTier != 1 || acct.penaltyComps != 0 {
		t.Fatalf("%d live bonds, target tier %d, penalty comps %d; want 2, 1, 0", live, acct.targetTier, acct.penaltyComps)
	}
	acct.authMtx.Unlock()
	start := time.Now().Unix()
	for _, net := range []dex.Network{dex.Mainnet, dex.Testnet} {
		c.net = net
		expiry, buffer := dex.BondExpiry(net), pendingBuffer(net)
		conn().cfg.BondExpiry = uint64(expiry)
		life := int64(MinBondLifetime(net, expiry) / time.Second)
		step := buffer / 30
		live := life - expiry - 2*buffer // the new account's bond is live and strong at the start
		for i, newer := range []int64{-live, -live / 2, 0, live / 2, live, -live, -live / 2, 0, live / 2, live} {
			comps := uint16(i / 5)
			ownLock := start + life - max(newer, 0)
			bond := func(coinID []byte, lockTime int64) *db.Bond {
				return &db.Bond{AssetID: dcrBondAsset.ID, CoinID: coinID, Amount: dcrBondAsset.Amt, Strength: 1,
					LockTime: uint64(lockTime), Confirmed: true}
			}
			acct.authMtx.Lock()
			acct.pendingBonds, acct.expiredBonds, acct.penaltyComps = nil, nil, comps
			acct.bonds = []*db.Bond{bond(skipped, ownLock+newer), bond(own, ownLock)}
			acct.rep = account.Reputation{BondedTier: 1} // the server counts only the account's own bond
			acct.authMtx.Unlock()
			now := start
			for ; now < start+2*life; now += step {
				if c.bondStateOfDEX(conn(), c.dexBondConfig(conn(), now)).mustPost > 0 {
					break
				}
			}
			late, want := now-(ownLock-expiry), max(newer, 0)-buffer
			if comps == 1 {
				want = min(newer, 0) - buffer
			}
			if late < want || late > want+step {
				t.Errorf("%v, %d penalty comps, skipped bond newer by %v: bond posted %v after the own bond's expiry, want %v", net, comps,
					time.Duration(newer)*time.Second, time.Duration(late)*time.Second, time.Duration(want)*time.Second)
			}
		}
	}

	// The refund, once its lock time has passed and core has started again.
	c.net = dex.Mainnet
	tWallet.contractExpired, tWallet.refundBondCoin = true, &tCoin{}
	ai, err := acctDB.Account(tDexHost)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range ai.Bonds {
		if bytes.Equal(b.CoinID, skipped) {
			b.LockTime = uint64(time.Now().Add(-time.Minute).Unix())
			if err := acctDB.AddBond(tDexHost, b); err != nil {
				t.Fatal(err)
			}
		}
	}
	restart()
	connect(own, lockTime, 0)
	if err := c.Login(tPW); err != nil {
		t.Fatal(err)
	}
	c.rotateBonds(c.ctx)
	for sent := false; !sent; { // a bond with no refund sent is marked refunded too
		select {
		case n := <-feed.C:
			sent = n.Topic() == TopicBondRefunded
		default:
			t.Fatal("no refund sent")
		}
	}
	ai, err = acctDB.Account(tDexHost)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range ai.Bonds {
		if want := bytes.Equal(b.CoinID, skipped); b.Refunded != want {
			t.Fatalf("bond %x: refunded %v, want %v", b.CoinID, b.Refunded, want)
		}
	}
}
