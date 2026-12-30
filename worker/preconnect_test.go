package worker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/newde36524/ew/utils"
)

func TestWarmHandoffAndExpiry(t *testing.T) {
	accepted := make(chan struct{}, 4)
	closed := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(4 * time.Second))
		accepted <- struct{}{}
		_, _, err = c.ReadMessage()
		if err == nil {
			t.Error("preconnect sent application data")
		}
		closed <- struct{}{}
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := &warmPool{ready: make(chan *utils.WebSocketWrap), demand: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		pool.produce(ctx, func() (*utils.WebSocketWrap, error) {
			c, _, err := websocket.DefaultDialer.DialContext(ctx, "ws://"+srv.Listener.Addr().String(), nil)
			if err != nil {
				return nil, err
			}
			return utils.NewWebSocketWrap(c), nil
		}, 250*time.Millisecond)
	}()
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timeout")
		}
	}
	wait(accepted)
	var first *utils.WebSocketWrap
	select {
	case first = <-pool.ready:
	case <-time.After(time.Second):
		t.Fatal("no handoff")
	}
	wait(accepted)
	wait(closed) // Unclaimed replacement must expire without a periodic refill.
	select {
	case <-accepted:
		t.Fatal("idle reconnect")
	case pool.demand <- struct{}{}:
	case <-time.After(time.Second):
		t.Fatal("no producer")
	}
	wait(accepted)
	cancel()
	wait(done)
	wait(closed)
	if _, err := first.Write(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
		t.Fatal("ownership lost")
	default:
	}
	first.Close()
	wait(closed)
}

func TestWarmCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pool := &warmPool{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		pool.produce(ctx, func() (*utils.WebSocketWrap, error) { return nil, io.EOF }, time.Second)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("blocked on shutdown")
	}
}
