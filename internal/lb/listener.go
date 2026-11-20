package lb

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/bugs"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/config"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/metrics"
)

// limitListener enforces max_conns and max_conns_per_ip at accept time and
// survives EMFILE: it counts the error, backs off and keeps accepting
// instead of spinning or returning.
type limitListener struct {
	net.Listener
	name   string
	limits atomic.Pointer[config.ConnLimits]
	closed atomic.Bool

	mu    sync.Mutex
	total int
	perIP map[string]int

	active    *metrics.Gauge
	rejTotal  *metrics.Counter
	rejPerIP  *metrics.Counter
	errEMFILE *metrics.Counter
	errOther  *metrics.Counter
}

func newLimitListener(inner net.Listener, name string, limits config.ConnLimits, m *lbMetrics) *limitListener {
	l := &limitListener{Listener: inner, name: name, perIP: map[string]int{},
		active:    m.downConns.With(name),
		rejTotal:  m.downRejected.With(name, "max_conns"),
		rejPerIP:  m.downRejected.With(name, "max_conns_per_ip"),
		errEMFILE: m.acceptErrors.With(name, "emfile"),
		errOther:  m.acceptErrors.With(name, "other"),
	}
	l.limits.Store(&limits)
	return l
}

func (l *limitListener) Close() error {
	l.closed.Store(true)
	return l.Listener.Close()
}

func (l *limitListener) Accept() (net.Conn, error) {
	backoff := 5 * time.Millisecond
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			if l.closed.Load() || errors.Is(err, net.ErrClosed) {
				return nil, err
			}
			if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
				l.errEMFILE.Inc()
			} else {
				l.errOther.Inc()
			}
			time.Sleep(backoff)
			if backoff *= 2; backoff > time.Second {
				backoff = time.Second
			}
			continue
		}
		backoff = 5 * time.Millisecond
		ip := clientIPOf(c.RemoteAddr().String())
		lim := l.limits.Load()
		l.mu.Lock()
		switch {
		case lim.MaxConns > 0 && l.total >= lim.MaxConns:
			l.mu.Unlock()
			l.rejTotal.Inc()
			c.Close()
			continue
		case lim.MaxConnsPerIP > 0 && l.perIP[ip] >= lim.MaxConnsPerIP && !bugs.On(bugs.NoPerIPLimit):
			l.mu.Unlock()
			l.rejPerIP.Inc()
			c.Close()
			continue
		}
		l.total++
		l.perIP[ip]++
		l.mu.Unlock()
		l.active.Add(1)
		return &countedConn{Conn: c, l: l, ip: ip}, nil
	}
}

func (l *limitListener) release(ip string) {
	l.mu.Lock()
	l.total--
	if l.perIP[ip]--; l.perIP[ip] <= 0 {
		delete(l.perIP, ip)
	}
	l.mu.Unlock()
	l.active.Add(-1)
}

type countedConn struct {
	net.Conn
	l    *limitListener
	ip   string
	once sync.Once
}

func (c *countedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { c.l.release(c.ip) })
	return err
}

// CloseWrite half-closes if the underlying conn supports it.
func (c *countedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// certStore picks a certificate by SNI: exact name, then wildcard, then the
// first cert as default.
type certStore struct {
	certs  []*tls.Certificate
	byName map[string]*tls.Certificate
	expiry map[string]time.Time // server_name label -> NotAfter
}

func loadCerts(certs []config.TLSCert, now time.Time) (*certStore, error) {
	cs := &certStore{byName: map[string]*tls.Certificate{}, expiry: map[string]time.Time{}}
	for i, c := range certs {
		kp, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("tls[%d]: %w", i, err)
		}
		leaf, err := x509.ParseCertificate(kp.Certificate[0])
		if err != nil {
			return nil, fmt.Errorf("tls[%d]: %w", i, err)
		}
		kp.Leaf = leaf
		if now.After(leaf.NotAfter) {
			return nil, fmt.Errorf("tls[%d] %s: certificate expired at %s", i, c.CertFile, leaf.NotAfter.Format(time.RFC3339))
		}
		names := c.ServerNames
		if len(names) == 0 {
			names = leaf.DNSNames
		}
		for _, n := range names {
			probe := n
			if strings.HasPrefix(n, "*.") {
				probe = "probe" + n[1:] // a name the wildcard must cover
			}
			if err := leaf.VerifyHostname(probe); err != nil {
				return nil, fmt.Errorf("tls[%d]: certificate does not cover server name %q: %w", i, n, err)
			}
			cs.byName[strings.ToLower(n)] = &kp
		}
		label := leaf.Subject.CommonName
		if len(names) > 0 {
			label = names[0]
		}
		cs.expiry[label] = leaf.NotAfter
		cs.certs = append(cs.certs, &kp)
	}
	return cs, nil
}

func (cs *certStore) get(sni string) *tls.Certificate {
	sni = strings.ToLower(sni)
	if c, ok := cs.byName[sni]; ok {
		return c
	}
	if i := strings.IndexByte(sni, '.'); i > 0 {
		if c, ok := cs.byName["*"+sni[i:]]; ok {
			return c
		}
	}
	return cs.certs[0]
}

// socket is one bound listening socket. A single acceptor goroutine feeds
// accepted connections to whichever server generation is current, so a
// reload that changes a listener's timeouts or protocol hands the socket
// over instead of closing it: nothing queued in the kernel's accept backlog
// is reset.
type socket struct {
	ln     *limitListener
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newSocket(raw net.Listener, name string, limits config.ConnLimits, m *lbMetrics) *socket {
	s := &socket{ln: newLimitListener(raw, name, limits, m), ch: make(chan net.Conn), closed: make(chan struct{})}
	go func() {
		defer close(s.ch)
		for {
			c, err := s.ln.Accept()
			if err != nil {
				return
			}
			select {
			case s.ch <- c:
			case <-s.closed:
				c.Close()
				return
			}
		}
	}()
	return s
}

func (s *socket) close() {
	s.once.Do(func() { close(s.closed) })
	s.ln.Close()
}

// genListener is one server generation's view of a socket. Closing it stops
// that generation accepting without closing the socket.
type genListener struct {
	s    *socket
	done chan struct{}
	once sync.Once
}

func newGenListener(s *socket) *genListener { return &genListener{s: s, done: make(chan struct{})} }

func (g *genListener) Accept() (net.Conn, error) {
	select {
	case <-g.done:
		return nil, net.ErrClosed
	default:
	}
	select {
	case c, ok := <-g.s.ch:
		if !ok {
			return nil, net.ErrClosed
		}
		return c, nil
	case <-g.done:
		return nil, net.ErrClosed
	}
}

func (g *genListener) Close() error {
	g.once.Do(func() { close(g.done) })
	return nil
}

func (g *genListener) Addr() net.Addr { return g.s.ln.Addr() }
