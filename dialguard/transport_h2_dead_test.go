//go:build !js

package dialguard

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// deafProxy forwards TCP connections to target. swallow makes it discard, silently, every byte of the
// connections open at that moment: no reset and no FIN, as a NAT that forgot the flow. New ones work.
type deafProxy struct {
	ln    net.Listener
	mu    sync.Mutex
	dead  []*atomic.Bool
	conns []net.Conn
}

func newDeafProxy(t *testing.T, target string) *deafProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &deafProxy{ln: ln}
	t.Cleanup(func() {
		ln.Close()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, c := range p.conns {
			c.Close()
		}
	})
	go func() {
		for {
			down, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				down.Close()
				continue
			}
			dead := &atomic.Bool{}
			p.mu.Lock()
			p.dead, p.conns = append(p.dead, dead), append(p.conns, down, up)
			p.mu.Unlock()
			pipe := func(dst, src net.Conn) {
				buf := make([]byte, 32<<10)
				for {
					n, err := src.Read(buf)
					if err != nil {
						if !dead.Load() {
							dst.Close()
						}
						return
					}
					if !dead.Load() {
						if _, err := dst.Write(buf[:n]); err != nil {
							return
						}
					}
				}
			}
			go pipe(up, down)
			go pipe(down, up)
		}
	}()
	return p
}

func (p *deafProxy) swallow() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range p.dead {
		d.Store(true)
	}
}

// getThroughDeadConn opens one HTTP/2 connection, silently kills it, and retries for watch, sooner than the
// idle timeout. It reports whether a request got through again.
func getThroughDeadConn(t *testing.T, tr *http.Transport, watch time.Duration) bool {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.Proto) }))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	p := newDeafProxy(t, srv.Listener.Addr().String())
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr, Timeout: 300 * time.Millisecond}
	get := func() (string, error) {
		resp, err := client.Get("https://" + p.ln.Addr().String())
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return string(b), err
	}
	client.Timeout = 10 * time.Second // the setup is not what is timed
	if proto, err := get(); err != nil || proto != "HTTP/2.0" {
		t.Fatalf("setup: proto %q, err %v; want HTTP/2.0", proto, err)
	}
	client.Timeout = 300 * time.Millisecond
	p.swallow()
	for start := time.Now(); time.Since(start) < watch; time.Sleep(50 * time.Millisecond) {
		if _, err := get(); err == nil {
			return true
		}
	}
	return false
}

// A connection that died silently must not hold every later request to its host.
func TestTransport_LeavesASilentlyDeadHTTP2Connection(t *testing.T) {
	tr := Transport()
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout <= 0 || tr.HTTP2.PingTimeout <= 0 {
		t.Fatalf("Transport().HTTP2 = %+v, want a ping: without it a dead connection is reused until the kernel gives up", tr.HTTP2)
	}
	if d := tr.HTTP2.SendPingTimeout + tr.HTTP2.PingTimeout; d >= time.Minute {
		t.Errorf("a dead connection is noticed after %s, want under the 60s the chart getter gives a request", d)
	}
	tr.HTTP2.SendPingTimeout, tr.HTTP2.PingTimeout = 400*time.Millisecond, 200*time.Millisecond
	if !getThroughDeadConn(t, tr, 10*time.Second) {
		t.Fatal("no request got through in 10s: the dead connection is still in use")
	}
}

// The control: without the ping the same sequence does not recover, so the test above has force.
func TestTransport_WithoutThePingTheDeadConnectionIsReused(t *testing.T) {
	tr := Transport()
	tr.HTTP2 = nil
	if getThroughDeadConn(t, tr, 3*time.Second) {
		t.Fatal("recovered without a ping: this proxy no longer reproduces a silently dead connection")
	}
}
