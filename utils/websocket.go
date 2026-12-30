package utils

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const readIdle = 60 * time.Second

type WebSocketWrap struct {
	WorkerID    int
	WorkerRoute string
	RayID       string // Upgrade response ID, preserved across preconnect handoff.
	wsConn      *websocket.Conn
	stopPing    chan struct{}
	once        sync.Once
	writeMu     sync.Mutex
	wake        chan struct{}
	pending     atomic.Int64
	received    int64
	// Only the read pump (including Gorilla's Pong callback) touches these.
	idle        time.Duration
	nextRefresh time.Time
}

func NewWebSocketWrap(c *websocket.Conn) *WebSocketWrap {
	c.SetReadLimit(32 << 20)
	w := &WebSocketWrap{wsConn: c, stopPing: make(chan struct{})}
	c.SetPongHandler(func(string) error { return w.refreshReadDeadline() })
	return w
}

func (w *WebSocketWrap) Close() error { return w.shutdown(false) }

// CloseNormal is only for clean relay EOF. A stalled peer must not prevent
// cancellation or leave the other pump blocked indefinitely.
func (w *WebSocketWrap) CloseNormal() error { return w.shutdown(true) }

func (w *WebSocketWrap) shutdown(normal bool) (err error) {
	w.once.Do(func() {
		close(w.stopPing)
		if normal {
			_ = w.wsConn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(100*time.Millisecond))
		}
		err = w.wsConn.Close()
	})
	return
}

func (w *WebSocketWrap) KeepAlive() {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-w.stopPing:
			return
		case <-ticker.C:
			if w.wsConn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
				w.Close()
				return
			}
		}
	}
}

// Flow control is enabled only when the peer echoes X-Ew-Flow: 1.
// The read pump grants upload credit and acknowledges delivered downloads.
const window = 4 << 20

func (w *WebSocketWrap) EnableFlow() { w.wake = make(chan struct{}, 1) }
func (w *WebSocketWrap) send(typ int, b []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	w.wsConn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	return w.wsConn.WriteMessage(typ, b)
}
func (w *WebSocketWrap) Delivered(n int64) error {
	if w.wake == nil {
		return nil
	}
	w.received += n
	if w.received < window/8 {
		return nil
	}
	msg := "ACK:" + strconv.FormatInt(w.received, 10)
	w.received = 0
	return w.send(websocket.TextMessage, []byte(msg))
}
func (w *WebSocketWrap) Credit(msg string) error {
	if w.wake == nil || !strings.HasPrefix(msg, "ACK:") {
		return fmt.Errorf("Worker: %s", msg)
	}
	n, err := strconv.ParseInt(msg[4:], 10, 64)
	if err != nil || n <= 0 || n > w.pending.Load() {
		return errors.New("invalid ACK")
	}
	w.pending.Add(-n)
	select {
	case w.wake <- struct{}{}:
	default:
	}
	return nil
}
func (w *WebSocketWrap) reserve(n int64) error {
	if w.wake == nil {
		return nil
	}
	for w.pending.Load()+n > window {
		select {
		case <-w.stopPing:
			return io.ErrClosedPipe
		case <-time.After(30 * time.Second):
			return errors.New("upload credit timeout")
		case <-w.wake:
		}
	}
	w.pending.Add(n)
	return nil
}

func (w *WebSocketWrap) Write(b []byte) (int, error) {
	total := 0
	for len(b) > 0 {
		n := min(len(b), 32<<10)
		if err := w.reserve(int64(n)); err != nil {
			return total, err
		}
		if err := w.send(websocket.BinaryMessage, b[:n]); err != nil {
			return total, err
		}
		b = b[n:]
		total += n
	}
	return total, nil
}

func (w *WebSocketWrap) NextReader() (int, io.Reader, error) {
	typ, r, err := w.wsConn.NextReader()
	if err == nil {
		err = w.refreshReadDeadline()
	}
	return typ, r, err
}

// A data frame or Pong proves the peer is still sending. Rate-limit timer
// updates on busy downloads and leave the CONNECT timeout untouched.
func (w *WebSocketWrap) refreshReadDeadline() error {
	if w.idle == 0 {
		return nil
	}
	now := time.Now()
	if now.Before(w.nextRefresh) {
		return nil
	}
	w.nextRefresh = now.Add(w.idle / 12)
	return w.wsConn.SetReadDeadline(now.Add(w.idle))
}

func (w *WebSocketWrap) Connect(target string, mode int) error {
	msg := "CONNECT:" + target + "|"
	if mode == ModeSOCKS5 {
		msg += "base64:"
	}
	deadline := time.Now().Add(10 * time.Second)
	w.wsConn.SetWriteDeadline(deadline)
	w.wsConn.SetReadDeadline(deadline)
	if err := w.wsConn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
		return err
	}
	typ, r, err := w.NextReader()
	if err != nil {
		return err
	}
	if typ != websocket.TextMessage {
		return errors.New("缺少 CONNECTED")
	}
	data, err := io.ReadAll(io.LimitReader(r, 4096))
	if err != nil {
		return err
	}
	response := string(data)
	if strings.HasPrefix(response, "ERROR:") {
		return errors.New(response)
	}
	switch response {
	case "CONNECTED":
		w.WorkerRoute = "unknown"
	case "CONNECTED:origin", "CONNECTED:fallback", "CONNECTED:fallback-retry":
		w.WorkerRoute = strings.TrimPrefix(response, "CONNECTED:")
	default:
		return fmt.Errorf("意外响应: %s", response)
	}
	w.idle = readIdle
	return w.refreshReadDeadline()
}
