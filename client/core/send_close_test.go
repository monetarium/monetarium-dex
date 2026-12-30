//go:build !harness && !botlive

package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/encode"
)

// tSlowSender is a wallet whose sends wait, and that knows when it is closed.
type tSlowSender struct {
	*TXCWallet
	sending chan struct{} // one for each send begun
	finish  chan struct{}
	closed  chan struct{}
}

func (w *tSlowSender) Connect(ctx context.Context) (*sync.WaitGroup, error) {
	var wg sync.WaitGroup
	wg.Add(1)
	closed := make(chan struct{})
	w.closed = closed
	go func() {
		defer wg.Done()
		<-ctx.Done()
		close(closed)
	}()
	return &wg, nil
}

func (w *tSlowSender) Send(address string, value, feeRate uint64) (asset.Coin, error) {
	w.sending <- struct{}{}
	<-w.finish
	return w.TXCWallet.Send(address, value, feeRate)
}

func tSlowSendRig(t *testing.T, wait time.Duration) (*testRig, *xcWallet, *tSlowSender) {
	t.Helper()
	rig := newTestRig()
	t.Cleanup(rig.shutdown)
	was := sendWait
	sendWait = wait
	t.Cleanup(func() { sendWait = was })
	wallet, tWallet := newTWallet(tUTXOAssetA.ID)
	tWallet.sendCoin = &tCoin{id: encode.RandomBytes(36)}
	w := &tSlowSender{TXCWallet: tWallet, sending: make(chan struct{}, 2), finish: make(chan struct{})}
	wallet.Wallet, wallet.connector, wallet.hookedUp = w, dex.NewConnectionMaster(w), false
	rig.core.wallets[tUTXOAssetA.ID] = wallet
	if err := wallet.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wallet.Disconnect)
	return rig, wallet, w
}

func tDone(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		t.Fatalf("timeout: %s", what)
	}
}

func tGo(f func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	return done
}

// TestDisconnectWaitsForSend checks that a wallet is not closed in the middle of
// a send, that no send begins once the close has, and that the wallet sends again
// after it is connected again.
func TestDisconnectWaitsForSend(t *testing.T) {
	rig, wallet, w := tSlowSendRig(t, time.Minute)
	send := func() error {
		_, err := rig.core.Send(tPW, tUTXOAssetA.ID, 1e8, "addr", false)
		return err
	}
	var sendErr error
	sent := tGo(func() { sendErr = send() })
	tDone(t, w.sending, "the send does not begin")
	walletClosed := w.closed
	disconnected := tGo(wallet.Disconnect)
	for { // until the close has begun
		select {
		case <-walletClosed:
			close(w.finish)
			t.Fatal("the wallet was closed at once")
		default:
		}
		wallet.mtx.RLock()
		closing := wallet.closing
		wallet.mtx.RUnlock()
		if closing {
			break
		}
		time.Sleep(time.Millisecond)
	}
	refused := make(chan error, 1)
	go func() { refused <- send() }()
	select {
	case err := <-refused:
		if !errors.Is(err, asset.ErrConnectionDown) {
			t.Fatalf("a send while the wallet closes: error %v", err)
		}
	case <-w.sending:
		for range 2 { // one after the other: they share the fake wallet
			w.finish <- struct{}{}
			select {
			case <-sent:
			case <-refused:
			}
		}
		t.Fatal("a send begins while the wallet closes")
	}
	select {
	case <-walletClosed:
		t.Fatal("the wallet was closed in the middle of a send")
	case <-time.After(50 * time.Millisecond):
	}
	close(w.finish)
	tDone(t, sent, "the send does not end")
	tDone(t, disconnected, "Disconnect does not end")
	tDone(t, walletClosed, "the wallet is not closed")
	if sendErr != nil {
		t.Fatalf("send error: %v", sendErr)
	}
	if err := wallet.Connect(); err != nil {
		t.Fatal(err)
	}
	if err := send(); err != nil {
		t.Fatalf("a send after the wallet is connected again: %v", err)
	}
	rig.shutdown()
	tDone(t, tGo(rig.core.wg.Wait), "a send that has ended holds the stop")
}

// TestDisconnectWaitsForSends checks that the close of a wallet waits for each of
// two sends.
func TestDisconnectWaitsForSends(t *testing.T) {
	_, wallet, w := tSlowSendRig(t, time.Minute)
	release, err := wallet.holdOpen()
	if err != nil {
		t.Fatal(err)
	}
	releaseLast, err := wallet.holdOpen()
	if err != nil {
		t.Fatal(err)
	}
	walletClosed := w.closed
	disconnected := tGo(wallet.Disconnect)
	releaseLast()
	select {
	case <-walletClosed:
		t.Fatal("closed in the middle of the first send")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	tDone(t, disconnected, "Disconnect does not end")
	tDone(t, walletClosed, "the wallet is not closed")
}

// TestSendSubtractUnsupported checks that nothing is sent when the fee is to come out
// of the amount and the wallet cannot do that.
func TestSendSubtractUnsupported(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	wallet, tWallet := newTWallet(tUTXOAssetA.ID)
	tWallet.sendCoin = &tCoin{id: encode.RandomBytes(36)}
	wallet.Wallet = struct{ asset.Wallet }{tWallet} // no Withdraw
	rig.core.wallets[tUTXOAssetA.ID] = wallet
	if coin, err := rig.core.Send(tPW, tUTXOAssetA.ID, 1e8, "addr", true); err == nil {
		t.Fatalf("sent %v", coin)
	}
	if _, err := rig.core.Send(tPW, tUTXOAssetA.ID, 1e8, "addr", false); err != nil {
		t.Fatalf("a send with the fee on top: %v", err)
	}
}

// TestHungSend checks that a send that never ends holds up neither the close of
// its wallet nor the stop of core for more than sendWait.
func TestHungSend(t *testing.T) {
	if sendWait < 5*time.Second || sendWait > 30*time.Second {
		t.Errorf("a stop waits %v for a send", sendWait)
	}
	for _, stop := range []bool{false, true} {
		rig, wallet, w := tSlowSendRig(t, 100*time.Millisecond)
		sent := tGo(func() { rig.core.Send(tPW, tUTXOAssetA.ID, 1e8, "addr", false) })
		tDone(t, w.sending, "the send does not begin")
		start := time.Now()
		if stop {
			ended := tGo(rig.core.wg.Wait) // as Run does, see holdStop
			select {
			case <-ended:
				t.Fatal("a send does not hold the stop")
			case <-time.After(2 * sendWait):
			}
			start = time.Now()
			rig.shutdown()
			tDone(t, ended, "the stop waits for a hung send")
			closing := time.Now()
			wallet.Disconnect() // as Run does next
			if waited := time.Since(closing); waited >= sendWait {
				t.Fatalf("the stop waits for %v more to close the wallet", waited)
			}
		} else {
			tDone(t, tGo(wallet.Disconnect), "Disconnect waits for a hung send")
		}
		if waited := time.Since(start); waited < sendWait {
			t.Fatalf("stop %t: waited %v only", stop, waited)
		}
		close(w.finish)
		tDone(t, sent, "the send does not end")
	}
}

// TestSendMaybeSent checks what the user is told of a send that may have gone
// out: to look the transaction up before sending again.
func TestSendMaybeSent(t *testing.T) {
	rig := newTestRig()
	defer rig.shutdown()
	wallet, tWallet := newTWallet(tUTXOAssetA.ID)
	rig.core.wallets[tUTXOAssetA.ID] = wallet
	tWallet.sendCoin = &tCoin{id: encode.RandomBytes(36)}
	const txID = "c0ffee"
	for _, maybe := range []bool{true, false} {
		tWallet.sendErr = tErr
		wantTopic := TopicSendError
		if maybe {
			tWallet.sendErr = &asset.TxMaybeSentError{TxID: txID, Err: tErr}
			wantTopic = TopicSendUnclear
		}
		feed := rig.core.NotificationFeed()
		_, err := rig.core.Send(tPW, tUTXOAssetA.ID, 1e8, "addr", false)
		var sentErr *asset.TxMaybeSentError
		if !errors.Is(err, tErr) || errors.Is(err, asset.ErrTxMaybeSent) != maybe ||
			errors.As(err, &sentErr) != maybe || maybe && sentErr.TxID != txID {
			t.Fatalf("maybe sent %t: error %v", maybe, err)
		}
		found, balance := false, false
		for more := true; more; {
			select {
			case note := <-feed.C:
				balance = balance || note.Type() == NoteTypeBalance
				if note.Type() != NoteTypeSend {
					continue
				}
				found = true
				if note.Topic() != wantTopic || note.Severity() != db.ErrorLevel ||
					maybe && !strings.Contains(note.Details(), "transaction "+txID) {
					t.Fatalf("maybe sent %t: note %s: %s", maybe, note.Topic(), note.Details())
				}
			default:
				more = false
			}
		}
		feed.ReturnFeed()
		if !found || balance != maybe {
			t.Fatalf("maybe sent %t: note %t, balance %t", maybe, found, balance)
		}
	}
}
