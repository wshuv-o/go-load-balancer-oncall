// Package backend is a test backend with switchable faults: added latency,
// a 5xx rate and a failing health check. It optionally requires PROXY v2.
// The game day runs it as a real process (cmd/backend); tests run it in-process.
package backend

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/proxyproto"
)

// Faults are what the backend is currently doing wrong.
type Faults struct {
	Latency     time.Duration `json:"latency"`
	ErrorRate   float64       `json:"error_rate"`
	HealthzFail bool          `json:"healthz_fail"`
}

// Backend serves HTTP or TCP echo.
type Backend struct {
	ID            string
	ProxyProtocol bool

	faults   atomic.Pointer[Faults]
	Requests atomic.Int64
	Errors   atomic.Int64

	mu      sync.Mutex
	clients map[string]int // client address as seen (PROXY or socket), for tests
	ln      net.Listener
	srv     *http.Server
}

// New returns a backend with no faults.
func New(id string, proxyProtocol bool) *Backend {
	b := &Backend{ID: id, ProxyProtocol: proxyProtocol, clients: map[string]int{}}
	b.faults.Store(&Faults{})
	return b
}

// SetFaults replaces the current faults.
func (b *Backend) SetFaults(f Faults) { b.faults.Store(&f) }

// Faults returns the current faults.
func (b *Backend) Faults() Faults { return *b.faults.Load() }

// ClientIPs returns how many requests or connections came from each client IP.
func (b *Backend) ClientIPs() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]int{}
	for k, v := range b.clients {
		out[k] = v
	}
	return out
}

func (b *Backend) seen(remote string) {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	b.mu.Lock()
	b.clients[host]++
	b.mu.Unlock()
}

func (b *Backend) wrap(ln net.Listener) net.Listener {
	if b.ProxyProtocol {
		return &proxyproto.Listener{Listener: ln, HeaderTimeout: 5 * time.Second}
	}
	return ln
}

// Response is the JSON body of a successful request.
type Response struct {
	Backend string `json:"backend"`
	Client  string `json:"client"`
	XFF     string `json:"xff,omitempty"`
	Path    string `json:"path"`
}

// Handler is the HTTP handler (exported for tests that want httptest).
func (b *Backend) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if b.Faults().HealthzFail {
			http.Error(w, "unhealthy (fault injected)", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		b.Requests.Add(1)
		b.seen(r.RemoteAddr)
		f := b.Faults()
		delay := f.Latency
		if d, err := time.ParseDuration(r.URL.Query().Get("sleep")); err == nil {
			delay += d
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if f.ErrorRate > 0 && rand.Float64() < f.ErrorRate {
			b.Errors.Add(1)
			http.Error(w, "injected failure from "+b.ID, http.StatusServiceUnavailable)
			return
		}
		if r.Body != nil {
			io.Copy(io.Discard, r.Body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Backend", b.ID)
		json.NewEncoder(w).Encode(Response{Backend: b.ID, Client: r.RemoteAddr, XFF: r.Header.Get("X-Forwarded-For"), Path: r.URL.Path})
	})
	return mux
}

// ServeHTTP listens on addr and serves HTTP until Close.
func (b *Backend) ServeHTTP(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	b.ln = b.wrap(ln)
	b.srv = &http.Server{Handler: b.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 120 * time.Second}
	go b.srv.Serve(b.ln)
	return nil
}

// ServeTCP listens on addr and, for each connection, writes
// "backend=<id> client=<addr>\n" and then echoes everything back.
func (b *Backend) ServeTCP(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	b.ln = b.wrap(ln)
	go func() {
		for {
			c, err := b.ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b.Requests.Add(1)
				b.seen(c.RemoteAddr().String())
				fmt.Fprintf(c, "backend=%s client=%s\n", b.ID, c.RemoteAddr())
				io.Copy(c, c)
			}()
		}
	}()
	return nil
}

// Addr returns the bound address.
func (b *Backend) Addr() string { return b.ln.Addr().String() }

// Close stops serving.
func (b *Backend) Close() error {
	if b.srv != nil {
		return b.srv.Close()
	}
	if b.ln != nil {
		return b.ln.Close()
	}
	return nil
}

// AdminHandler controls faults over HTTP:
//
//	POST /fault?latency=500ms&error_rate=0.3&healthz=fail   (unset params are cleared)
//	POST /fault/clear
//	GET  /stats
func (b *Backend) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /fault", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var f Faults
		if v := q.Get("latency"); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			f.Latency = d
		}
		if v := q.Get("error_rate"); v != "" {
			x, err := strconv.ParseFloat(v, 64)
			if err != nil || x < 0 || x > 1 {
				http.Error(w, "error_rate must be 0..1", 400)
				return
			}
			f.ErrorRate = x
		}
		f.HealthzFail = q.Get("healthz") == "fail"
		b.SetFaults(f)
		json.NewEncoder(w).Encode(f)
	})
	mux.HandleFunc("POST /fault/clear", func(w http.ResponseWriter, r *http.Request) {
		b.SetFaults(Faults{})
		json.NewEncoder(w).Encode(Faults{})
	})
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"id": b.ID, "requests": b.Requests.Load(),
			"errors": b.Errors.Load(), "faults": b.Faults(), "clients": b.ClientIPs()})
	})
	return mux
}
