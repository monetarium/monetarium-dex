//go:build !harness && !botlive

package core

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
)

// tRecoverer is a built-in wallet that can be made again from the seed.
type tRecoverer struct {
	*TXCWallet
	cfg      map[string]string
	moveErr  error
	moving   func()
	connect  func()
	balance  func()
	moves    int
	connects atomic.Int32
}

func (w *tRecoverer) GetRecoveryCfg() (map[string]string, error) { return w.cfg, nil }

func (w *tRecoverer) Move(string) error {
	w.moves++
	if w.moving != nil {
		w.moving()
	}
	return w.moveErr
}

func (w *tRecoverer) Balance() (*asset.Balance, error) {
	if w.balance != nil {
		w.balance()
	}
	return w.TXCWallet.Balance()
}

func (w *tRecoverer) Connect(ctx context.Context) (*sync.WaitGroup, error) {
	w.connects.Add(1)
	if w.connect != nil {
		w.connect()
	}
	if w.connectErr != nil {
		return nil, w.connectErr
	}
	return w.TXCWallet.Connect(ctx)
}

type tRecoverDriver struct {
	*tDriver
	createErr, openErr error
	created            []*asset.CreateWalletParams
}

func (d *tRecoverDriver) Open(*asset.WalletConfig, dex.Logger, dex.Network) (asset.Wallet, error) {
	if len(d.created) == 0 {
		return nil, errors.New("opened before it was created")
	}
	return d.wallet, d.openErr
}

func (d *tRecoverDriver) Exists(string, string, map[string]string, dex.Network) (bool, error) {
	return true, nil
}

func (d *tRecoverDriver) Create(p *asset.CreateWalletParams) error {
	d.created = append(d.created, p)
	return d.createErr
}

// tRecoverRig has a wallet that is not connected, as one with damaged files, and
// a trade that is to use it.
func tRecoverRig(t *testing.T, assetID uint32) (*testRig, *tRecoverDriver, *xcWallet, *tRecoverer, *tRecoverer, *trackedTrade) {
	t.Helper()
	rig := newTestRig()
	t.Cleanup(rig.shutdown)
	c := rig.core
	c.pendingWallets = make(map[uint32]bool)

	recoverer := func(assetID uint32) (*xcWallet, *tRecoverer) {
		xc, w := newTWallet(assetID)
		r := &tRecoverer{TXCWallet: w}
		xc.Wallet, xc.connector, xc.walletType = r, dex.NewConnectionMaster(r), "type"
		return xc, r
	}
	damaged, damagedWallet := recoverer(assetID)
	damaged.hookedUp = false
	_, newWallet := recoverer(assetID)

	winfo := *tWalletInfo
	winfo.AvailableWallets = []*asset.WalletDefinition{{Type: "type", Seeded: true}}
	driver := &tRecoverDriver{tDriver: &tDriver{wallet: newWallet, winfo: &winfo}}
	asset.Register(assetID, driver)
	rig.db.wallet = &db.Wallet{AssetID: assetID, Type: "type", Settings: map[string]string{}, EncryptedPW: []byte{1}}
	c.wallets[assetID] = damaged

	// Not connected yet either, and locked: resuming the trade takes a while and
	// the password.
	other, _ := recoverer(tUTXOAssetA.ID)
	other.hookedUp, other.pw = false, nil
	c.wallets[tUTXOAssetA.ID] = other
	trade := &trackedTrade{
		Order: &order.LimitOrder{P: order.Prefix{BaseAsset: assetID, QuoteAsset: tUTXOAssetA.ID, ServerTime: time.Now()}},
		dc:    rig.dc,
		metaData: &db.OrderMetaData{
			Status: order.OrderStatusExecuted,
		},
		wallets: &walletSet{fromWallet: other, quoteWallet: other, toWallet: damaged, baseWallet: damaged},
		matches: map[order.MatchID]*matchTracker{ordertest.RandomMatchID(): {
			MetaMatch: db.MetaMatch{MetaData: &db.MatchMetaData{}, UserMatch: &order.UserMatch{Address: "a"}},
		}},
		// Not ready to tick: the login could not resume it.
	}
	trade.ID() // computes it, as a login does
	rig.dc.tradeMtx.Lock()
	rig.dc.trades[order.OrderID{1}] = trade
	rig.dc.tradeMtx.Unlock()
	t.Cleanup(func() {
		for _, id := range []uint32{assetID, tUTXOAssetA.ID} {
			if w, found := c.wallet(id); found && w.connected() {
				w.Disconnect()
			}
		}
	})
	return rig, driver, damaged, damagedWallet, newWallet, trade
}

// TestRecoverWallet checks that a recovery that fails at any step can be asked
// for again, and that a successful one gives the trades the new wallet and does
// not touch the old one any more.
func TestRecoverWallet(t *testing.T) {
	const assetID uint32 = 54322
	rig, driver, damaged, damagedWallet, newWallet, trade := tRecoverRig(t, assetID)
	c := rig.core
	birthday := time.Unix(1_780_000_000, 0)
	c.credMtx.Lock()
	c.credentials.Birthday = birthday
	c.credMtx.Unlock()

	for _, step := range []struct {
		name string
		err  *error
		with error
	}{
		{"move", &damagedWallet.moveErr, tErr},
		{"create", &driver.createErr, tErr},
		{"load", &driver.openErr, tErr},
		{"connect", &newWallet.connectErr, tErr},
	} {
		*step.err = step.with
		if err := c.RecoverWallet(assetID, tPW, true); !errors.Is(err, step.with) {
			t.Fatalf("%s: wrong error %v", step.name, err)
		}
		*step.err = nil
		if w, _ := c.wallet(assetID); w != damaged {
			t.Fatalf("%s: no wallet to recover again", step.name)
		}
		if step.name == "move" && len(driver.created) != 0 {
			t.Fatal("created over files that were not moved")
		}
	}

	// The redeem failed before, and its next try was put off. So was a swap from
	// the wallet in another trade. The other delays are not of this wallet.
	delayed := func(swap bool) *matchTracker {
		m := &matchTracker{suspectSwap: swap, suspectRedeem: !swap}
		m.MetaMatch = db.MetaMatch{MetaData: &db.MatchMetaData{}, UserMatch: &order.UserMatch{Address: "a"}}
		m.delayTicks(time.Hour)
		return m
	}
	redeem, otherSwap, swap, otherRedeem, unrelated := delayed(false), delayed(true), delayed(true), delayed(false), delayed(false)
	trade.matches = map[order.MatchID]*matchTracker{{1}: redeem, {2}: otherSwap}
	other := trade.wallets.fromWallet
	rig.dc.tradeMtx.Lock()
	for i, tt := range []struct {
		base, quote uint32
		wallets     *walletSet
		matches     map[order.MatchID]*matchTracker
	}{
		{tUTXOAssetA.ID, assetID, &walletSet{fromWallet: damaged, quoteWallet: damaged, toWallet: other, baseWallet: other},
			map[order.MatchID]*matchTracker{{3}: swap, {4}: otherRedeem}},
		{tUTXOAssetA.ID, tUTXOAssetB.ID, &walletSet{fromWallet: other, quoteWallet: other, toWallet: other, baseWallet: other},
			map[order.MatchID]*matchTracker{{5}: unrelated}},
	} {
		tr := &trackedTrade{
			Order:       &order.LimitOrder{P: order.Prefix{BaseAsset: tt.base, QuoteAsset: tt.quote, ServerTime: time.Now()}},
			dc:          rig.dc,
			metaData:    &db.OrderMetaData{Status: order.OrderStatusExecuted},
			wallets:     tt.wallets,
			matches:     tt.matches,
			readyToTick: true,
		}
		tr.ID()
		rig.dc.trades[order.OrderID{byte(2 + i)}] = tr
	}
	rig.dc.tradeMtx.Unlock()
	isDelayed := func(m *matchTracker) bool {
		delayed, _ := m.exceptions()
		return delayed
	}
	// The redeem must not wait for another wallet's connect, which the trade
	// waits for.
	other.Wallet.(*tRecoverer).connect = func() {
		time.Sleep(50 * time.Millisecond)
		if isDelayed(redeem) {
			t.Error("the redeem waits for another wallet")
		}
	}

	// The trades still have the old wallet here. Trades resumed by the new one's
	// connect would open the new files with it.
	newWallet.balance = func() { time.Sleep(50 * time.Millisecond) }

	if err := c.RecoverWallet(assetID, tPW, true); err != nil {
		t.Fatalf("asked again: %v", err)
	}
	// Resumed while the password is known, not later. The mutex is held until then.
	if !trade.mtx.TryRLock() {
		t.Fatal("the trade is still being resumed")
	}
	ready := trade.readyToTick
	trade.mtx.RUnlock()
	if !ready {
		t.Error("the trade was not resumed")
	}
	if isDelayed(redeem) || isDelayed(swap) {
		t.Error("the redeem or the swap still waits for its next try")
	}
	if !isDelayed(otherSwap) || !isDelayed(otherRedeem) || !isDelayed(unrelated) {
		t.Error("a delay of another wallet was ended")
	}
	w, _ := c.wallet(assetID)
	if w == nil || w.Wallet != asset.Wallet(newWallet) || !w.connected() {
		t.Fatal("the new wallet is not in place")
	}
	time.Sleep(50 * time.Millisecond) // for a goroutine that resumes trades
	trade.mtx.RLock()
	defer trade.mtx.RUnlock()
	if trade.wallets.toWallet != w || trade.wallets.baseWallet != w {
		t.Error("the trade still has the old wallet")
	}
	if n := damagedWallet.connects.Load(); n != 0 {
		t.Errorf("the old wallet was connected %d times", n)
	}
	for i, p := range driver.created { // the first one failed
		if p.Birthday != uint64(birthday.Unix()) {
			t.Errorf("birthday %d, expected %d", p.Birthday, birthday.Unix())
		}
		if p.Type != "type" {
			t.Errorf("wallet type %q", p.Type)
		}
		if len(p.Seed) == 0 || len(p.Pass) == 0 {
			t.Errorf("creation %d without a seed or a password", i)
		}
		for _, b := range append(p.Seed, p.Pass...) {
			if b != 0 {
				t.Fatalf("creation %d left the seed or the password in memory", i)
			}
		}
	}
}

// TestRecoverWalletTwice checks that a second recovery of the same wallet, or its
// creation, is refused until the first ends.
func TestRecoverWalletTwice(t *testing.T) {
	const assetID uint32 = 54323
	rig, _, _, damagedWallet, newWallet, _ := tRecoverRig(t, assetID)
	tries := 0
	again := func() {
		if tries++; tries > 2 {
			return // one that was not refused
		}
		// Not because the wallet is out of the map.
		if err := rig.core.RecoverWallet(assetID, tPW, true); err == nil || errorHasCode(err, missingWalletErr) {
			t.Errorf("the second recovery: %v", err)
		}
		if err := rig.core.CreateWallet(tPW, nil, &WalletForm{AssetID: assetID, Type: "type"}); err == nil {
			t.Error("the wallet was created during its recovery")
		}
	}
	damagedWallet.moving, newWallet.connect = again, again
	if err := rig.core.RecoverWallet(assetID, tPW, true); err != nil {
		t.Fatal(err)
	}
	if tries != 2 {
		t.Errorf("tried %d times", tries)
	}
	const unknown = 54399
	if err := rig.core.RecoverWallet(unknown, tPW, true); !errorHasCode(err, missingWalletErr) {
		t.Errorf("a wallet that is not there: %v", err)
	}
}

// TestRecoverWorkingWallet checks that a wallet that worked is closed before its
// files are moved, connected again when the recovery fails, and that the new one
// gets its recovery settings.
func TestRecoverWorkingWallet(t *testing.T) {
	const assetID uint32 = 54325
	rig, driver, old, oldWallet, _, trade := tRecoverRig(t, assetID)
	if err := old.Connect(); err != nil {
		t.Fatal(err)
	}
	oldWallet.moving = func() {
		if old.connected() {
			t.Error("moved while it was open")
		}
	}
	for i, step := range []*error{&oldWallet.moveErr, &driver.createErr} {
		*step = tErr
		if err := rig.core.RecoverWallet(assetID, tPW, true); !errors.Is(err, tErr) {
			t.Fatalf("wrong error: %v", err)
		}
		*step = nil
		if w, _ := rig.core.wallet(assetID); w != old || !w.connected() {
			t.Fatal("the old wallet was not connected again")
		}
		if n := oldWallet.connects.Load(); n != int32(i+2) {
			t.Fatalf("connected %d times", n)
		}
		// Trades resumed in the background connect their other wallet, and could
		// open the old one during the next recovery.
		time.Sleep(50 * time.Millisecond)
		if n := trade.wallets.fromWallet.Wallet.(*tRecoverer).connects.Load(); n != 0 {
			t.Fatal("a failed recovery resumed the trades")
		}
	}
	oldWallet.cfg = map[string]string{"addresses": "7"}
	rig.core.credMtx.Lock()
	rig.core.credentials.Birthday = time.Time{} // as older credentials have it
	rig.core.credMtx.Unlock()
	if err := rig.core.RecoverWallet(assetID, tPW, true); err != nil {
		t.Fatal(err)
	}
	created := driver.created[len(driver.created)-1]
	if got := created.Settings["addresses"]; got != "7" {
		t.Errorf("the new wallet was made with %q addresses", got)
	}
	if created.Birthday != 0 {
		t.Errorf("birthday %d", created.Birthday)
	}
}

// TestRecoverWalletLocked checks that the new wallet stays in place when it is
// connected and only its unlock fails, and can be recovered again.
func TestRecoverWalletLocked(t *testing.T) {
	const assetID uint32 = 54324
	rig, _, _, _, newWallet, _ := tRecoverRig(t, assetID)
	newWallet.locked, newWallet.unlockErr = true, tErr
	if err := rig.core.RecoverWallet(assetID, tPW, true); !errors.Is(err, tErr) {
		t.Fatalf("wrong error: %v", err)
	}
	if w, _ := rig.core.wallet(assetID); w == nil || w.Wallet != asset.Wallet(newWallet) || !w.connected() {
		t.Fatal("the new wallet is not in place")
	}
	newWallet.unlockErr = nil
	for range 2 { // after a failure, and after a success
		if err := rig.core.RecoverWallet(assetID, tPW, true); err != nil {
			t.Fatalf("asked again: %v", err)
		}
	}
}

// TestRecoverWalletStop checks that a stop waits until a recovery has a connected
// wallet in the map, for the stop to close, and that none starts after it.
func TestRecoverWalletStop(t *testing.T) {
	for i, moveErr := range []error{nil, tErr} {
		assetID := uint32(54326 + i)
		rig, _, old, oldWallet, newWallet, trade := tRecoverRig(t, assetID)
		c := rig.core
		if err := old.Connect(); err != nil {
			t.Fatal(err)
		}
		oldWallet.moveErr = moveErr
		slow := func() { time.Sleep(50 * time.Millisecond) }
		oldWallet.connect = slow // again, after a failed move
		newWallet.connect, newWallet.balance = slow, slow
		connected, stopped := make(chan bool, 1), make(chan struct{})
		oldWallet.moving = func() {
			c.stopMtx.Lock()
			c.stopping = true
			c.stopMtx.Unlock()
			go func() {
				c.wg.Wait() // as Run does
				w, found := c.wallet(assetID)
				connected <- found && w.connected()
				close(stopped)
			}()
			time.Sleep(50 * time.Millisecond) // for a stop that does not wait
		}
		// The trade's other wallet, which can take long.
		trade.wallets.fromWallet.Wallet.(*tRecoverer).connect = func() {
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Error("the stop waits for another wallet")
			}
		}
		if err := c.RecoverWallet(assetID, tPW, true); !errors.Is(err, moveErr) {
			t.Fatalf("move error %v: %v", moveErr, err)
		}
		select {
		case is := <-connected:
			if !is {
				t.Errorf("move error %v: the stop did not wait", moveErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("move error %v: the stop still waits", moveErr)
		}
		oldWallet.moving = nil
		if err := c.RecoverWallet(assetID, tPW, true); err == nil {
			t.Error("a recovery started after the stop")
		}
		if oldWallet.moves != 1 || newWallet.moves != 0 {
			t.Errorf("moved %d and %d times", oldWallet.moves, newWallet.moves)
		}
	}
}

// TestBondWaiterWithoutWallet checks that a block that comes while the wallet is
// closed, or out of the map, leaves the wait for a bond's confirmations as it was.
func TestBondWaiterWithoutWallet(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	c, assetID := rig.core, tUTXOAssetA.ID
	xc, w := newTWallet(assetID)
	c.updateWallet(assetID, xc)
	bond := &asset.Bond{AssetID: assetID, CoinID: []byte{1}}
	w.setConfs(bond.CoinID, 0, nil)
	c.monitorBondConfs(rig.dc, bond, 2)

	c.waiterMtx.RLock()
	defer c.waiterMtx.RUnlock()
	if len(c.blockWaiters) != 1 {
		t.Fatalf("%d waiters", len(c.blockWaiters))
	}
	w.setConfs(bond.CoinID, 0, tErr) // as of a wallet that was closed
	for _, step := range []func(){xc.Disconnect, func() { c.removeWallet(assetID) }} {
		step()
		for _, waiter := range c.blockWaiters {
			if done, err := waiter.trigger(); done || err != nil {
				t.Fatalf("done %v, error %v", done, err)
			}
		}
	}
}

// tNeverOpened panics as a built-in wallet does before its first connect.
type tNeverOpened struct{ *TXCWallet }

func (tNeverOpened) Balance() (*asset.Balance, error) {
	var w *TXCWallet
	return w.Balance()
}

// TestBalanceNotConnected checks that the balance of a wallet that never
// connected is an error and no panic.
func TestBalanceNotConnected(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	xc, w := newTWallet(tUTXOAssetA.ID)
	xc.Wallet, xc.hookedUp = tNeverOpened{w}, false
	if _, err := rig.core.updateWalletBalance(xc); !errors.Is(err, errWalletNotConnected) {
		t.Fatalf("wrong error: %v", err)
	}
}

// TestRecoverDisabledWallet checks that the trades get the new wallet though it is
// disabled, so that they go on once it is enabled.
func TestRecoverDisabledWallet(t *testing.T) {
	const assetID uint32 = 54329
	rig, _, old, _, _, trade := tRecoverRig(t, assetID)
	old.disabled, rig.db.wallet.Disabled = true, true
	if err := rig.core.RecoverWallet(assetID, tPW, true); err != nil {
		t.Fatal(err)
	}
	w, _ := rig.core.wallet(assetID)
	if w == old || !w.isDisabled() || w.connected() {
		t.Fatal("no new disabled wallet in place")
	}
	if trade.toWallet() != w || trade.wallets.baseWallet != w {
		t.Error("the trade still has the old wallet")
	}
}
