package worker

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/newde36524/ew/utils/log"
)

type ProxyServer struct {
	pool         *warmPool
	listenAddr   string
	clientConfig *ProxyClientConfig
	IPLoader     *IPLoader
	Ech          *Ech
}

type ProxyClientConfig struct {
	workers        *endpointPool
	Preconnect     int
	WSReceiveBytes int
	NoFallback     bool
	ServerAddr     string
	ServerIP       string
	Token          string
	MaxConnections int
	Timings        bool
}

func NewProxyServer(listenAddr string, clientConfig *ProxyClientConfig, ipLoader *IPLoader, ech *Ech) *ProxyServer {
	return &ProxyServer{
		listenAddr:   listenAddr,
		clientConfig: clientConfig,
		IPLoader:     ipLoader,
		Ech:          ech,
	}
}

func (p *ProxyServer) Listen() (net.Listener, error) {
	if _, err := p.Ech.GetECHList(); err != nil {
		return nil, err
	}
	p.IPLoader.LoadWithRoutingMode()
	return net.Listen("tcp", p.listenAddr)
}

func (p *ProxyServer) Run() error {
	l, err := p.Listen()
	if err != nil {
		return err
	}
	return p.Serve(context.Background(), l)
}

func (p *ProxyServer) Serve(ctx context.Context, l net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); l.Close(); wg.Wait(); p.Ech.closeIdle() }()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	wg.Add(1)
	go func() { defer wg.Done(); p.Ech.refreshLoop(ctx) }()
	if n := p.clientConfig.Preconnect; n > 0 && p.IPLoader.routingMode != None {
		p.pool = p.startPool(ctx, &wg, min(n, 4))
	}
	var slots chan struct{}
	if n := p.clientConfig.MaxConnections; n > 0 {
		slots = make(chan struct{}, n)
	}
	log.Printf("[启动] 监听 %s", l.Addr())
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			if ne, ok := err.(net.Error); !ok || !ne.Temporary() {
				return err
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Second):
				continue
			}
		}
		if slots != nil {
			select {
			case slots <- struct{}{}:
			default:
				conn.Close()
				continue
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if slots != nil {
				defer func() { <-slots }()
			}
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			p.handleConnection(ctx, conn)
		}()
	}
}

func (p *ProxyServer) handleConnection(ctx context.Context, conn net.Conn) {
	defer conn.Close() //nolint:errcheck

	proxyClient := NewProxyClient(conn, conn.RemoteAddr().String(), p.clientConfig, p.IPLoader, p.Ech)

	proxyClient.ctx = ctx
	proxyClient.pool = p.pool
	// 使用 switch 判断协议类型
	firstByte := proxyClient.ReadFirstByte()
	switch firstByte {
	case 0x05:
		// SOCKS5 协议
		proxyClient.handleSOCKS5()
	case 'C', 'G', 'P', 'H', 'D', 'O', 'T':
		// HTTP 协议 (CONNECT, GET, POST, HEAD, DELETE, OPTIONS, TRACE, PUT, PATCH)
		proxyClient.handleHTTP(firstByte)
	default:
		log.Printf("[代理] %s 未知协议: 0x%02x", proxyClient.ClientAddr(), firstByte)
	}
}
