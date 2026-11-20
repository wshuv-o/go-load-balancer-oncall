package lb

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/config"
)

// maxReplayBody is the largest request body buffered so it can be retried.
// Bigger (or chunked) bodies are streamed and never retried.
const maxReplayBody = 64 << 10

// listenerRuntime is one listener's routing table for one config version.
type listenerRuntime struct {
	cfg    config.Listener
	def    *Cluster
	routes []routeRT
	certs  *certStore
	stats  map[string]*routeStats // by cluster name; "" = no route
}

type routeRT struct {
	cfg config.Route
	cl  *Cluster
}

func stripPort(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

func (lr *listenerRuntime) match(sni, host, path string) *Cluster {
	host = strings.ToLower(stripPort(host))
	for _, rt := range lr.routes {
		r := rt.cfg
		if r.SNI != "" && !strings.EqualFold(r.SNI, sni) {
			continue
		}
		if r.Host != "" && !strings.EqualFold(r.Host, host) {
			continue
		}
		if r.PathPrefix != "" && !strings.HasPrefix(path, r.PathPrefix) {
			continue
		}
		return rt.cl
	}
	return lr.def
}

// downConn is per-client-connection state. With PROXY protocol on, upstream
// connections are private to one client connection (the header names one
// client), like HAProxy's send-proxy without connection reuse.
type downConn struct {
	src, dst netip.AddrPort
	mu       sync.Mutex
	ts       map[*Endpoint]*http.Transport
}

func (d *downConn) transport(ep *Endpoint) *http.Transport {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ts == nil {
		d.ts = map[*Endpoint]*http.Transport{}
	}
	t := d.ts[ep]
	if t == nil {
		t = ep.newTransport(&ppHeader{src: d.src, dst: d.dst})
		d.ts[ep] = t
	}
	return t
}

func (d *downConn) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, t := range d.ts {
		t.CloseIdleConnections()
	}
	d.ts = nil
}

type downKey struct{}

func addrPortOf(a net.Addr) netip.AddrPort {
	if ta, ok := a.(*net.TCPAddr); ok {
		ap := ta.AddrPort()
		return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	}
	ap, _ := netip.ParseAddrPort(a.String())
	return ap
}

var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func removeHopHeaders(h http.Header) {
	for _, f := range h.Values("Connection") {
		for _, k := range strings.Split(f, ",") {
			if k = strings.TrimSpace(k); k != "" {
				h.Del(k)
			}
		}
	}
	for _, k := range hopHeaders {
		h.Del(k)
	}
}

func idempotent(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete, http.MethodTrace:
		return true
	}
	return false
}

var bufPool = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Edge-LB-Error", msg)
	w.WriteHeader(code)
	io.WriteString(w, msg+"\n")
}

func (s *Server) httpHandler(ll *liveListener) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		lr := ll.rt.Load()
		sni := ""
		if r.TLS != nil {
			sni = r.TLS.ServerName
		}
		cl := lr.match(sni, r.Host, r.URL.Path)
		if cl == nil {
			writeErr(w, http.StatusNotFound, "no route")
			lr.stats[""].record(http.StatusNotFound, time.Since(start))
			return
		}
		code, aborted := s.proxyHTTP(w, r, lr, cl)
		lr.stats[cl.cfg.Name].record(code, time.Since(start))
		if aborted {
			// The upstream body broke after headers were sent: abort the
			// client connection so it can't mistake a truncated body for a
			// complete one.
			panic(http.ErrAbortHandler)
		}
	})
}

// proxyHTTP forwards r to cl with retries and returns the status the client
// saw (502 if the body was cut off) and whether the response was aborted.
func (s *Server) proxyHTTP(w http.ResponseWriter, r *http.Request, lr *listenerRuntime, cl *Cluster) (int, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), lr.cfg.Timers.Request.D())
	defer cancel()

	var body []byte
	replayable := true
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		if r.ContentLength > 0 && r.ContentLength <= maxReplayBody {
			b, err := io.ReadAll(io.LimitReader(r.Body, maxReplayBody+1))
			if err != nil || int64(len(b)) != r.ContentLength {
				writeErr(w, http.StatusBadRequest, "reading request body")
				return http.StatusBadRequest, false
			}
			body = b
		} else {
			replayable = false
		}
	}
	idem := idempotent(r.Method)
	dc, _ := r.Context().Value(downKey{}).(*downConn)
	clientIP := clientIPOf(r.RemoteAddr)
	hashKey := cl.hashKeyFor(r, clientIP)
	maxRetries := 0
	if cl.cfg.Retry != nil {
		maxRetries = cl.cfg.Retry.MaxRetries
	}
	cl.budget.Deposit()

	var triedBuf [8]*Endpoint
	tried := triedBuf[:0]
	for attempt := 0; ; attempt++ {
		ep := cl.pick(hashKey, tried)
		if ep == nil {
			cl.noHealthy.Inc()
			writeErr(w, http.StatusServiceUnavailable, "no healthy upstream")
			return http.StatusServiceUnavailable, false
		}
		tried = append(tried, ep)
		out := outRequest(ctx, r, ep, body, replayable, clientIP)
		tr := ep.transport
		if dc != nil && ep.cfg.ProxyProtocol {
			tr = dc.transport(ep)
		}
		ep.inflight.Add(1)
		t0 := time.Now()
		resp, err := tr.RoundTrip(out)
		ep.duration.Observe(time.Since(t0).Seconds())
		res := classify(err, resp)
		cl.observe(ep, res)

		retryable := false
		switch res {
		case resConnectError:
			retryable = cl.retryOn["connect-failure"] && replayable
		case res5xx:
			retryable = cl.retryOn["5xx"] && idem && replayable
		case resTimeout, resReset:
			retryable = cl.retryOn["reset"] && idem && replayable
		}
		if retryable && ctx.Err() == nil && attempt < maxRetries && cl.budget.TryRetry() {
			if resp != nil {
				io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
			}
			ep.inflight.Add(-1)
			s.m.retries.With(cl.cfg.Name, resultNames[res]).Inc()
			continue
		}
		if err != nil {
			ep.inflight.Add(-1)
			code := http.StatusBadGateway
			switch {
			case r.Context().Err() != nil:
				code = 499 // client gave up; not the LB's or the backend's failure
			case res == resTimeout:
				code = http.StatusGatewayTimeout
			}
			writeErr(w, code, "upstream "+resultNames[res])
			return code, false
		}
		code, aborted := copyResponse(w, resp)
		ep.inflight.Add(-1)
		return code, aborted
	}
}

func outRequest(ctx context.Context, r *http.Request, ep *Endpoint, body []byte, replayable bool, clientIP string) *http.Request {
	out := r.Clone(ctx)
	out.RequestURI = ""
	out.URL.Scheme = "http"
	out.URL.Host = ep.Addr
	out.Host = r.Host
	out.Close = false
	switch {
	case body != nil:
		out.Body = io.NopCloser(bytes.NewReader(body))
		out.ContentLength = int64(len(body))
	case replayable:
		out.Body = http.NoBody
		out.ContentLength = 0
	}
	removeHopHeaders(out.Header)
	if prior := out.Header.Values("X-Forwarded-For"); len(prior) > 0 {
		out.Header.Set("X-Forwarded-For", strings.Join(prior, ", ")+", "+clientIP)
	} else {
		out.Header.Set("X-Forwarded-For", clientIP)
	}
	if r.TLS != nil {
		out.Header.Set("X-Forwarded-Proto", "https")
	} else {
		out.Header.Set("X-Forwarded-Proto", "http")
	}
	return out
}

func copyResponse(w http.ResponseWriter, resp *http.Response) (int, bool) {
	defer resp.Body.Close()
	removeHopHeaders(resp.Header)
	h := w.Header()
	for k, vv := range resp.Header {
		h[k] = vv
	}
	w.WriteHeader(resp.StatusCode)
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := *bp
	flush := resp.ContentLength == -1
	rc := http.NewResponseController(w)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return 499, false // client went away mid-response
			}
			if flush {
				_ = rc.Flush()
			}
		}
		if err == io.EOF {
			return resp.StatusCode, false
		}
		if err != nil {
			return http.StatusBadGateway, true
		}
	}
}
