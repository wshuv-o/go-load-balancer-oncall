package lb

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/metrics"
)

// serveTCP proxies one L4 connection (after terminating TLS for "tls"
// listeners). Connect failures are retried on another endpoint within the
// retry budget; once bytes flow, nothing is retried.
func (s *Server) serveTCP(ll *liveListener, c net.Conn) {
	defer c.Close()
	lr := ll.rt.Load()
	sni := ""
	if tc, ok := c.(*tls.Conn); ok {
		ctx, cancel := context.WithTimeout(context.Background(), lr.cfg.Timers.ReadHeader.D())
		err := tc.HandshakeContext(ctx)
		cancel()
		if err != nil {
			s.m.tlsHandshakes.With(ll.name).Inc()
			return
		}
		sni = tc.ConnectionState().ServerName
	}
	cl := lr.match(sni, "", "")
	if cl == nil {
		s.m.tcpConns.With(ll.name, "", "no_route").Inc()
		return
	}
	src, dst := addrPortOf(c.RemoteAddr()), addrPortOf(c.LocalAddr())
	hashKey := cl.hashKeyFor(nil, src.Addr().String())
	maxRetries := 0
	if cl.cfg.Retry != nil {
		maxRetries = cl.cfg.Retry.MaxRetries
	}
	cl.budget.Deposit()

	var hdr *ppHeader
	if cl.cfg.ProxyProtocol {
		hdr = &ppHeader{src: src, dst: dst}
	}
	var up net.Conn
	var ep *Endpoint
	var tried []*Endpoint
	for attempt := 0; ; attempt++ {
		ep = cl.pick(hashKey, tried)
		if ep == nil {
			cl.noHealthy.Inc()
			s.m.tcpConns.With(ll.name, cl.cfg.Name, "no_healthy_upstream").Inc()
			return
		}
		tried = append(tried, ep)
		t0 := time.Now()
		var err error
		up, err = ep.dial(context.Background(), hdr)
		ep.duration.Observe(time.Since(t0).Seconds())
		if err == nil {
			cl.observe(ep, res2xx)
			break
		}
		cl.observe(ep, resConnectError)
		if cl.retryOn["connect-failure"] && attempt < maxRetries && cl.budget.TryRetry() {
			s.m.retries.With(cl.cfg.Name, "connect_error").Inc()
			continue
		}
		s.m.tcpConns.With(ll.name, cl.cfg.Name, "connect_error").Inc()
		return
	}
	defer up.Close()
	ep.inflight.Add(1)
	defer ep.inflight.Add(-1)
	active := s.m.tcpActive.With(ll.name)
	active.Add(1)
	defer active.Add(-1)
	untrack := ll.track(c, up)
	defer untrack()

	pipe(c, up, lr.cfg.Timers.Idle.D(), s.m.tcpBytes.With(ll.name, "upstream"), s.m.tcpBytes.With(ll.name, "downstream"))
	s.m.tcpConns.With(ll.name, cl.cfg.Name, "ok").Inc()
}

// pipe copies both ways until both sides finish. A side that reaches EOF is
// half-closed on the other. The connection is closed after idle with no bytes
// in either direction.
func pipe(down, up net.Conn, idle time.Duration, toUp, toDown *metrics.Counter) {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	var wg sync.WaitGroup
	var once sync.Once
	hard := func() { once.Do(func() { down.Close(); up.Close() }) }
	cp := func(dst, src net.Conn, ctr *metrics.Counter) {
		defer wg.Done()
		bp := bufPool.Get().(*[]byte)
		defer bufPool.Put(bp)
		buf := *bp
		for {
			_ = src.SetReadDeadline(time.Now().Add(idle))
			n, err := src.Read(buf)
			if n > 0 {
				last.Store(time.Now().UnixNano())
				_ = dst.SetWriteDeadline(time.Now().Add(idle))
				if _, werr := dst.Write(buf[:n]); werr != nil {
					hard()
					return
				}
				ctr.Add(float64(n))
			}
			if err != nil {
				if errors.Is(err, os.ErrDeadlineExceeded) && time.Since(time.Unix(0, last.Load())) < idle {
					continue // the other direction is active
				}
				if errors.Is(err, io.EOF) {
					if cw, ok := dst.(interface{ CloseWrite() error }); ok {
						_ = cw.CloseWrite()
						return
					}
				}
				hard()
				return
			}
		}
	}
	wg.Add(2)
	go cp(up, down, toUp)
	cp(down, up, toDown)
	wg.Wait()
}
