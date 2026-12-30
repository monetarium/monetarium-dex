//go:build !harness && !botlive

package core

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/msgjson"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"
	"decred.org/dcrdex/dex/wait"
)

// The events of a stop test.
const (
	evKeyIndex = "bond key index used"
	evFunded   = "funded"
	evSent     = "sent"
	evStored   = "stored"
	evReturned = "coins returned"
	evStopped  = "DB stopped"
)

// tStopRig is a testRig with a running Core. It logs what is sent, stored and
// returned, and when the DB stops. A send waits for finish to be closed, or
// funding does if holdFunding.
type tStopRig struct {
	*testRig
	holdFunding bool
	mtx         sync.Mutex
	events      []string
	sending     chan struct{} // gets a value when it waits for finish
	finish      chan struct{}
	stop        context.CancelFunc
	stopped     chan struct{} // closed when Run returns
}

func (r *tStopRig) log(event string) {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	r.events = append(r.events, event)
}

func (r *tStopRig) logged() []string {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	return slices.Clone(r.events)
}

func (r *tStopRig) act(event string, hold bool) {
	if hold {
		r.sending <- struct{}{}
		<-r.finish
	}
	r.log(event)
}

func (r *tStopRig) send() { r.act(evSent, !r.holdFunding) }
func (r *tStopRig) fund() { r.act(evFunded, r.holdFunding) }

// tStopDB logs the stores that a bond, an order or a match needs.
type tStopDB struct {
	*TDB
	r *tStopRig
}

func (d *tStopDB) Run(ctx context.Context) {
	<-ctx.Done()
	d.r.log(evStopped)
}
func (d *tStopDB) Accounts() ([]*db.AccountInfo, error) { return nil, nil }
func (d *tStopDB) NextBondKeyIndex(uint32) (uint32, error) {
	d.r.log(evKeyIndex) // the next call gets another index
	return 0, nil
}
func (d *tStopDB) AddBond(string, *db.Bond) error  { d.r.log(evStored); return nil }
func (d *tStopDB) UpdateOrder(*db.MetaOrder) error { d.r.log(evStored); return nil }
func (d *tStopDB) UpdateMatch(*db.MetaMatch) error { d.r.log(evStored); return nil }
func (d *tStopDB) UpdateOrderAndMatches(order.OrderID, *db.OrderMetaData, []*db.MetaMatch) error {
	d.r.log(evStored)
	return nil
}
func (d *tStopDB) UpdateOrderMetaData(order.OrderID, *db.OrderMetaData) error {
	d.r.log(evStored)
	return nil
}

// tStopWallet logs what it sends, funds and returns.
type tStopWallet struct {
	*TXCWallet
	r *tStopRig
}

func (w *tStopWallet) SendTransaction(rawTx []byte) ([]byte, error) {
	w.r.send()
	return w.bondTxCoinID, nil
}

func (w *tStopWallet) Send(address string, value, feeRate uint64) (asset.Coin, error) {
	w.r.send()
	return w.TXCWallet.Send(address, value, feeRate)
}

func (w *tStopWallet) Swap(swaps *asset.Swaps) ([]asset.Receipt, asset.Coin, uint64, error) {
	w.r.send()
	return w.TXCWallet.Swap(swaps)
}

func (w *tStopWallet) AccelerateOrder(swapCoins, accelerationCoins []dex.Bytes, changeCoin dex.Bytes, required, feeRate uint64) (asset.Coin, string, error) {
	w.r.send()
	return w.TXCWallet.AccelerateOrder(swapCoins, accelerationCoins, changeCoin, required, feeRate)
}

func (w *tStopWallet) FundOrder(ord *asset.Order) (asset.Coins, []dex.Bytes, uint64, error) {
	w.r.fund()
	return w.TXCWallet.FundOrder(ord)
}

func (w *tStopWallet) FundMultiOrder(ord *asset.MultiOrder, _ uint64) ([]asset.Coins, [][]dex.Bytes, uint64, error) {
	w.r.fund()
	return []asset.Coins{w.fundingCoins}, [][]dex.Bytes{w.fundRedeemScripts}, 0, nil
}

func (w *tStopWallet) ReturnCoins(asset.Coins) error {
	time.Sleep(100 * time.Millisecond) // time for a stop that does not wait
	w.r.log(evReturned)
	return nil
}

// newStopRig starts a Core that the server accepts one order from, or refuses
// it if rejectOrder.
func newStopRig(t *testing.T, rejectOrder, holdFunding bool) *tStopRig {
	rig := newTestRig()
	t.Cleanup(rig.shutdown)
	r := &tStopRig{
		testRig:     rig,
		holdFunding: holdFunding,
		sending:     make(chan struct{}, 1),
		finish:      make(chan struct{}),
		stopped:     make(chan struct{}),
	}
	c := rig.core
	c.cfg.NoRateSources = true
	c.db = &tStopDB{rig.db, r}
	c.latencyQ = wait.NewTickerQueue(5 * time.Millisecond)
	c.ready = make(chan struct{})
	c.bondXPriv, _ = deriveBondXPriv(encode.RandomBytes(32))
	c.loggedIn = true
	for _, assetID := range []uint32{tUTXOAssetA.ID, tUTXOAssetB.ID} {
		w, tWallet := newTWallet(assetID)
		tWallet.bal = &asset.Balance{Available: 1e12}
		tWallet.fundingCoins = asset.Coins{&tCoin{id: encode.RandomBytes(36), val: 1e12}}
		tWallet.fundRedeemScripts = []dex.Bytes{nil}
		tWallet.swapReceipts = []asset.Receipt{&tReceipt{coin: &tCoin{id: encode.RandomBytes(36)}}}
		w.address = ordertest.RandomAddress()
		w.pw = slices.Clone(tPW) // the stop clears it
		w.Wallet = &tStopWallet{tWallet, r}
		c.wallets[assetID] = w
	}
	rig.queuePrevalidateBond()
	rig.ws.queueResponse(msgjson.LimitRoute, func(msg *msgjson.Message, f msgFunc) error {
		msgOrder := new(msgjson.LimitOrder)
		if err := msg.Unmarshal(msgOrder); err != nil {
			return err
		}
		r.send()
		if rejectOrder {
			return tErr
		}
		f(orderResponse(msg.ID, msgOrder, convertMsgLimitOrder(msgOrder), false, false, false))
		return nil
	})

	var ctx context.Context
	ctx, r.stop = context.WithCancel(tCtx)
	t.Cleanup(r.stop)
	go func() {
		defer close(r.stopped)
		c.Run(ctx)
	}()
	<-c.ready
	return r
}

// addTrade adds an order with one match in which we are the maker.
func (r *tStopRig) addTrade(t *testing.T, status order.MatchStatus) *trackedTrade {
	t.Helper()
	_, dbOrder, preImg, addr := makeLimitOrder(r.dc, true, dcrBtcLotSize, dcrBtcRateStep*10)
	dbOrder.MetaData.Status = order.OrderStatusExecuted
	wallets, _, _, err := r.core.walletSet(r.dc, tUTXOAssetA.ID, tUTXOAssetB.ID, true)
	if err != nil {
		t.Fatalf("walletSet error: %v", err)
	}
	trade := newTrackedTrade(dbOrder, preImg, r.dc, r.core.lockTimeTaker, r.core.lockTimeMaker,
		r.core.db, r.queue, wallets, nil, r.core.notify, r.core.formatDetails)
	trade.readyToTick = true
	match := &matchTracker{
		prefix:      trade.Prefix(),
		trade:       trade.Trade(),
		activeAsked: time.Now(),
		MetaMatch: db.MetaMatch{
			MetaData: &db.MatchMetaData{Proof: db.MatchProof{Auth: db.MatchAuth{MatchStamp: uint64(time.Now().UnixMilli())}}},
			UserMatch: &order.UserMatch{
				OrderID:     trade.ID(),
				MatchID:     ordertest.RandomMatchID(),
				Address:     addr,
				Side:        order.Maker,
				Status:      status,
				Quantity:    dcrBtcLotSize,
				Rate:        dcrBtcRateStep * 10,
				FeeRateSwap: tMaxFeeRate,
			},
		},
	}
	if status >= order.MakerSwapCast {
		match.MetaData.Proof.MakerSwap = encode.RandomBytes(36)
		trade.metaData.ChangeCoin = encode.RandomBytes(36)
	}
	trade.matches[match.MatchID] = match
	r.dc.tradeMtx.Lock()
	r.dc.trades[trade.ID()] = trade
	r.dc.tradeMtx.Unlock()
	return trade
}

var tStopTradeForm = &TradeForm{
	Host: tDexHost, IsLimit: true, Sell: true, Base: tUTXOAssetA.ID, Quote: tUTXOAssetB.ID,
	Qty: dcrBtcLotSize, Rate: dcrBtcRateStep * 1000,
}

// tStopCalls are the calls that send something and store its record. Each
// returns what to run, which returns an error if the call reports one.
var tStopCalls = []struct {
	name    string
	prepare func(*testing.T, *tStopRig) func() error
	silent  bool     // reports no error
	want    []string // the events of a call that starts before the stop, up to the stop
}{
	{"bond", func(_ *testing.T, r *tStopRig) func() error {
		return func() error {
			_, err := r.core.PostBond(&PostBondForm{Addr: tDexHost, AppPass: tPW, Asset: &dcrBondAsset.ID, Bond: dcrBondAsset.Amt})
			return err
		}
	}, false, []string{evKeyIndex, evStored, evSent}},
	{"order", func(_ *testing.T, r *tStopRig) func() error {
		return func() error {
			_, err := r.core.Trade(tPW, tStopTradeForm)
			return err
		}
	}, false, []string{evFunded, evSent, evStored}},
	{"async order", func(_ *testing.T, r *tStopRig) func() error {
		return func() error {
			_, err := r.core.TradeAsync(tPW, tStopTradeForm)
			return err
		}
	}, false, []string{evFunded, evSent, evStored}},
	{"multi-order", func(_ *testing.T, r *tStopRig) func() error {
		return func() error {
			f := tStopTradeForm
			return r.core.MultiTrade(tPW, &MultiTradeForm{Host: f.Host, Sell: f.Sell, Base: f.Base, Quote: f.Quote,
				Placements: []*QtyRate{{Qty: f.Qty, Rate: f.Rate}}})[0].Error
		}
	}, false, []string{evFunded, evSent, evStored}},
	{"send", func(_ *testing.T, r *tStopRig) func() error {
		r.core.wallets[tUTXOAssetA.ID].Wallet.(*tStopWallet).sendCoin = &tCoin{id: encode.RandomBytes(36)}
		return func() error {
			_, err := r.core.Send(tPW, tUTXOAssetA.ID, 1e8, "addr", false)
			return err
		}
	}, false, []string{evSent}},
	{"swap", func(t *testing.T, r *tStopRig) func() error {
		trade := r.addTrade(t, order.NewlyMatched)
		return func() error {
			r.core.schedTradeTick(trade)
			return nil
		}
	}, true, []string{evSent, evStored}}, // the order's change coin and the match together
	{"acceleration", func(t *testing.T, r *tStopRig) func() error {
		trade := r.addTrade(t, order.MakerSwapCast)
		return func() error {
			_, err := r.core.AccelerateOrder(tPW, trade.ID().Bytes(), 55)
			return err
		}
	}, false, []string{evSent, evStored}},
}

// TestStopWaitsForRecord stops Core while a call is sending: the DB must stop
// only after the call has stored its record.
func TestStopWaitsForRecord(t *testing.T) {
	const timeout = 10 * time.Second
	for _, tt := range tStopCalls {
		t.Run(tt.name, func(t *testing.T) {
			r := newStopRig(t, false, false)
			call := tt.prepare(t, r)
			done := make(chan error, 1)
			go func() { done <- call() }()
			select {
			case <-r.sending:
			case <-time.After(timeout):
				t.Fatal("nothing sent")
			}

			r.stop()
			select {
			case <-r.stopped:
				t.Errorf("Core stopped during the call")
			case <-time.After(200 * time.Millisecond):
			}
			close(r.finish)
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("error: %v", err)
				}
			case <-time.After(timeout):
				t.Fatal("the call does not return")
			}
			select {
			case <-r.stopped:
			case <-time.After(timeout):
				t.Fatal("Core does not stop after the call")
			}
			if got, want := r.logged(), append(slices.Clone(tt.want), evStopped); !slices.Equal(got[:min(len(got), len(want))], want) {
				t.Errorf("events %q, want %q", got, want)
			}
		})
	}
}

// TestStopRefusesNewCalls starts each call once Core has begun to stop: it must
// fail with nothing funded, stored or sent.
func TestStopRefusesNewCalls(t *testing.T) {
	const timeout = 10 * time.Second
	for _, tt := range tStopCalls {
		t.Run(tt.name, func(t *testing.T) {
			r := newStopRig(t, false, false)
			call := tt.prepare(t, r)
			close(r.finish)

			// A hold of our own keeps the stop in its wait.
			release, err := r.core.holdStop()
			if err != nil {
				t.Fatalf("holdStop error: %v", err)
			}
			r.stop()
			for start := time.Now(); ; time.Sleep(time.Millisecond) {
				extra, err := r.core.holdStop()
				if err != nil {
					break
				}
				extra()
				if time.Since(start) > timeout {
					t.Fatal("holdStop gives no error after the stop")
				}
			}

			if err := call(); err == nil && !tt.silent {
				t.Error("no error")
			}
			if tt.silent {
				time.Sleep(200 * time.Millisecond) // it runs in the background
			}
			if got := r.logged(); len(got) != 0 {
				t.Errorf("events %q, want none", got)
			}
			release()
			select {
			case <-r.stopped:
			case <-time.After(timeout):
				t.Fatal("Core does not stop")
			}
		})
	}
}

// TestStopReturnsCoins stops Core while an order is being funded, or while the
// server has it, and the order then fails: its coins must be returned before
// the wallets are disconnected.
func TestStopReturnsCoins(t *testing.T) {
	const timeout = 10 * time.Second
	for _, tt := range tStopCalls {
		if tt.want[0] != evFunded {
			continue
		}
		for _, during := range []string{"funding", "sending"} {
			t.Run(tt.name+", "+during, func(t *testing.T) {
				r := newStopRig(t, true, during == "funding")
				call := tt.prepare(t, r)
				done := make(chan struct{})
				go func() {
					defer close(done)
					call() // the async order fails after it returns
				}()
				<-r.sending
				r.stop()
				close(r.finish)
				<-done
				select {
				case <-r.stopped:
				case <-time.After(timeout):
					t.Fatal("Core does not stop after the call")
				}
				if got, want := r.logged(), []string{evFunded, evSent, evReturned, evStopped}; !slices.Equal(got, want) {
					t.Errorf("events %q, want %q", got, want)
				}
			})
		}
	}
}
