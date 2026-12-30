package worker

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWorkerWeightsAndRecovery(t *testing.T) {
	c := new(ProxyClientConfig)
	for _, v := range []string{"a:443", "a:443,A:443", "a:443,b:0", "a:443,b:443,c:443,d:443", "a:443,user@b:443"} {
		if c.ConfigureWorkers(v) == nil {
			t.Fatal(v)
		}
	}
	if err := c.ConfigureWorkers("a:443,b:443,c:443"); err != nil {
		t.Fatal(err)
	}
	s := c.workers
	now := time.Now()
	for k := 0; k < 30; k++ {
		for i := range s.nodes {
			s.record(i, (100*time.Millisecond)<<i, nil, now)
		}
	}
	var count [3]int
	for k := 0; k < 700; k++ {
		count[s.pick(0, now)]++
	}
	if count[0] < 390 || count[1] < 190 || count[2] < 90 || count[2] > 110 {
		t.Fatal(count)
	}
	for i := range s.nodes {
		s.record(i, 0, errors.New("offline"), now)
	}
	if s.pick(0, now) != -1 {
		t.Fatal("cooldown ignored")
	}
	now = now.Add(2 * time.Second)
	var wg sync.WaitGroup
	var probes atomic.Int32
	for k := 0; k < 50; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.pick(6, now) == 0 {
				probes.Add(1)
			}
		}()
	}
	wg.Wait()
	if probes.Load() != 1 {
		t.Fatal(probes.Load())
	}
	s.record(0, time.Second, nil, now)
	if s.pick(6, now) != 0 {
		t.Fatal("recovery failed")
	}
}

func TestWorkerFailoverTLS(t *testing.T) {
	for _, reject := range []bool{false, true} {
		roots := x509.NewCertPool()
		var addresses []string
		var hits [3]atomic.Int32
		for i := 0; i < 3; i++ {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits[i].Add(1)
				if i == 0 {
					http.Error(w, "unavailable", 503)
					return
				}
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.Close()
				_, data, err := ws.ReadMessage()
				if err != nil || string(data) != "CONNECT:example.org:443|" {
					t.Errorf("unexpected %q %v", data, err)
					return
				}
				if i == 1 {
					if reject {
						ws.WriteMessage(websocket.TextMessage, []byte("ERROR:denied"))
					}
					return
				}
				ws.WriteMessage(websocket.TextMessage, []byte("CONNECTED"))
			}))
			defer srv.Close()
			roots.AddCert(srv.Certificate())
			addresses = append(addresses, srv.Listener.Addr().String())
		}
		e := fixtureECH(t)
		e.configs["127.0.0.1"] = &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}
		c := new(ProxyClientConfig)
		if err := c.ConfigureWorkers(strings.Join(addresses, ",")); err != nil {
			t.Fatal(err)
		}
		p := NewProxyClient(nil, "test", c, NewIPLoader(Global), e)
		ws, err := p.connectPool("example.org:443", 0)
		if ws != nil {
			defer ws.Close()
		}
		if reject {
			if err == nil || err.Error() != "ERROR:denied" || hits[2].Load() != 0 {
				t.Fatal(err)
			}
		} else if err != nil || ws.WorkerID != 3 {
			t.Fatal(err)
		}
		if hits[0].Load() != 1 || hits[1].Load() != 1 {
			t.Fatal("wrong retry count")
		}
	}
}
