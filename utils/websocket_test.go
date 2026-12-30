package utils

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCredit(t *testing.T) {
	w := &WebSocketWrap{stopPing: make(chan struct{})}
	w.EnableFlow()
	if err := w.reserve(window); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{"ACK:-1", "ACK:0", "ACK:4194305", "ERROR:oops"} {
		if w.Credit(msg) == nil {
			t.Fatal(msg)
		}
	}
	done := make(chan error, 1)
	go func() { done <- w.reserve(1) }()
	if err := w.Credit("ACK:1"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	close(w.stopPing)
	if !errors.Is(w.reserve(1), io.ErrClosedPipe) {
		t.Fatal("blocked after close")
	}
}

func TestECHRecordTTL(t *testing.T) {
	q := buildDNSQuery("example.org", 65)
	q[7] = 1
	response := append(q, 0xc0, 12, 0, 65, 0, 1, 0, 0, 1, 44, 0, 10, 0, 1, 0, 0, 5, 0, 3, 1, 2, 3)
	b, ttl, err := parseDNSResponse(response)
	if err != nil || ttl != 5*time.Minute || !bytes.Equal(b, []byte{1, 2, 3}) {
		t.Fatal(b, ttl, err)
	}
	for n := range response {
		b, _, _ := parseDNSResponse(response[:n])
		if len(b) != 0 {
			t.Fatal("truncated record")
		}
	}
}

func TestDownloadWithoutPongThenIdle(t *testing.T) {
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		for range 8 {
			time.Sleep(50 * time.Millisecond)
			if c.WriteMessage(websocket.BinaryMessage, []byte("data")) != nil {
				return
			}
		}
		<-stop
	}))
	defer server.Close()
	defer close(stop)
	c, _, err := websocket.DefaultDialer.Dial("ws://"+server.Listener.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	w := NewWebSocketWrap(c)
	defer w.Close()
	w.idle = 250 * time.Millisecond
	if err := w.refreshReadDeadline(); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		_, r, err := w.NextReader()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.Copy(io.Discard, r); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err = w.NextReader()
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("idle deadline: %v", err)
	}
}

func TestNormalCloseSendsControl(t *testing.T) {
	got := make(chan error, 1)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			got <- err
			return
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _, err = c.ReadMessage()
		got <- err
	}))
	defer s.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws://"+s.Listener.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ws := NewWebSocketWrap(c)
	ws.CloseNormal()
	ws.Close()
	if err := <-got; !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("expected 1000: %v", err)
	}
}

func TestWorkerRouteReply(t *testing.T) {
	for _, tc := range []struct{ msg, want string }{
		{"CONNECTED", "unknown"}, {"CONNECTED:origin", "origin"},
		{"CONNECTED:fallback", "fallback"}, {"CONNECTED:fallback-retry", "fallback-retry"},
		{"CONNECTED:invalid", ""}, {"ERROR:failed", ""},
	} {
		t.Run(tc.msg, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				c.SetReadDeadline(time.Now().Add(2 * time.Second))
				if _, _, err = c.ReadMessage(); err != nil {
					t.Error(err)
					return
				}
				if err = c.WriteMessage(websocket.TextMessage, []byte(tc.msg)); err != nil {
					t.Error(err)
				}
			}))
			defer s.Close()
			c, _, err := websocket.DefaultDialer.Dial("ws://"+s.Listener.Addr().String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			ws := NewWebSocketWrap(c)
			defer ws.Close()
			err = ws.Connect("example.org:443", ModeSOCKS5)
			if (err == nil) != (tc.want != "") || ws.WorkerRoute != tc.want {
				t.Fatalf("route=%q err=%v", ws.WorkerRoute, err)
			}
		})
	}
}
