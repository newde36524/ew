package worker

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/newde36524/ew/utils"
	"github.com/newde36524/ew/utils/log"
)

// A generation is immutable once published. Active connections keep their old config.
type Ech struct {
	dial      utils.DialFunc
	bootstrap *http.Client
	mu        sync.Mutex
	refreshMu sync.Mutex
	lookup    func(context.Context) ([]byte, time.Duration, error)
	list      []byte
	ttl       time.Duration
	configs   map[string]*tls.Config
	clients   map[string]*http.Client
	dnsSlots  chan struct{}
}

func NewEch(dnsServer, echDomain string) *Ech {
	return NewEchWithDialer(dnsServer, echDomain, nil)
}

func NewEchWithDialer(dnsServer, echDomain string, dial utils.DialFunc) *Ech {
	var client *http.Client
	if dial != nil {
		client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: dial, ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second}}
	}
	return &Ech{dial: dial, bootstrap: client, lookup: func(ctx context.Context) ([]byte, time.Duration, error) {
		return utils.LookupECH(ctx, echDomain, dnsServer, client)
	}, dnsSlots: make(chan struct{}, 64)}
}

func (e *Ech) refresh(ctx context.Context, initial bool) error {
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	if initial {
		e.mu.Lock()
		ready := len(e.list) > 0
		e.mu.Unlock()
		if ready {
			return nil
		}
	}
	raw, ttl, err := e.lookup(ctx)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return errors.New("未找到 ECH 参数")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ttl = max(time.Minute, min(ttl, time.Hour))
	if bytes.Equal(raw, e.list) {
		return nil
	}
	for _, c := range e.clients {
		c.CloseIdleConnections()
	}
	e.list = raw
	e.configs = make(map[string]*tls.Config)
	e.clients = make(map[string]*http.Client)
	return nil
}

func (e *Ech) GetECHList() ([]byte, error) {
	if err := e.refresh(context.Background(), true); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return bytes.Clone(e.list), nil
}

func (e *Ech) refreshLoop(ctx context.Context) {
	e.mu.Lock()
	delay := e.ttl
	e.mu.Unlock()
	retry := time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if err := e.refresh(ctx, false); err != nil {
			log.Printf("ECH 刷新失败，保留旧配置: %v", err)
			delay = retry
			retry = min(retry*2, 15*time.Minute)
		} else {
			retry = time.Minute
			e.mu.Lock()
			delay = e.ttl
			e.mu.Unlock()
		}
	}
}

func (e *Ech) tlsConfig(host string) *tls.Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.configLocked(host)
}

func (e *Ech) configLocked(host string) *tls.Config {
	if c := e.configs[host]; c != nil {
		return c
	}
	c := &tls.Config{
		MinVersion:                     tls.VersionTLS13,
		ServerName:                     host,
		EncryptedClientHelloConfigList: e.list,
		ClientSessionCache:             tls.NewLRUClientSessionCache(64),
	}
	e.configs[host] = c
	return c
}

func (e *Ech) closeIdle() {
	if e.bootstrap != nil {
		e.bootstrap.CloseIdleConnections()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.clients {
		c.CloseIdleConnections()
	}
}
