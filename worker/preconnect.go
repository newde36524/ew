package worker

import (
	"context"
	"sync"
	"time"

	"github.com/newde36524/ew/utils"
	"github.com/newde36524/ew/utils/log"
)

// Each producer owns at most one unused WebSocket. A handoff transfers
// ownership to exactly one tunnel. Never share or replay application data.
type warmPool struct {
	ready  chan *utils.WebSocketWrap
	demand chan struct{}
}

func (p *ProxyServer) startPool(ctx context.Context, wg *sync.WaitGroup, n int) *warmPool {
	pool := &warmPool{ready: make(chan *utils.WebSocketWrap), demand: make(chan struct{})}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dialer := NewProxyClient(nil, "preconnect", p.clientConfig, p.IPLoader, p.Ech)
			dialer.ctx = ctx
			pool.produce(ctx, dialer.dialWebSocketWithECH, 20*time.Second)
		}()
	}
	return pool
}

func (pool *warmPool) produce(ctx context.Context, dial func() (*utils.WebSocketWrap, error), ttl time.Duration) {
	for ctx.Err() == nil {
		ws, err := dial()
		if err == nil {
			select {
			case pool.ready <- ws:
				continue
			case <-ctx.Done():
				ws.Close()
				return
			case <-time.After(ttl):
				ws.Close()
			}
		} else {
			log.Printf("[预连接] %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
		// No periodic reconnects while idle. The next real request wakes us.
		select {
		case <-ctx.Done():
			return
		case <-pool.demand:
		}
	}
}

func (p *ProxyClient) acquire() (*utils.WebSocketWrap, bool, error) {
	if pool := p.pool; pool != nil {
		select {
		case ws := <-pool.ready:
			return ws, true, nil
		default:
		}
		select {
		case pool.demand <- struct{}{}:
		default:
		}
	}
	ws, err := p.dialWebSocketWithECH()
	return ws, false, err
}
