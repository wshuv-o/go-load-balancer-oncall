// Package lb is edge-lb's data plane: listeners, routing, load balancing,
// health checking, outlier ejection, retries and hot reload.
package lb

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/bugs"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/config"
)

// Server owns every listener, cluster and endpoint, and applies config.
type Server struct {
	path string
	log  *slog.Logger
	m    *lbMetrics

	mu        sync.Mutex // serializes apply
	cur       *runtimeState
	rtp       atomic.Pointer[runtimeState] // cur, readable without mu
	live      map[string]*liveListener
	endpoints map[string]*Endpoint
	budgets   map[string]*RetryBudget
	certLabel map[string][]string // listener -> server_name labels exported
	version   int64

	admin   *http.Server
	adminLn net.Listener
	stop    chan struct{}
	bg      sync.WaitGroup
}

type runtimeState struct {
	cfg       *config.Config
	clusters  map[string]*Cluster
	listeners map[string]*listenerRuntime
	version   int64
}

// liveListener is a bound socket and what serves it.
type atomicLR = atomic.Pointer[listenerRuntime]

type liveListener struct {
	name  string
	ident string
	addr  string
	proto string
	rt    atomicLR
	sock  *socket      // shared with a successor generation after a handoff
	gl    *genListener // this generation's view of sock
	srv   *http.Server
	tls   *tls.Config

	mu        sync.Mutex
	conns     map[net.Conn]struct{}
	wg        sync.WaitGroup
	downs     sync.Map // net.Conn -> *downConn
	httpConns atomic.Int64
	serveDone chan struct{}
}

func listenerIdent(l config.Listener) string {
	return fmt.Sprintf("%s|%s|%v|%v", l.Address, l.Protocol, l.Timers.ReadHeader, l.Timers.Idle)
}

// New loads the config at path. Call Start to bind and serve.
func New(path string, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	m := newMetrics()
	m.reloads.With("rejected")
	m.reloads.With("applied")
	return &Server{path: path, log: logger, m: m, live: map[string]*liveListener{},
		endpoints: map[string]*Endpoint{}, budgets: map[string]*RetryBudget{},
		certLabel: map[string][]string{}, stop: make(chan struct{})}
}

// Start loads the config file, binds the admin server and every listener.
func (s *Server) Start() error {
	cfg, err := config.Load(s.path)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.Admin)
	if err != nil {
		return fmt.Errorf("admin: %w", err)
	}
	s.adminLn = ln
	s.mu.Lock()
	err = s.apply(cfg, true)
	s.mu.Unlock()
	if err != nil {
		ln.Close()
		return err
	}
	s.admin = &http.Server{Handler: s.adminHandler(), ReadHeaderTimeout: 5 * time.Second}
	s.bg.Add(2)
	go func() { defer s.bg.Done(); _ = s.admin.Serve(ln) }()
	go func() { defer s.bg.Done(); s.readmitLoop() }()
	return nil
}

// AdminAddr returns the bound admin address.
func (s *Server) AdminAddr() string { return s.adminLn.Addr().String() }

// ListenerAddr returns the bound address of a listener (useful with port 0).
func (s *Server) ListenerAddr(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ll := s.live[name]; ll != nil {
		return ll.sock.ln.Addr().String()
	}
	return ""
}

// Reload re-reads the config file and applies it. On any error the running
// config stays in place.
func (s *Server) Reload() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := float64(time.Now().Unix())
	s.m.lastReloadTime.With().Set(now)
	cfg, err := config.Load(s.path)
	if err == nil {
		if cfg.Admin != s.cur.cfg.Admin {
			err = fmt.Errorf("admin address can't change on reload (%s -> %s); restart instead", s.cur.cfg.Admin, cfg.Admin)
		} else {
			err = s.apply(cfg, false)
		}
	}
	if err != nil {
		s.m.reloads.With("rejected").Inc()
		s.m.lastReloadSuccess.With().Set(0)
		s.log.Error("reload rejected; keeping running config", "version", s.version, "err", err)
		return s.version, err
	}
	s.m.reloads.With("applied").Inc()
	s.m.lastReloadSuccess.With().Set(1)
	return s.version, nil
}

// apply builds a new runtime from cfg and swaps it in. s.mu is held.
func (s *Server) apply(cfg *config.Config, initial bool) (err error) {
	now := time.Now()
	created := map[string]*Endpoint{}
	used := map[string]*Endpoint{}
	budgets := map[string]*RetryBudget{}
	defer func() {
		if err != nil {
			for _, ep := range created {
				ep.close()
			}
		}
	}()

	clusters := map[string]*Cluster{}
	for _, cc := range cfg.Clusters {
		var eps []*Endpoint
		for _, addr := range cc.Endpoints {
			k := endpointKey(cc, addr)
			ep := s.endpoints[k]
			if ep == nil {
				ep = newEndpoint(cc, addr, s.m)
				created[k] = ep
				if cc.HealthCheck != nil {
					go runHealthCheck(ep, s.log)
				}
			}
			used[k] = ep
			eps = append(eps, ep)
		}
		b := s.budgets[cc.Name]
		if b == nil {
			b = newRetryBudget(cc.Retry, s.m.retryBudgetExhausted.With(cc.Name))
		} else {
			b.update(cc.Retry)
		}
		budgets[cc.Name] = b
		s.m.retryBudgetExhausted.With(cc.Name)
		for _, r := range []string{"connect_error", "5xx", "timeout", "reset"} {
			s.m.retries.With(cc.Name, r)
		}
		clusters[cc.Name] = newCluster(cc, eps, b, s.m, s.log)
	}

	lrs := map[string]*listenerRuntime{}
	for _, lc := range cfg.Listeners {
		lr := &listenerRuntime{cfg: lc, def: clusters[lc.Cluster], stats: map[string]*routeStats{}}
		lr.stats[""] = s.m.routeStats(lc.Name, "")
		if lr.def != nil {
			lr.stats[lc.Cluster] = s.m.routeStats(lc.Name, lc.Cluster)
		}
		for _, r := range lc.Routes {
			lr.routes = append(lr.routes, routeRT{cfg: r, cl: clusters[r.Cluster]})
			lr.stats[r.Cluster] = s.m.routeStats(lc.Name, r.Cluster)
		}
		if len(lc.TLS) > 0 {
			cs, err := loadCerts(lc.TLS, now)
			if err != nil {
				return fmt.Errorf("listener %q: %w", lc.Name, err)
			}
			lr.certs = cs
		}
		lrs[lc.Name] = lr
	}

	// Health gate: wait for new endpoints' first checks, then refuse a
	// config that leaves a cluster with no healthy endpoint, unless that
	// cluster is already fully down (so a fix can always be pushed).
	gate := time.NewTimer(cfg.ReloadHealthGate.D())
	defer gate.Stop()
wait:
	for _, ep := range created {
		select {
		case <-ep.firstCheck:
		case <-gate.C:
			break wait
		}
	}
	if !initial && !bugs.On(bugs.NoHealthGate) {
		for _, cc := range cfg.Clusters {
			cl := clusters[cc.Name]
			if cc.HealthCheck == nil || healthyCount(cl) > 0 {
				continue
			}
			if old := s.cur.clusters[cc.Name]; old != nil && healthyCount(old) == 0 {
				continue
			}
			return fmt.Errorf("health gate: cluster %q has 0 of %d endpoints passing health checks after %v",
				cc.Name, len(cl.endpoints), cfg.ReloadHealthGate.D())
		}
	}

	// Listeners: keep a listener whose address, protocol and timeouts are
	// unchanged and just swap its routes. If only the protocol or timeouts
	// changed, hand its socket to a new server generation. Bind sockets for
	// new addresses. Old generations drain after the swap.
	newLive := map[string]*liveListener{}
	var started []*liveListener
	var bound []*socket
	defer func() {
		if err != nil {
			for _, sk := range bound {
				sk.close()
			}
		}
	}()
	naive := bugs.On(bugs.DropOnReload) && !initial
	if naive {
		// The bug: tear everything down, then bind again.
		for _, old := range s.live {
			s.closeListener(old, true)
		}
		s.live = map[string]*liveListener{}
	}
	sockets := map[string]*socket{}
	for _, old := range s.live {
		sockets[old.addr] = old.sock
	}
	for _, lc := range cfg.Listeners {
		limits := lc.Limits
		if old := s.live[lc.Name]; old != nil && old.ident == listenerIdent(lc) {
			old.rt.Store(lrs[lc.Name])
			old.sock.ln.limits.Store(&limits)
			newLive[lc.Name] = old
			continue
		}
		sk := sockets[lc.Address]
		if sk == nil {
			raw, err := net.Listen("tcp", lc.Address)
			if err != nil {
				return fmt.Errorf("listener %q: %w", lc.Name, err)
			}
			sk = newSocket(raw, lc.Name, lc.Limits, s.m)
			bound = append(bound, sk)
		}
		sk.ln.limits.Store(&limits)
		ll := &liveListener{name: lc.Name, ident: listenerIdent(lc), addr: lc.Address, proto: lc.Protocol,
			sock: sk, gl: newGenListener(sk), conns: map[net.Conn]struct{}{}}
		ll.rt.Store(lrs[lc.Name])
		started = append(started, ll)
		newLive[lc.Name] = ll
	}

	// Commit.
	s.version++
	s.cur = &runtimeState{cfg: cfg, clusters: clusters, listeners: lrs, version: s.version}
	s.rtp.Store(s.cur)
	for _, ll := range started {
		s.serveListener(ll, cfg.Listeners)
	}
	inUse := map[*socket]bool{}
	for _, ll := range newLive {
		inUse[ll.sock] = true
	}
	for name, old := range s.live {
		if newLive[name] != old {
			closeSock := !inUse[old.sock]
			s.bg.Add(1)
			go func() { defer s.bg.Done(); s.drainListener(old, cfg.DrainTimeout.D(), closeSock) }()
		}
	}
	s.live = newLive
	for k, ep := range s.endpoints {
		if used[k] == nil {
			if naive {
				ep.close()
				continue
			}
			s.bg.Add(1)
			go func() { defer s.bg.Done(); drainEndpoint(ep, cfg.DrainTimeout.D()) }()
		}
	}
	s.endpoints = used
	s.budgets = budgets
	s.exportCerts(lrs)
	s.m.configVersion.With().Set(float64(s.version))
	if initial {
		s.m.lastReloadSuccess.With().Set(1)
		s.m.lastReloadTime.With().Set(float64(now.Unix()))
		s.m.reloads.With("applied").Inc()
	}
	s.log.Info("config applied", "version", s.version, "listeners", len(cfg.Listeners),
		"clusters", len(cfg.Clusters), "endpoints_new", len(created), "listeners_new", len(started), "sockets_new", len(bound),
		"took", time.Since(now).String())
	return nil
}

func healthyCount(cl *Cluster) int {
	n := 0
	for _, ep := range cl.endpoints {
		if ep.healthy.Load() {
			n++
		}
	}
	return n
}

func (s *Server) exportCerts(lrs map[string]*listenerRuntime) {
	for l, labels := range s.certLabel {
		for _, n := range labels {
			s.m.certNotAfter.Delete(l, n)
		}
	}
	s.certLabel = map[string][]string{}
	for name, lr := range lrs {
		if lr.certs == nil {
			continue
		}
		for sn, exp := range lr.certs.expiry {
			s.m.certNotAfter.With(name, sn).Set(float64(exp.Unix()))
			s.certLabel[name] = append(s.certLabel[name], sn)
		}
	}
}

// handshakeLog counts TLS handshake errors that net/http would log.
type handshakeLog struct {
	s    *Server
	name string
}

func (h handshakeLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "TLS handshake error") {
		h.s.m.tlsHandshakes.With(h.name).Inc()
	} else {
		h.s.log.Debug("http server", "listener", h.name, "msg", strings.TrimSpace(string(p)))
	}
	return len(p), nil
}

func (s *Server) serveListener(ll *liveListener, cfgs []config.Listener) {
	var lc config.Listener
	for _, c := range cfgs {
		if c.Name == ll.name {
			lc = c
		}
	}
	if ll.proto == "https" || ll.proto == "tls" {
		ll.tls = &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
				return ll.rt.Load().certs.get(h.ServerName), nil
			},
		}
		if ll.proto == "https" {
			ll.tls.NextProtos = []string{"http/1.1"}
		}
	}
	switch ll.proto {
	case "http", "https":
		ll.srv = &http.Server{
			Handler:                      s.httpHandler(ll),
			ReadHeaderTimeout:            lc.Timers.ReadHeader.D(),
			IdleTimeout:                  lc.Timers.Idle.D(),
			MaxHeaderBytes:               64 << 10,
			DisableGeneralOptionsHandler: true,
			ErrorLog:                     log.New(handshakeLog{s, ll.name}, "", 0),
			ConnContext: func(ctx context.Context, c net.Conn) context.Context {
				dc := &downConn{src: addrPortOf(c.RemoteAddr()), dst: addrPortOf(c.LocalAddr())}
				ll.downs.Store(c, dc)
				return context.WithValue(ctx, downKey{}, dc)
			},
			ConnState: func(c net.Conn, st http.ConnState) {
				switch st {
				case http.StateNew:
					ll.httpConns.Add(1)
				case http.StateClosed, http.StateHijacked:
					ll.httpConns.Add(-1)
					if v, ok := ll.downs.LoadAndDelete(c); ok {
						v.(*downConn).close()
					}
				}
			},
		}
		var ln net.Listener = ll.gl
		if ll.tls != nil {
			ln = tls.NewListener(ll.gl, ll.tls)
		}
		ll.serveDone = make(chan struct{})
		s.bg.Add(1)
		go func() { defer s.bg.Done(); defer close(ll.serveDone); _ = ll.srv.Serve(ln) }()
	case "tcp", "tls":
		s.bg.Add(1)
		go func() {
			defer s.bg.Done()
			for {
				c, err := ll.gl.Accept()
				if err != nil {
					return
				}
				if ll.tls != nil {
					c = tls.Server(c, ll.tls)
				}
				ll.wg.Add(1)
				go func() { defer ll.wg.Done(); s.serveTCP(ll, c) }()
			}
		}()
	}
}

// track registers an L4 connection pair for draining; call the result when done.
func (ll *liveListener) track(down, up net.Conn) func() {
	ll.mu.Lock()
	ll.conns[down] = struct{}{}
	ll.conns[up] = struct{}{}
	ll.mu.Unlock()
	return func() {
		ll.mu.Lock()
		delete(ll.conns, down)
		delete(ll.conns, up)
		ll.mu.Unlock()
	}
}

// drainListener stops this generation accepting, lets in-flight work finish
// for up to timeout, then closes whatever is left. The socket is closed only
// if no successor took it over.
func (s *Server) drainListener(ll *liveListener, timeout time.Duration, closeSock bool) {
	if closeSock {
		ll.sock.close()
	}
	start := time.Now()
	s.log.Info("draining listener", "listener", ll.name, "timeout", timeout.String())
	if ll.srv != nil {
		// Not http.Server.Shutdown: once it starts, net/http closes any
		// connection whose request it reads, without replying, even a new
		// connection's first request. Instead: stop accepting, wait for
		// Serve to return, then turn keep-alives off so every connection
		// closes after its next response, and wait for them to go.
		deadline := time.Now().Add(timeout)
		ll.gl.Close()
		select {
		case <-ll.serveDone:
		case <-time.After(timeout):
		}
		for {
			ll.srv.SetKeepAlivesEnabled(false) // also closes idle connections
			if ll.httpConns.Load() <= 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = ll.srv.Close()
	} else {
		ll.gl.Close()
		done := make(chan struct{})
		go func() { ll.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(timeout):
			ll.closeConns()
			<-done
		}
	}
	s.log.Info("listener drained", "listener", ll.name, "took", time.Since(start).String())
}

func (ll *liveListener) closeConns() {
	ll.mu.Lock()
	for c := range ll.conns {
		c.Close()
	}
	ll.mu.Unlock()
}

// closeListener closes immediately (no draining).
func (s *Server) closeListener(ll *liveListener, closeSock bool) {
	if closeSock {
		ll.sock.close()
	}
	if ll.srv != nil {
		_ = ll.srv.Close()
	} else {
		ll.gl.Close()
		ll.closeConns()
	}
}

func drainEndpoint(ep *Endpoint, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for ep.inflight.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	ep.close()
}

func (s *Server) readmitLoop() {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case now := <-t.C:
			for _, cl := range s.rtp.Load().clusters {
				for _, ep := range cl.endpoints {
					readmit(ep, cl.cfg.Outlier, now, s.log)
				}
			}
		}
	}
}

// Shutdown drains every listener (up to the drain timeout or ctx) and stops.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	timeout := s.cur.cfg.DrainTimeout.D()
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < timeout {
		timeout = time.Until(dl)
	}
	var wg sync.WaitGroup
	for _, ll := range s.live {
		wg.Add(1)
		go func() { defer wg.Done(); s.drainListener(ll, timeout, true) }()
	}
	s.live = map[string]*liveListener{}
	s.mu.Unlock()
	wg.Wait()
	return s.Close()
}

// Close stops everything immediately.
func (s *Server) Close() error {
	s.mu.Lock()
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	for _, ll := range s.live {
		s.closeListener(ll, true)
	}
	s.live = map[string]*liveListener{}
	for _, ep := range s.endpoints {
		ep.close()
	}
	s.mu.Unlock()
	var err error
	if s.admin != nil {
		err = s.admin.Close()
	}
	s.bg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}
