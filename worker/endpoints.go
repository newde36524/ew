package worker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/newde36524/ew/utils"
	"github.com/newde36524/ew/utils/log"
)

type endpoint struct {
	addr     string
	latency  time.Duration
	credit   float64
	failures int
	until    time.Time
	probing  bool
}
type endpointPool struct {
	mu    sync.Mutex
	nodes []endpoint
}

// ConfigureWorkers is called once before serving. Only explicitly supplied
// endpoints may receive this client's authentication header.
func (c *ProxyClientConfig) ConfigureWorkers(list string) error {
	if list == "" {
		return nil
	}
	var nodes []endpoint
	seen := map[string]bool{}
	for _, addr := range strings.Split(list, ",") {
		addr = strings.TrimSpace(addr)
		h, port, _, e := utils.ParseServerAddr(addr)
		n, err := strconv.Atoi(port)
		key := strings.ToLower(h) + ":" + port
		if e != nil || err != nil || n < 1 || n > 65535 || h == "" || strings.ContainsAny(h, "@?# \\") || seen[key] {
			return errors.New("workers 地址无效或重复")
		}
		seen[key] = true
		nodes = append(nodes, endpoint{addr: addr, latency: 500 * time.Millisecond})
	}
	if len(nodes) < 2 || len(nodes) > 3 {
		return errors.New("workers 需要 2 至 3 个地址")
	}
	c.ServerAddr = nodes[0].addr
	c.workers = &endpointPool{nodes: nodes}
	return nil
}

// Smooth weighted round robin. A real upgrade doubles as the half-open probe.
func (s *endpointPool) pick(skip int, now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	best := -1
	total := 0.0
	for i := range s.nodes {
		n := &s.nodes[i]
		if skip&(1<<i) != 0 || n.probing || now.Before(n.until) {
			continue
		}
		if n.failures > 0 {
			n.probing = true
			return i
		}
	}
	for i := range s.nodes {
		n := &s.nodes[i]
		if skip&(1<<i) != 0 || n.failures > 0 {
			continue
		}
		weight := 1 / float64(max(100*time.Millisecond, min(2*time.Second, n.latency)))
		total += weight
		n.credit += weight
		if best < 0 || n.credit > s.nodes[best].credit {
			best = i
		}
	}
	if best >= 0 {
		s.nodes[best].credit -= total
	}
	return best
}
func (s *endpointPool) record(i int, d time.Duration, err error, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := &s.nodes[i]
	n.probing = false
	if err != nil {
		n.failures = min(n.failures+1, 5)
		n.until = now.Add(2 * time.Second << (n.failures - 1))
		n.credit = 0
	} else {
		n.failures = 0
		n.until = time.Time{}
		n.latency = (3*n.latency + d) / 4
	}
}
func (p *ProxyClient) dialWorker(ctx context.Context, skip int) (*utils.WebSocketWrap, int, error) {
	s := p.clientConfig.workers
	i := s.pick(skip, time.Now())
	if i < 0 {
		return nil, -1, errors.New("Worker 暂无健康入口")
	}
	start := time.Now()
	child := *p
	child.ctx = ctx
	ws, e := child.dialAddress(s.nodes[i].addr)
	if ctx.Err() != nil {
		s.mu.Lock()
		s.nodes[i].probing = false
		s.mu.Unlock()
	} else {
		s.record(i, time.Since(start), e, time.Now())
	}
	if p.clientConfig.Timings {
		log.Printf("[入口] %s worker=%d upgrade=%s ok=%t", p.clientAddr, i+1, time.Since(start), e == nil)
	}
	if ws != nil {
		ws.WorkerID = i + 1
	}
	return ws, i, e
}
func (p *ProxyClient) connectPool(target string, mode int) (*utils.WebSocketWrap, error) {
	ctx, cancel := context.WithTimeout(p.ctx, 15*time.Second)
	defer cancel()
	s := p.clientConfig.workers
	var last error
	skip := 0
	for k := 0; k < len(s.nodes) && ctx.Err() == nil; k++ {
		if k > 0 && p.clientConfig.Timings {
			log.Printf("[建连重试] %s 已尝试=%b 原因=%v", p.clientAddr, skip, last)
		}
		var ws *utils.WebSocketWrap
		if k == 0 && p.pool != nil {
			select {
			case ws = <-p.pool.ready:
				s.mu.Lock()
				unhealthy := s.nodes[ws.WorkerID-1].failures > 0
				s.mu.Unlock()
				if unhealthy {
					ws.Close()
					ws = nil
				}
			default:
				select {
				case p.pool.demand <- struct{}{}:
				default:
				}
			}
		}
		var i int
		if ws == nil {
			var e error
			ws, i, e = p.dialWorker(ctx, skip)
			if i < 0 {
				if last != nil {
					return nil, last
				}
				return nil, e
			}
			skip |= 1 << i
			if e != nil {
				last = e
				continue
			}
		} else {
			i = ws.WorkerID - 1
			skip |= 1 << i
			p.timing("preconnect-hit", time.Now())
		}
		child := *p
		child.ctx = ctx
		start := time.Now()
		e := child.openTarget(ws, target, mode)
		p.timing("worker-connect "+target, start)
		if e == nil {
			return ws, nil
		}
		ws.Close()
		if strings.HasPrefix(e.Error(), "ERROR:") {
			return nil, e
		}
		if ctx.Err() == nil {
			s.record(i, 0, e, time.Now())
		}
		last = e
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("Worker 建连失败: %w", last)
}
