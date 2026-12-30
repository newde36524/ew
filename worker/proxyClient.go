package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/newde36524/ew/utils"
	"github.com/newde36524/ew/utils/log"
)

var wsPool sync.Pool
var (
	headerBlacklist = map[string]bool{
		"proxy-connection":    true,
		"proxy-authorization": true,
		"user-agent":          true,
	}
	// 使用 sync.Pool 复用缓冲区
	bufferPool = sync.Pool{
		New: func() any {
			return new([32 * 1024]byte)
		},
	}
)

type ProxyClient struct {
	pool         *warmPool
	Conn         net.Conn
	ctx          context.Context
	reader       io.Reader
	request      *http.Request
	clientAddr   string
	clientConfig *ProxyClientConfig
	IPLoader     *IPLoader
	Ech          *Ech
}

func NewProxyClient(conn net.Conn, clientAddr string, config *ProxyClientConfig, ipLoader *IPLoader, ech *Ech) *ProxyClient {
	return &ProxyClient{
		Conn:         conn,
		clientConfig: config,
		IPLoader:     ipLoader,
		Ech:          ech,
		clientAddr:   clientAddr,
		ctx:          context.Background(),
		reader:       conn,
	}
}

func (p *ProxyClient) ClientAddr() string {
	return p.clientAddr
}

func (p *ProxyClient) ReadFirstByte() byte {
	p.Conn.SetDeadline(time.Now().Add(30 * time.Second))
	// 读取第一个字节判断协议
	buf := make([]byte, 1)
	n, err := p.Conn.Read(buf)
	if err != nil || n == 0 {
		return 0
	}
	p.Conn.SetDeadline(time.Now().Add(10 * time.Second))
	return buf[0]
}

func (p *ProxyClient) handleHTTP(firstByte byte) {
	// 将第一个字节放回缓冲区
	reader := bufio.NewReader(io.MultiReader(
		bytes.NewReader([]byte{firstByte}),
		p.Conn,
	))
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	if len(req.Host) == 0 {
		p.Conn.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n")) //nolint:errcheck
		return
	}
	for key := range req.Header {
		if headerBlacklist[strings.ToLower(key)] {
			req.Header.Del(key)
		}
	}

	p.reader = reader
	method := req.Method
	requestURL := strings.TrimPrefix(req.URL.String(), "//")

	switch method {
	case http.MethodConnect:
		// HTTPS 隧道代理 - 需要发送 200 响应
		// log.Printf("[HTTP-CONNECT] %s -> %s", p.clientAddr, requestURL)
		if err := p.handleTunnel(requestURL, utils.ModeHTTPConnect, http.MethodConnect); err != nil {
			if !utils.IsNormalCloseError(err) {
				log.Printf("[HTTP-CONNECT] %s 代理失败: %v", p.clientAddr, err)
			}
		}

	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead, http.MethodOptions, http.MethodPatch, http.MethodTrace:
		// HTTP 代理 - 直接转发，不发送 200 响应
		// log.Printf("[HTTP-%s] %s -> %s", method, p.clientAddr, requestURL)

		target := req.Host
		// 添加默认端口
		if _, _, err := net.SplitHostPort(target); err != nil {
			target = net.JoinHostPort(strings.Trim(target, "[]"), "80")
		}

		p.request = req
		if err := p.handleTunnel(target, utils.ModeHTTPProxy, method); err != nil {
			if !utils.IsNormalCloseError(err) {
				log.Printf("[%s] %s 代理失败: %v", method, p.clientAddr, err)
			}
		}

	default:
		log.Printf("[HTTP] %s 不支持的方法: %s", p.clientAddr, method)
		p.Conn.Write([]byte("HTTP/1.1 405 Method Not Allowed\r\n\r\n")) //nolint:errcheck
	}
}

type timedWriter struct{ conn net.Conn }

func (w timedWriter) Write(b []byte) (int, error) {
	w.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	return w.conn.Write(b)
}

func (p *ProxyClient) timing(stage string, start time.Time) {
	if p.clientConfig.Timings {
		log.Printf("[耗时] %s %s %s", p.clientAddr, stage, time.Since(start))
	}
}

// Only transport failures before CONNECTED are retryable. No client payload
// has been forwarded here. In particular, never replay a live tunnel.
func setupInterrupted(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		websocket.IsCloseError(err, websocket.CloseAbnormalClosure)
}

func (p *ProxyClient) handleTunnel(target string, mode int, method string) error {
	p.Conn.SetDeadline(time.Time{})
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		host = strings.Trim(target, "[]")
		target = net.JoinHostPort(host, "443")
	}
	start := time.Now()
	direct := p.IPLoader.route(p.ctx, host)
	p.timing("route", start)
	var up io.Writer
	var dst io.Writer = timedWriter{p.Conn}
	var down func() error
	var remote io.Closer
	var heartbeatDone chan struct{}
	if direct {
		start = time.Now()
		c, e := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(p.ctx, "tcp", target)
		p.timing("direct", start)
		if e != nil {
			p.fail(mode)
			return e
		}
		stop := context.AfterFunc(p.ctx, func() { c.Close() })
		defer stop()
		remote = c
		up = timedWriter{c}
		down = func() error { return pump(dst, c) }
	} else {
		var ws *utils.WebSocketWrap
		if p.clientConfig.workers != nil {
			var e error
			ws, e = p.connectPool(target, mode)
			if e != nil {
				p.fail(mode)
				return e
			}
			stop := context.AfterFunc(p.ctx, func() { ws.Close() })
			defer stop()
		} else {
			start = time.Now()
			var warm bool
			var e error
			ws, warm, e = p.acquire()
			retried := false
			if e != nil && p.ctx.Err() == nil && setupInterrupted(e) {
				retried = true
				if p.clientConfig.Timings {
					log.Printf("[建连重试] %s upgrade %v", p.clientAddr, e)
				}
				ws, e = p.dialWebSocketWithECH()
			}
			if warm {
				p.timing("preconnect-hit", start)
			} else {
				p.timing("websocket", start)
			}
			if e != nil {
				p.fail(mode)
				return e
			}
			start = time.Now()
			e = p.openTarget(ws, target, mode)
			if e != nil && !retried && p.ctx.Err() == nil && (setupInterrupted(e) || (warm && !strings.HasPrefix(e.Error(), "ERROR:"))) {
				if p.clientConfig.Timings {
					log.Printf("[建连重试] %s connect ray=%s %v", p.clientAddr, ws.RayID, e)
				}
				// No success response or application bytes have been sent yet.
				ws.Close()
				ws, e = p.dialWebSocketWithECH()
				if e != nil {
					p.fail(mode)
					return e
				}
				e = p.openTarget(ws, target, mode)
			}
			stop := context.AfterFunc(p.ctx, func() { ws.Close() })
			defer stop()
			p.timing("worker-connect "+target, start)
			if e != nil {
				ws.Close()
				p.fail(mode)
				return e
			}
		}
		remote = ws
		up = ws
		down = func() error { return receive(ws, dst) }
		heartbeatDone = make(chan struct{})
		go func() { defer close(heartbeatDone); ws.KeepAlive() }()
	}
	defer func() {
		remote.Close()
		if heartbeatDone != nil {
			<-heartbeatDone
		}
	}()
	p.Conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := utils.SendSuccessResponse(p.Conn, mode); err != nil {
		return err
	}
	p.Conn.SetWriteDeadline(time.Time{})
	log.Printf("[分流][%s] %s -> %s direct=%t", method, p.clientAddr, target, direct)
	var upload, download *meter
	started := time.Now()
	if p.clientConfig.Timings {
		upload = &meter{writer: up}
		download = &meter{writer: dst, client: p.clientAddr, target: target, last: started}
		up, dst = upload, download
	}
	result := relay(p.Conn, remote, func() error {
		if p.request != nil {
			if err := p.request.Write(up); err != nil {
				return err
			}
		}
		return pump(up, p.reader)
	}, down)
	if ws, ok := remote.(*utils.WebSocketWrap); ok && ws.WorkerID > 0 && websocket.IsCloseError(result.err, websocket.CloseAbnormalClosure) && p.ctx.Err() == nil {
		p.clientConfig.workers.record(ws.WorkerID-1, 0, result.err, time.Now())
	}
	if upload != nil {
		reason := "EOF"
		if result.err != nil {
			reason = result.err.Error()
		}
		id := 0
		ray, route := "-", "direct"
		if ws, ok := remote.(*utils.WebSocketWrap); ok {
			id = ws.WorkerID
			ray, route = ws.RayID, ws.WorkerRoute
		}
		log.Printf("[结束] %s %s %s duration=%s up=%d down=%d first=%s ray=%s route=%s worker=%d reason=%s", time.Now().Format("15:04:05.000"), p.clientAddr, target, time.Since(started), upload.total, download.total, result.direction, ray, route, id, reason)
	}
	return result.err
}

// Each meter has one writer. Read totals only after relay joins both pumps.
type meter struct {
	writer          io.Writer
	total, previous int64
	client, target  string
	last            time.Time
}

func (m *meter) Write(data []byte) (int, error) {
	n, err := m.writer.Write(data)
	m.total += int64(n)
	if m.target != "" && time.Since(m.last) >= 5*time.Second {
		now := time.Now()
		rate := float64(m.total-m.previous) * 8 / now.Sub(m.last).Seconds() / 1e6
		log.Printf("[下行] %s %s %s bytes=%d interval=%s Mbps=%.2f", now.Format("15:04:05.000"), m.client, m.target, m.total, now.Sub(m.last).Round(time.Millisecond), rate)
		m.previous, m.last = m.total, now
	}
	return n, err
}

func (p *ProxyClient) fail(mode int) {
	p.Conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	utils.SendErrorResponse(p.Conn, mode)
}

type relayResult struct {
	direction string
	err       error
}

func relay(local, remote io.Closer, up, down func() error) relayResult {
	done := make(chan relayResult, 2)
	go func() { done <- relayResult{"upload", up()} }()
	go func() { done <- relayResult{"download", down()} }()
	result := <-done
	local.Close()
	if ws, ok := remote.(*utils.WebSocketWrap); ok && (result.err == nil || result.err == io.EOF) {
		ws.CloseNormal()
	} else {
		remote.Close()
	}
	<-done
	return result
}

func pump(dst io.Writer, src io.Reader) error {
	b := bufferPool.Get().(*[32768]byte)
	defer bufferPool.Put(b)
	// Hide WriterTo so TCPConn and bufio.Reader cannot bypass the pooled buffer.
	_, err := io.CopyBuffer(dst, struct{ io.Reader }{src}, b[:])
	return err
}

type messageReader interface {
	NextReader() (int, io.Reader, error)
	Delivered(int64) error
	Credit(string) error
}

func receive(ws messageReader, dst io.Writer) error {
	b := bufferPool.Get().(*[32768]byte)
	defer bufferPool.Put(b)
	for {
		typ, r, err := ws.NextReader()
		if err != nil {
			return err
		}
		if typ == websocket.TextMessage {
			msg, err := io.ReadAll(io.LimitReader(r, 4096))
			if err != nil {
				return err
			}
			if string(msg) == "CLOSE" {
				return nil
			}
			if err := ws.Credit(string(msg)); err != nil {
				return err
			}
			continue
		}
		n, err := io.CopyBuffer(dst, r, b[:])
		if err == nil {
			err = ws.Delivered(n)
		}
		if err != nil {
			return err
		}
	}
}

// ======================== SOCKS5 处理 ========================

func (p *ProxyClient) handleSOCKS5() {
	// 读取认证方法数量
	buf := make([]byte, 1)
	if _, err := io.ReadFull(p.Conn, buf); err != nil {
		return
	}

	nmethods := buf[0]
	methods := make([]byte, nmethods)
	if _, err := io.ReadFull(p.Conn, methods); err != nil {
		return
	}

	// 响应无需认证
	if _, err := p.Conn.Write([]byte{0x05, 0x00}); err != nil {
		return
	}

	// 读取请求
	buf = make([]byte, 4)
	if _, err := io.ReadFull(p.Conn, buf); err != nil {
		return
	}

	if buf[0] != 5 {
		return
	}

	command := buf[1]
	atyp := buf[3]

	var host string
	switch atyp {
	case 0x01: // IPv4
		buf = make([]byte, 4)
		if _, err := io.ReadFull(p.Conn, buf); err != nil {
			return
		}
		host = net.IP(buf).String()

	case 0x03: // 域名
		buf = make([]byte, 1)
		if _, err := io.ReadFull(p.Conn, buf); err != nil {
			return
		}
		domainBuf := make([]byte, buf[0])
		if _, err := io.ReadFull(p.Conn, domainBuf); err != nil {
			return
		}
		host = string(domainBuf)

	case 0x04: // IPv6
		buf = make([]byte, 16)
		if _, err := io.ReadFull(p.Conn, buf); err != nil {
			return
		}
		host = net.IP(buf).String()

	default:
		p.Conn.Write([]byte{0x05, 0x08, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}) //nolint:errcheck
		return
	}

	// 读取端口
	buf = make([]byte, 2)
	if _, err := io.ReadFull(p.Conn, buf); err != nil {
		return
	}
	port := int(buf[0])<<8 | int(buf[1])

	switch command {
	case 0x01: // CONNECT
		var target string
		if atyp == 0x04 {
			target = fmt.Sprintf("[%s]:%d", host, port)
		} else {
			target = fmt.Sprintf("%s:%d", host, port)
		}

		log.Printf("[SOCKS5] %s -> %s", p.clientAddr, target)

		if err := p.handleTunnel(target, utils.ModeSOCKS5, http.MethodConnect); err != nil {
			if !utils.IsNormalCloseError(err) {
				log.Printf("[SOCKS5] %s 代理失败: %v", p.clientAddr, err)
			}
		}

	case 0x03: // UDP ASSOCIATE
		p.Conn.SetReadDeadline(time.Time{})
		p.handleUDPAssociate(p.Conn, p.clientAddr)

	default:
		p.Conn.Write([]byte{0x05, 0x07, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}) //nolint:errcheck
		return
	}
}

func (p *ProxyClient) handleUDPAssociate(tcpConn io.ReadWriter, clientAddr string) {
	// 创建 UDP 监听器
	udpAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		log.Printf("[UDP] %s 解析地址失败: %v", clientAddr, err)
		tcpConn.Write([]byte{0x05, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}) //nolint:errcheck
		return
	}

	udpConn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		log.Printf("[UDP] %s 监听失败: %v", clientAddr, err)
		tcpConn.Write([]byte{0x05, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}) //nolint:errcheck
		return
	}

	// 获取实际监听的端口
	localAddr := udpConn.LocalAddr().(*net.UDPAddr)
	port := localAddr.Port

	log.Printf("[UDP] %s UDP ASSOCIATE 监听端口: %d", clientAddr, port)

	// 发送成功响应
	response := []byte{0x05, 0x00, 0x00, 0x01}
	response = append(response, 127, 0, 0, 1) // 127.0.0.1
	response = append(response, byte(port>>8), byte(port&0xff))

	if _, err := tcpConn.Write(response); err != nil {
		udpConn.Close() //nolint:errcheck
		return
	}

	// 启动 UDP 处理
	ctx, cancel := context.WithCancel(p.ctx)
	done := make(chan struct{})
	go func() { defer close(done); p.handleUDPRelay(ctx, udpConn, clientAddr) }()

	// 保持 TCP 连接，直到客户端关闭
	buf := make([]byte, 1)
	tcpConn.Read(buf) //nolint:errcheck

	cancel()
	udpConn.Close() //nolint:errcheck
	<-done
	log.Printf("[UDP] %s UDP ASSOCIATE 连接关闭", clientAddr)
}

func (p *ProxyClient) handleUDPRelay(ctx context.Context, udpConn *net.UDPConn, clientAddr string) {
	var wg sync.WaitGroup
	defer wg.Wait()
	buf := make([]byte, 65535)
	for {
		n, addr, err := udpConn.ReadFromUDP(buf)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			return
		}

		// 解析 SOCKS5 UDP 请求头
		if n < 10 {
			continue
		}

		// SOCKS5 UDP 请求格式:
		// +----+------+------+----------+----------+----------+
		// |RSV | FRAG | ATYP | DST.ADDR | DST.PORT |   DATA   |
		// +----+------+------+----------+----------+----------+
		// | 2  |  1   |  1   | Variable |    2     | Variable |
		// +----+------+------+----------+----------+----------+

		data := buf[:n]

		if data[2] != 0x00 { // FRAG 必须为 0
			continue
		}

		atyp := data[3]
		var headerLen int
		var dstHost string
		var dstPort int

		switch atyp {
		case 0x01: // IPv4
			if n < 10 {
				continue
			}
			dstHost = net.IP(data[4:8]).String()
			dstPort = int(data[8])<<8 | int(data[9])
			headerLen = 10

		case 0x03: // 域名
			if n < 5 {
				continue
			}
			domainLen := int(data[4])
			if n < 7+domainLen {
				continue
			}
			dstHost = string(data[5 : 5+domainLen])
			dstPort = int(data[5+domainLen])<<8 | int(data[6+domainLen])
			headerLen = 7 + domainLen

		case 0x04: // IPv6
			if n < 22 {
				continue
			}
			dstHost = net.IP(data[4:20]).String()
			dstPort = int(data[20])<<8 | int(data[21])
			headerLen = 22

		default:
			continue
		}

		target := fmt.Sprintf("%s:%d", dstHost, dstPort)

		// 检查是否是 DNS 查询（端口 53）
		if dstPort == 53 {
			log.Printf("[UDP-DNS] %s -> %s (DoH 查询)", clientAddr, target)
			select {
			case p.Ech.dnsSlots <- struct{}{}:
				packet := bytes.Clone(data)
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-p.Ech.dnsSlots }()
					p.handleDNSQuery(ctx, udpConn, addr, packet[headerLen:], packet[:headerLen])
				}()
			case <-ctx.Done():
				return
			default:
				log.Printf("[UDP] DNS 并发已满")
			}
		} else {
			log.Printf("[UDP] %s -> %s (暂不支持非 DNS UDP)", clientAddr, target)
			// 这里可以扩展支持其他 UDP 流量
		}
	}
}

func (p *ProxyClient) handleDNSQuery(ctx context.Context, udpConn *net.UDPConn, clientAddr *net.UDPAddr, dnsQuery []byte, socks5Header []byte) {
	// 通过 DoH 查询（使用重命名后的函数）
	dnsResponse, err := p.queryDoHForProxy(ctx, dnsQuery)
	if err != nil {
		log.Printf("[UDP-DNS] DoH 查询失败: %v", err)
		return
	}

	// 构建 SOCKS5 UDP 响应
	response := make([]byte, 0, len(socks5Header)+len(dnsResponse))
	response = append(response, socks5Header...)
	response = append(response, dnsResponse...)

	// 发送响应
	_, err = udpConn.WriteToUDP(response, clientAddr)
	if err != nil {
		log.Printf("[UDP-DNS] 发送响应失败: %v", err)
		return
	}

	log.Printf("[UDP-DNS] DoH 查询成功，响应 %d 字节", len(dnsResponse))
}

func (p *ProxyClient) dialWebSocketTCP(ctx context.Context, network, addr string) (net.Conn, error) {
	if ip := p.clientConfig.ServerIP; ip != "" {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		addr = net.JoinHostPort(ip, port)
	}
	c, err := p.Ech.dialEndpoint(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if n := p.clientConfig.WSReceiveBytes; n > 0 {
		if tcp, ok := c.(*net.TCPConn); ok {
			if err := tcp.SetReadBuffer(n); err != nil {
				log.Printf("[WebSocket] 设置接收缓冲区失败，保留系统配置: %v", err)
			}
		}
	}
	return c, nil
}

func (p *ProxyClient) dialWebSocketWithECH() (*utils.WebSocketWrap, error) {
	if p.clientConfig.workers != nil {
		w, _, e := p.dialWorker(p.ctx, 0)
		return w, e
	}
	return p.dialAddress(p.clientConfig.ServerAddr)
}
func (p *ProxyClient) dialAddress(addr string) (*utils.WebSocketWrap, error) {
	host, port, path, err := utils.ParseServerAddr(addr)
	if err != nil {
		return nil, err
	}

	wsURL := "wss://" + net.JoinHostPort(host, port) + path

	tlsCfg := p.Ech.tlsConfig(host)
	dialer := websocket.Dialer{
		WriteBufferPool: &wsPool,
		TLSClientConfig: tlsCfg,
		Subprotocols: func() []string {
			if len(p.clientConfig.Token) == 0 {
				return nil
			}
			return []string{p.clientConfig.Token}
		}(),
		HandshakeTimeout: 10 * time.Second,
	}

	if p.clientConfig.workers != nil {
		dialer.HandshakeTimeout = 4 * time.Second
	}
	if p.clientConfig.ServerIP != "" || p.clientConfig.WSReceiveBytes > 0 {
		dialer.NetDialContext = p.dialWebSocketTCP
	}

	ctx := p.ctx
	if p.clientConfig.Timings {
		start := time.Now()
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn:           func(httptrace.GotConnInfo) { p.timing("tcp", start) },
			TLSHandshakeStart: func() { start = time.Now() },
			TLSHandshakeDone:  func(_ tls.ConnectionState, _ error) { p.timing("tls", start) },
		})
	}
	headers := http.Header{"X-Ew-Flow": {"1"}}
	if p.clientConfig.Timings {
		headers.Set("X-Ew-Route", "1")
	}
	if p.clientConfig.NoFallback {
		headers.Set("X-Ew-No-Fallback", "1")
	}
	wsConn, resp, dialErr := dialer.DialContext(ctx, wsURL, headers)
	if dialErr != nil {
		return nil, dialErr
	}

	if p.clientConfig.NoFallback && resp.Header.Get("X-Ew-No-Fallback") != "1" {
		wsConn.Close()
		return nil, errors.New("Worker 未确认禁用备用转发")
	}
	w := utils.NewWebSocketWrap(wsConn)
	w.RayID = resp.Header.Get("CF-Ray")
	if resp.Header.Get("X-Ew-Flow") == "1" {
		w.EnableFlow()
		if p.clientConfig.Timings {
			log.Printf("[流控] %s 已协商双向确认", p.clientAddr)
		}
	}
	return w, nil
}

// queryDoHForProxy 通过 ECH 转发 DNS 查询到 Cloudflare DoH
func (p *ProxyClient) queryDoHForProxy(ctx context.Context, dnsQuery []byte) ([]byte, error) {
	_, port, _, err := utils.ParseServerAddr(p.clientConfig.ServerAddr)
	if err != nil {
		return nil, err
	}

	// 构建 DoH URL
	dohURL := fmt.Sprintf("https://cloudflare-dns.com:%s/dns-query", port)

	client := p.Ech.dohClient(p.clientConfig.ServerIP)
	// 发送 DoH 请求
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dohURL, bytes.NewReader(dnsQuery))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/dns-message")
	req.Header.Set("Accept", "application/dns-message")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("DoH 请求失败: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("DoH 响应错误: %d", resp.StatusCode)
	}

	return io.ReadAll(io.LimitReader(resp.Body, 65536))
}

func (e *Ech) dohClient(ip string) *http.Client {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c := e.clients[ip]; c != nil {
		return c
	}
	tr := &http.Transport{
		TLSClientConfig:       e.configLocked("cloudflare-dns.com").Clone(),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		MaxConnsPerHost:       32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
	}
	if ip != "" {
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			return e.dialEndpoint(ctx, network, net.JoinHostPort(ip, port))
		}
	}
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	e.clients[ip] = client
	return client
}

func (e *Ech) dialEndpoint(ctx context.Context, network, addr string) (net.Conn, error) {
	if e.dial != nil {
		return e.dial(ctx, network, addr)
	}
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

func (p *ProxyClient) openTarget(ws *utils.WebSocketWrap, target string, mode int) error {
	stop := context.AfterFunc(p.ctx, func() { ws.Close() })
	defer stop()
	return ws.Connect(target, mode)
}
