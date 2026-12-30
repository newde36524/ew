package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/newde36524/ew/utils"
)

func fixtureECH(t testing.TB) *Ech {
	e := NewEch("", "")
	e.lookup = func(context.Context) ([]byte, time.Duration, error) { return []byte{1}, time.Hour, nil }
	if _, err := e.GetECHList(); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestRefresh(t *testing.T) {
	e := fixtureECH(t)
	cfg := e.tlsConfig("example.org")
	client := e.dohClient("")
	if client != e.dohClient("") || client.Transport.(*http.Transport).TLSClientConfig.ServerName != "cloudflare-dns.com" {
		t.Fatal("DoH pool")
	}
	e.lookup = func(context.Context) ([]byte, time.Duration, error) { return nil, 0, io.EOF }
	if e.refresh(context.Background(), false) == nil || cfg != e.tlsConfig("example.org") {
		t.Fatal("lost last good config")
	}
	e.lookup = func(context.Context) ([]byte, time.Duration, error) { return []byte{2}, time.Hour, nil }
	if err := e.refresh(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if cfg == e.tlsConfig("example.org") || client == e.dohClient("") || cfg.EncryptedClientHelloConfigList[0] != 1 {
		t.Fatal("refresh")
	}
}

func TestRoute(t *testing.T) {
	l := NewIPLoader(BypassCN)
	l.chinaIPRanges.Set([]ipRange{{0, 0xffffffff}})
	var calls atomic.Int32
	gate := make(chan struct{})
	l.lookup = func(context.Context, string, string) ([]net.IP, error) {
		calls.Add(1)
		<-gate
		return []net.IP{net.ParseIP("192.0.2.1")}, nil
	}
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !l.ShouldBypassProxy("Example.org") {
				t.Error("route")
			}
		}()
	}
	close(gate)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	l.cache["example.org"].expires = time.Now().Add(-time.Second)
	l.lookup = func(context.Context, string, string) ([]net.IP, error) { calls.Add(1); return nil, io.EOF }
	if l.ShouldBypassProxy("example.org") || l.ShouldBypassProxy("example.org") || calls.Load() != 2 {
		t.Fatal("negative cache")
	}
}

func TestRelay(t *testing.T) {
	for range 100 {
		a, b := net.Pipe()
		c, d := net.Pipe()
		done := make(chan error, 1)
		go func() {
			done <- relay(a, c, func() error { return pump(c, a) }, func() error { return pump(a, c) }).err
		}()
		b.Close()
		d.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("relay stuck")
		}
	}
}

// TLS loopback peer, no external service or system proxy. Exercise real Gorilla
// framing, negotiated flow control, old CONNECT replies and buffered early bytes.
func TestTunnel(t *testing.T) {
	for _, mode := range []string{"legacy", "flow", "post", "socks", "failure", "warm", "expired", "interrupted", "upgradeEOF"} {
		t.Run(mode, func(t *testing.T) {
			data := bytes.Repeat([]byte{0xff, 0, 0x80, 42}, 1024)
			if mode == "flow" {
				data = bytes.Repeat(data, 1536)
			}
			want := data
			if mode == "socks" {
				want = nil
			}
			var attempts atomic.Int32
			peerDone := make(chan error, 1)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := attempts.Add(1)
				if attempt == 1 && mode == "upgradeEOF" {
					c, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					c.Close()
					return
				}
				if attempt == 1 && (mode == "expired" || mode == "interrupted") {
					ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					if mode == "interrupted" {
						ws.SetReadDeadline(time.Now().Add(time.Second))
						ws.ReadMessage()
					}
					ws.Close()
					return
				}
				peerDone <- func() error {
					headers := http.Header{}
					if mode == "flow" {
						headers.Set("X-Ew-Flow", r.Header.Get("X-Ew-Flow"))
					}
					ws, err := (&websocket.Upgrader{}).Upgrade(w, r, headers)
					if err != nil {
						return err
					}
					defer ws.Close()
					ws.SetReadDeadline(time.Now().Add(8 * time.Second))
					_, msg, err := ws.ReadMessage()
					if err != nil {
						return err
					}
					control := "CONNECT:example.org:443|"
					if mode == "socks" {
						control += "base64:"
					}
					if mode == "post" {
						control = "CONNECT:example.org:80|"
					}
					if string(msg) != control {
						return fmt.Errorf("unexpected control %q", msg)
					}
					if mode == "failure" {
						ws.WriteMessage(1, []byte("ERROR:failed"))
						_, _, err = ws.ReadMessage()
						if err == nil {
							return errors.New("failed tunnel remained open")
						}
						return nil
					}
					if err = ws.WriteMessage(1, []byte("CONNECTED")); err != nil {
						return err
					}
					var received bytes.Buffer
					ack := 0
					for received.Len() < len(want) || mode == "post" && !bytes.Contains(received.Bytes(), want) {
						typ, b, err := ws.ReadMessage()
						if err != nil {
							return err
						}
						if typ != 2 {
							return errors.New("not binary")
						}
						received.Write(b)
						ack += len(b)
						if mode == "flow" && ack >= 512<<10 {
							if err = ws.WriteMessage(1, fmt.Appendf(nil, "ACK:%d", ack)); err != nil {
								return err
							}
							ack = 0
						}
					}
					if mode == "post" {
						req, err := http.ReadRequest(bufio.NewReader(&received))
						if err != nil {
							return err
						}
						if req.RequestURI != "/upload" || req.Header.Get("Proxy-Authorization") != "" {
							return errors.New("header rewrite")
						}
						body, err := io.ReadAll(req.Body)
						if err != nil || !bytes.Equal(body, want) {
							return errors.New("wrong HTTP body")
						}
					} else if !bytes.Equal(received.Bytes(), want) {
						return errors.New("wrong payload")
					}
					for pos := 0; pos < len(data); pos += 512 << 10 {
						chunk := data[pos:min(pos+512<<10, len(data))]
						if err = ws.WriteMessage(2, chunk); err != nil {
							return err
						}
						if mode == "flow" {
							_, b, err := ws.ReadMessage()
							if err != nil || string(b) != "ACK:524288" {
								return fmt.Errorf("download credit %q %v", b, err)
							}
						}
					}
					return ws.WriteMessage(1, []byte("CLOSE"))
				}()
			}))
			defer srv.Close()
			addr := srv.Listener.Addr().String()
			host, _, _ := net.SplitHostPort(addr)
			e := fixtureECH(t)
			roots := x509.NewCertPool()
			roots.AddCert(srv.Certificate())
			e.configs[host] = &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS13}
			server := NewProxyServer("", &ProxyClientConfig{ServerAddr: addr}, NewIPLoader(Global), e)
			if mode == "warm" || mode == "expired" {
				server.pool = &warmPool{ready: make(chan *utils.WebSocketWrap, 1)}
				w, err := NewProxyClient(nil, "test", server.clientConfig, server.IPLoader, e).dialWebSocketWithECH()
				if err != nil {
					t.Fatal(err)
				}
				server.pool.ready <- w
			}
			a, b := net.Pipe()
			defer b.Close()
			b.SetDeadline(time.Now().Add(10 * time.Second))
			done := make(chan struct{})
			go func() { defer close(done); server.handleConnection(context.Background(), a) }()
			input := "CONNECT example.org:443 HTTP/1.1\r\nHost: example.org:443\r\n\r\n"
			response := "HTTP/1.1 200 Connection Established\r\n\r\n"
			switch mode {
			case "post":
				input = fmt.Sprintf("POST http://example.org/upload HTTP/1.1\r\nHost: example.org\r\nProxy-Authorization: test\r\nContent-Length: %d\r\n\r\n", len(data))
				response = ""
			case "socks":
				b.Write([]byte{5, 1, 0})
				var greeting [2]byte
				if _, err := io.ReadFull(b, greeting[:]); err != nil || greeting != [2]byte{5, 0} {
					t.Fatal("greeting")
				}
				input = string([]byte{5, 1, 0, 3, 11}) + "example.org" + string([]byte{1, 187})
				response = string([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
			case "failure":
				response = "HTTP/1.1 502 Bad Gateway\r\n\r\n"
				data = nil
				want = nil
			}
			go b.Write(append([]byte(input), want...))
			out, err := io.ReadAll(b)
			if err != nil || !bytes.Equal(out, append([]byte(response), data...)) {
				t.Errorf("response len %d %v", len(out), err)
			}
			select {
			case err := <-peerDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("peer stuck")
			}
			<-done
			expected := int32(1)
			if mode == "expired" || mode == "interrupted" || mode == "upgradeEOF" {
				expected = 2
			}
			if attempts.Load() != expected {
				t.Fatal("unexpected dial count", attempts.Load())
			}
		})
	}
}

type sink struct{}

func (sink) Write(p []byte) (int, error) { return len(p), nil }

func BenchmarkHTTP(b *testing.B) {
	data := make([]byte, 1<<20)
	for _, legacy := range []bool{true, false} {
		b.Run(fmt.Sprintf("legacy=%t", legacy), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				r, _ := http.NewRequest("POST", "http://example.org", bytes.NewReader(data))
				if legacy {
					var buf bytes.Buffer
					if err := r.Write(&buf); err != nil {
						b.Fatal(err)
					}
					result = []byte(fmt.Sprintf("CONNECT:%s|%s", "example.org:80", buf.String()))
				} else if err := r.Write(sink{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

var result []byte

type frame struct{ io.Reader }

func BenchmarkDownload(b *testing.B) {
	data := make([]byte, 32<<10)
	for _, legacy := range []bool{true, false} {
		b.Run(fmt.Sprintf("legacy=%t", legacy), func(b *testing.B) {
			buf := make([]byte, 32768)
			b.ReportAllocs()
			for range b.N {
				r := frame{bytes.NewReader(data)}
				if legacy {
					p, err := io.ReadAll(r)
					if err != nil {
						b.Fatal(err)
					}
					sink{}.Write(p)
				} else {
					if _, err := io.CopyBuffer(sink{}, r, buf); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
func BenchmarkRoute(b *testing.B) {
	for _, cached := range []bool{false, true} {
		b.Run(fmt.Sprintf("cached=%t", cached), func(b *testing.B) {
			l := NewIPLoader(BypassCN)
			host := "localhost"
			if !l.ShouldBypassProxy(host) && len(l.cache) == 0 {
				b.Fatal("cache")
			}
			b.ReportAllocs()
			for range b.N {
				if cached {
					l.ShouldBypassProxy(host)
				} else {
					ips, err := net.LookupIP(host)
					if err != nil {
						b.Fatal(err)
					}
					for _, ip := range ips {
						if l.IsChinaIP(ip.String()) {
							break
						}
					}
				}
			}
		})
	}
}

// Both ends run in this process. Include framing and loopback socket costs.
func BenchmarkWebSocket(b *testing.B) {
	for _, legacy := range []bool{true, false} {
		b.Run(fmt.Sprintf("legacy=%t", legacy), func(b *testing.B) {
			payload := make([]byte, 32<<10)
			start := make(chan struct{})
			finished := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					finished <- err
					return
				}
				defer c.Close()
				<-start
				for range b.N {
					if err = c.WriteMessage(2, payload); err != nil {
						finished <- err
						return
					}
				}
				finished <- c.WriteMessage(1, []byte("CLOSE"))
			}))
			defer srv.Close()
			c, _, err := websocket.DefaultDialer.Dial("ws://"+srv.Listener.Addr().String(), nil)
			if err != nil {
				b.Fatal(err)
			}
			defer c.Close()
			wrapped := utils.NewWebSocketWrap(c)
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			close(start)
			if legacy {
				for {
					mt, p, err := c.ReadMessage()
					if err != nil {
						b.Fatal(err)
					}
					if mt == 1 {
						break
					}
					sink{}.Write(p)
				}
			} else if err := receive(wrapped, sink{}); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			if err := <-finished; err != nil {
				b.Fatal(err)
			}
		})
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestConcurrentUDP(t *testing.T) {
	e := fixtureECH(t)
	gate := make(chan struct{})
	started := make(chan struct{}, 16)
	e.clients[""] = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		started <- struct{}{}
		select {
		case <-gate:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return &http.Response{StatusCode: 200, Body: r.Body}, nil
	})}
	p := NewProxyClient(nil, "test", &ProxyClientConfig{ServerAddr: "example.org:443"}, nil, e)
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		conn.Close()
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.handleUDPRelay(ctx, conn, "test") }()
	defer func() { cancel(); conn.Close(); <-done }()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	for i := range 16 {
		if _, err := client.Write([]byte{0, 0, 0, 1, 192, 0, 2, byte(i), 0, 53, byte(i), 7}); err != nil {
			t.Fatal(err)
		}
	}
	for range 16 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("missing request")
		}
	}
	close(gate)
	seen := map[byte]bool{}
	for range 16 {
		buf := make([]byte, 64)
		n, err := client.Read(buf)
		if err != nil || n != 12 || buf[7] != buf[10] || seen[buf[7]] {
			t.Fatal(n, err, buf)
		}
		seen[buf[7]] = true
	}
}

func TestServerLimitShutdown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewProxyServer("", &ProxyClientConfig{MaxConnections: 1}, NewIPLoader(Global), fixtureECH(t))
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, l) }()
	dial := func() net.Conn {
		c, err := net.DialTimeout("tcp", l.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(2 * time.Second))
		return c
	}
	a := dial()
	defer a.Close()
	a.Write([]byte{5, 1, 0})
	if _, err := io.ReadFull(a, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	b := dial()
	defer b.Close()
	if _, err := b.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown")
	}
	if _, err := a.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
}

func TestDirectStreaming(t *testing.T) {
	// The origin must see the headers before the client sends the body.
	body := bytes.Repeat([]byte{0xff, 1, 0}, 1<<17)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(data, body) {
			t.Error("body mismatch")
		}
		w.Write([]byte("ok"))
	}))
	defer origin.Close()
	a, b := net.Pipe()
	defer b.Close()
	b.SetDeadline(time.Now().Add(5 * time.Second))
	s := NewProxyServer("", &ProxyClientConfig{}, NewIPLoader(None), nil)
	done := make(chan struct{})
	go func() { defer close(done); s.handleConnection(context.Background(), a) }()
	fmt.Fprintf(b, "POST %s/upload HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\nExpect: 100-continue\r\nConnection: close\r\n\r\n", origin.URL, origin.Listener.Addr(), len(body))
	reader := bufio.NewReader(b)
	res, err := http.ReadResponse(reader, nil)
	if err != nil || res.StatusCode != 100 {
		t.Fatal(err, res)
	}
	if _, err = b.Write(body); err != nil {
		t.Fatal(err)
	}
	res, err = http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || string(got) != "ok" {
		t.Fatal(err, string(got))
	}
	b.Close()
	<-done
}

func TestDoHReuse(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/dns-query" || r.Header.Get("Content-Type") != "application/dns-message" {
			t.Error("unexpected request")
		}
		io.Copy(w, r.Body)
	}))
	defer srv.Close()
	e := fixtureECH(t)
	defer e.closeIdle()
	c := e.dohClient("")
	tr := c.Transport.(*http.Transport)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		calls.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	p := NewProxyClient(nil, "test", &ProxyClientConfig{ServerAddr: "example.org:443"}, nil, e)
	for range 10 {
		got, err := p.queryDoHForProxy(context.Background(), []byte("test"))
		if err != nil || string(got) != "test" {
			t.Fatal(err, string(got))
		}
	}
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
}

func TestOutboundDialer(t *testing.T) {
	// Fail before TLS and assert bootstrap, websocket and DNS all use the configured dialer.
	sentinel := errors.New("test dial")
	var calls atomic.Int32
	e := NewEchWithDialer("dns.alidns.com/dns-query", "example.org", func(ctx context.Context, network, address string) (net.Conn, error) {
		calls.Add(1)
		return nil, sentinel
	})
	defer e.closeIdle()
	if _, err := e.GetECHList(); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	e.lookup = func(context.Context) ([]byte, time.Duration, error) { return []byte{1}, time.Hour, nil }
	if _, err := e.GetECHList(); err != nil {
		t.Fatal(err)
	}
	p := NewProxyClient(nil, "test", &ProxyClientConfig{ServerAddr: "example.org:443", ServerIP: "192.0.2.1"}, nil, e)
	if _, err := p.dialWebSocketWithECH(); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	if _, err := p.queryDoHForProxy(context.Background(), []byte{1}); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatal(calls.Load())
	}
}

func TestMeterAndRelayResult(t *testing.T) {
	var buf bytes.Buffer
	m := meter{writer: &buf, last: time.Now().Add(-6 * time.Second), target: "test"}
	if _, err := m.Write([]byte("abcd")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write([]byte("ef")); err != nil {
		t.Fatal(err)
	}
	if m.total != 6 || m.previous != 4 || buf.String() != "abcdef" {
		t.Fatal(m)
	}
	a, b := net.Pipe()
	defer b.Close()
	c, d := net.Pipe()
	defer d.Close()
	got := relay(a, c, func() error { return pump(c, a) }, func() error { return io.ErrUnexpectedEOF })
	if got.direction != "download" || got.err != io.ErrUnexpectedEOF {
		t.Fatal(got)
	}
}

func TestWebSocketTCPReceiveBuffer(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, ip := range []string{"", "127.0.0.1"} {
		for _, size := range []int{0, 4 << 20} {
			addr := listener.Addr().String()
			if ip != "" {
				_, port, _ := net.SplitHostPort(addr)
				addr = net.JoinHostPort("example.invalid", port)
			}
			p := &ProxyClient{Ech: fixtureECH(t), clientConfig: &ProxyClientConfig{ServerIP: ip, WSReceiveBytes: size}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			c, err := p.dialWebSocketTCP(ctx, "tcp4", addr)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			c.Close()
			peer, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			peer.Close()
		}
	}
}

func TestNoFallbackRequiresConfirmation(t *testing.T) {
	for _, confirm := range []bool{false, true} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Ew-No-Fallback") != "1" {
				t.Error("missing strict mode request")
			}
			h := http.Header{}
			if confirm {
				h.Set("X-Ew-No-Fallback", "1")
			}
			c, err := (&websocket.Upgrader{}).Upgrade(w, r, h)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, _, err := c.ReadMessage(); err == nil {
				t.Error("unexpected application payload")
			}
		}))
		addr := srv.Listener.Addr().String()
		host, _, _ := net.SplitHostPort(addr)
		e := fixtureECH(t)
		roots := x509.NewCertPool()
		roots.AddCert(srv.Certificate())
		e.configs[host] = &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS13}
		p := NewProxyClient(nil, "strict", &ProxyClientConfig{ServerAddr: addr, NoFallback: true}, NewIPLoader(Global), e)
		c, err := p.dialWebSocketWithECH()
		if c != nil {
			c.Close()
		}
		srv.Close()
		if (err == nil) != confirm {
			t.Fatalf("confirm=%t err=%v", confirm, err)
		}
	}
}
