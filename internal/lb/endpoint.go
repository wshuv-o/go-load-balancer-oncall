package lb

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/bugs"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/config"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/metrics"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/proxyproto"
)

var ejectReasons = []string{"consecutive_5xx", "consecutive_connect_errors"}

// ConnectError marks a failure to open the upstream connection. The request
// was never sent, so it is always safe to retry.
type ConnectError struct{ Err error }

func (e *ConnectError) Error() string { return "connect: " + e.Err.Error() }
func (e *ConnectError) Unwrap() error { return e.Err }

// Endpoint is one backend address in one cluster. Endpoints survive reloads
// (with their health, ejection, drain state and connection pool) as long as
// the cluster keeps the address with the same connection settings.
type Endpoint struct {
	Cluster string
	Addr    string
	key     string
	cfg     config.Cluster // settings that shaped this endpoint

	inflight atomic.Int64
	healthy  atomic.Bool
	ejected  atomic.Bool
	drained  atomic.Bool

	consec5xx  atomic.Int32
	consecConn atomic.Int32

	mu           sync.Mutex
	ejectedUntil time.Time
	ejectCount   int
	lastChange   time.Time

	transport  *http.Transport // shared pool (no PROXY protocol)
	firstCheck chan struct{}   // closed after the first health check
	stop       chan struct{}
	stopOnce   sync.Once

	results  [numResults]*metrics.Counter
	duration *metrics.Histogram
	m        *lbMetrics
}

func endpointKey(cl config.Cluster, addr string) string {
	hc := "none"
	if h := cl.HealthCheck; h != nil {
		hc = fmt.Sprintf("%s:%s:%v:%v:%d:%d", h.Type, h.Path, h.Interval, h.Timeout, h.HealthyThreshold, h.UnhealthyThreshold)
	}
	return fmt.Sprintf("%s|%s|%v|%v|%d|%v|%s", cl.Name, addr, cl.ConnectTimeout, cl.PerTryTimeout,
		cl.MaxIdlePerEndpoint, cl.ProxyProtocol, hc)
}

func newEndpoint(cl config.Cluster, addr string, m *lbMetrics) *Endpoint {
	ep := &Endpoint{
		Cluster: cl.Name, Addr: addr, key: endpointKey(cl, addr), cfg: cl,
		firstCheck: make(chan struct{}), stop: make(chan struct{}), m: m,
		duration: m.upstreamDuration.With(cl.Name, addr),
	}
	for i := range ep.results {
		ep.results[i] = m.upstreamRequests.With(cl.Name, addr, resultNames[i])
	}
	// Export counters at 0 so increase() sees the first event.
	for _, r := range ejectReasons {
		m.ejections.With(cl.Name, addr, r)
	}
	if cl.HealthCheck == nil {
		ep.healthy.Store(true)
		close(ep.firstCheck)
	}
	ep.transport = ep.newTransport(nil)
	return ep
}

// ppHeader describes the PROXY v2 header to send on a new upstream connection.
type ppHeader struct {
	local    bool // LOCAL command: the LB's own connection (health checks)
	src, dst netip.AddrPort
}

func (h *ppHeader) bytes(upstreamLocal net.Addr) []byte {
	if h.local {
		return proxyproto.EncodeLocal()
	}
	src := h.src
	if bugs.On(bugs.ProxyWrongSource) {
		if ta, ok := upstreamLocal.(*net.TCPAddr); ok {
			src = ta.AddrPort()
		}
	}
	return proxyproto.Encode(src, h.dst)
}

// newTransport builds a keep-alive pool to this endpoint. If header is
// non-nil a PROXY v2 header is written on every new connection.
func (ep *Endpoint) newTransport(header *ppHeader) *http.Transport {
	idle := ep.cfg.MaxIdlePerEndpoint
	if header != nil {
		idle = 1 // a private connection belongs to one client connection
	}
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return ep.dial(ctx, header)
		},
		MaxIdleConns:           idle,
		MaxIdleConnsPerHost:    idle,
		IdleConnTimeout:        90 * time.Second,
		ResponseHeaderTimeout:  ep.cfg.PerTryTimeout.D(),
		ExpectContinueTimeout:  time.Second,
		DisableCompression:     true,
		ForceAttemptHTTP2:      false,
		MaxResponseHeaderBytes: 64 << 10,
	}
}

// dial opens a TCP connection within the connect timeout and writes header.
func (ep *Endpoint) dial(ctx context.Context, header *ppHeader) (net.Conn, error) {
	d := net.Dialer{Timeout: ep.cfg.ConnectTimeout.D(), KeepAlive: 30 * time.Second}
	c, err := d.DialContext(ctx, "tcp", ep.Addr)
	if err != nil {
		return nil, &ConnectError{err}
	}
	if header != nil {
		_ = c.SetWriteDeadline(time.Now().Add(ep.cfg.ConnectTimeout.D()))
		if _, err := c.Write(header.bytes(c.LocalAddr())); err != nil {
			c.Close()
			return nil, &ConnectError{fmt.Errorf("writing PROXY header: %w", err)}
		}
		_ = c.SetWriteDeadline(time.Time{})
	}
	return c, nil
}

// available reports whether the endpoint may take new traffic.
func (ep *Endpoint) available() bool {
	return ep.healthy.Load() && !ep.ejected.Load() && !ep.drained.Load()
}

// State is the endpoint as the admin API reports it.
type State struct {
	Cluster      string    `json:"cluster"`
	Addr         string    `json:"endpoint"`
	Healthy      bool      `json:"healthy"`
	Ejected      bool      `json:"ejected"`
	EjectedUntil time.Time `json:"ejected_until,omitzero"`
	EjectCount   int       `json:"eject_count"`
	Drained      bool      `json:"drained"`
	Active       int64     `json:"active_requests"`
	Available    bool      `json:"available"`
}

func (ep *Endpoint) state() State {
	ep.mu.Lock()
	until, n := ep.ejectedUntil, ep.ejectCount
	ep.mu.Unlock()
	s := State{Cluster: ep.Cluster, Addr: ep.Addr, Healthy: ep.healthy.Load(), Ejected: ep.ejected.Load(),
		EjectCount: n, Drained: ep.drained.Load(), Active: ep.inflight.Load(), Available: ep.available()}
	if s.Ejected {
		s.EjectedUntil = until
	}
	return s
}

func (ep *Endpoint) close() {
	ep.stopOnce.Do(func() {
		close(ep.stop)
		ep.transport.CloseIdleConnections()
		for _, r := range resultNames {
			ep.m.upstreamRequests.Delete(ep.Cluster, ep.Addr, r)
		}
		ep.m.upstreamDuration.Delete(ep.Cluster, ep.Addr)
		for _, r := range ejectReasons {
			ep.m.ejections.Delete(ep.Cluster, ep.Addr, r)
		}
		for _, g := range []*metrics.GaugeVec{ep.m.endpointHealthy, ep.m.endpointEjected, ep.m.endpointDrained, ep.m.endpointInflight} {
			g.Delete(ep.Cluster, ep.Addr)
		}
	})
}

// classify maps an attempt's outcome to a result index.
func classify(err error, resp *http.Response) int {
	if err == nil {
		switch {
		case resp.StatusCode >= 500:
			return res5xx
		case resp.StatusCode >= 400:
			return res4xx
		case resp.StatusCode >= 300:
			return res3xx
		}
		return res2xx
	}
	var ce *ConnectError
	if errors.As(err, &ce) {
		return resConnectError
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return resTimeout
	}
	return resReset
}
