package lb

import (
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/bugs"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/config"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/metrics"
)

// Cluster is the runtime form of a config cluster. A new Cluster is built
// on every reload; its Endpoints and RetryBudget may be shared with the
// previous one.
type Cluster struct {
	cfg       config.Cluster
	endpoints []*Endpoint
	budget    *RetryBudget
	ring      []ringPoint
	rr        atomic.Uint64
	mu        sync.Mutex // serializes ejection decisions
	log       *slog.Logger
	m         *lbMetrics
	retryOn   map[string]bool
	noHealthy *metrics.Counter
}

type ringPoint struct {
	hash uint64
	ep   *Endpoint
}

const vnodesPerEndpoint = 160

func newCluster(cfg config.Cluster, eps []*Endpoint, budget *RetryBudget, m *lbMetrics, log *slog.Logger) *Cluster {
	c := &Cluster{cfg: cfg, endpoints: eps, budget: budget, m: m, log: log, retryOn: map[string]bool{},
		noHealthy: m.noHealthy.With(cfg.Name)}
	if cfg.Retry != nil {
		for _, on := range cfg.Retry.On {
			c.retryOn[on] = true
		}
	}
	if cfg.LBPolicy == "ring_hash" {
		for _, ep := range eps {
			for i := 0; i < vnodesPerEndpoint; i++ {
				c.ring = append(c.ring, ringPoint{hash64(ep.Addr + "#" + strconv.Itoa(i)), ep})
			}
		}
		sort.Slice(c.ring, func(i, j int) bool { return c.ring[i].hash < c.ring[j].hash })
	}
	return c
}

func hash64(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	// fnv's low bits mix poorly for short similar keys; finalize (splitmix64).
	x := h.Sum64()
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

func contains(eps []*Endpoint, ep *Endpoint) bool {
	for _, e := range eps {
		if e == ep {
			return true
		}
	}
	return false
}

// pick chooses an endpoint, preferring ones not in tried. hashKey is used by
// ring_hash. It returns nil if nothing can take traffic.
func (c *Cluster) pick(hashKey string, tried []*Endpoint) *Endpoint {
	var buf [16]*Endpoint
	cands := buf[:0]
	for _, ep := range c.endpoints {
		if ep.available() && !contains(tried, ep) {
			cands = append(cands, ep)
		}
	}
	if len(cands) == 0 && len(tried) > 0 {
		for _, ep := range c.endpoints {
			if ep.available() {
				cands = append(cands, ep)
			}
		}
	}
	if len(cands) == 0 {
		// Panic mode: if ejection has removed everything that is still
		// healthy, ignore ejection rather than fail every request.
		for _, ep := range c.endpoints {
			if ep.healthy.Load() && !ep.drained.Load() {
				cands = append(cands, ep)
			}
		}
	}
	switch len(cands) {
	case 0:
		return nil
	case 1:
		return cands[0]
	}
	switch c.cfg.LBPolicy {
	case "round_robin":
		return cands[c.rr.Add(1)%uint64(len(cands))]
	case "ring_hash":
		if hashKey != "" {
			return c.ringLookup(hashKey, cands)
		}
		return cands[rand.IntN(len(cands))]
	default: // least_request: power of two choices
		i := rand.IntN(len(cands))
		j := rand.IntN(len(cands) - 1)
		if j >= i {
			j++
		}
		a, b := cands[i], cands[j]
		if bugs.On(bugs.P2CIgnoresLoad) {
			return a
		}
		if b.inflight.Load() < a.inflight.Load() {
			return b
		}
		return a
	}
}

func (c *Cluster) ringLookup(key string, cands []*Endpoint) *Endpoint {
	h := hash64(key)
	i := sort.Search(len(c.ring), func(i int) bool { return c.ring[i].hash >= h })
	for n := 0; n < len(c.ring); n++ {
		p := c.ring[(i+n)%len(c.ring)]
		if contains(cands, p.ep) {
			return p.ep
		}
	}
	return cands[0]
}

// hashKeyFor extracts the ring_hash key from a request (r may be nil for L4).
func (c *Cluster) hashKeyFor(r *http.Request, clientIP string) string {
	if c.cfg.LBPolicy != "ring_hash" {
		return ""
	}
	if c.cfg.HashKey == "client_ip" {
		return clientIP
	}
	if r != nil && len(c.cfg.HashKey) > len("header:") {
		return r.Header.Get(c.cfg.HashKey[len("header:"):])
	}
	return ""
}

// observe feeds one attempt's result to passive outlier detection.
func (c *Cluster) observe(ep *Endpoint, result int) {
	ep.results[result].Inc()
	o := c.cfg.Outlier
	if o == nil {
		return
	}
	switch result {
	case res5xx, resTimeout, resReset:
		ep.consecConn.Store(0)
		if n := ep.consec5xx.Add(1); o.Consecutive5xx > 0 && int(n) >= o.Consecutive5xx {
			c.eject(ep, "consecutive_5xx")
		}
	case resConnectError:
		if n := ep.consecConn.Add(1); o.ConsecutiveConnectErrors > 0 && int(n) >= o.ConsecutiveConnectErrors {
			c.eject(ep, "consecutive_connect_errors")
		}
	default:
		ep.consec5xx.Store(0)
		ep.consecConn.Store(0)
	}
}

func (c *Cluster) eject(ep *Endpoint, reason string) {
	o := c.cfg.Outlier
	c.mu.Lock()
	defer c.mu.Unlock()
	if ep.ejected.Load() {
		return
	}
	ejected := 0
	for _, e := range c.endpoints {
		if e.ejected.Load() {
			ejected++
		}
	}
	limit := len(c.endpoints) * o.MaxEjectionPercent / 100
	if limit < 1 {
		limit = 1
	}
	if ejected >= limit {
		return
	}
	ep.mu.Lock()
	ep.ejectCount++
	d := time.Duration(ep.ejectCount) * o.BaseEjection.D()
	if d > o.MaxEjection.D() {
		d = o.MaxEjection.D()
	}
	now := time.Now()
	ep.ejectedUntil = now.Add(d)
	ep.lastChange = now
	n := ep.ejectCount
	ep.mu.Unlock()
	ep.consec5xx.Store(0)
	ep.consecConn.Store(0)
	ep.ejected.Store(true)
	c.m.ejections.With(c.cfg.Name, ep.Addr, reason).Inc()
	c.log.Warn("endpoint ejected", "cluster", c.cfg.Name, "endpoint", ep.Addr, "reason", reason,
		"for", d.String(), "eject_count", n)
}

// readmit re-admits ejected endpoints whose time is up, and decays the
// ejection multiplier of endpoints that have stayed in.
func readmit(ep *Endpoint, o *config.Outlier, now time.Time, log *slog.Logger) {
	if o == nil {
		return
	}
	ep.mu.Lock()
	defer ep.mu.Unlock()
	if ep.ejected.Load() {
		if now.Before(ep.ejectedUntil) || bugs.On(bugs.NeverReadmit) {
			return
		}
		ep.ejected.Store(false)
		ep.lastChange = now
		log.Info("endpoint re-admitted", "cluster", ep.Cluster, "endpoint", ep.Addr)
		return
	}
	if ep.ejectCount > 0 && now.Sub(ep.lastChange) >= o.BaseEjection.D() {
		ep.ejectCount--
		ep.lastChange = now
	}
}

// RetryBudget allows retries up to a percentage of recent requests, plus a
// small floor, over a sliding 10 s window. Retries beyond it are refused, so
// a failing backend can't turn into a retry storm.
type RetryBudget struct {
	mu        sync.Mutex
	percent   float64
	minPerSec float64
	buckets   [budgetWindow]budgetBucket
	exhausted *metrics.Counter
}

const budgetWindow = 10

type budgetBucket struct {
	sec      int64
	requests float64
	retries  float64
}

func newRetryBudget(r *config.Retry, exhausted *metrics.Counter) *RetryBudget {
	b := &RetryBudget{percent: 20, minPerSec: 3, exhausted: exhausted}
	b.update(r)
	return b
}

func (b *RetryBudget) update(r *config.Retry) {
	if r == nil {
		return
	}
	b.mu.Lock()
	b.percent, b.minPerSec = r.BudgetPercent, r.MinRetriesPerSecond
	b.mu.Unlock()
}

func (b *RetryBudget) bucket(now int64) *budgetBucket {
	bk := &b.buckets[now%budgetWindow]
	if bk.sec != now {
		*bk = budgetBucket{sec: now}
	}
	return bk
}

// Deposit records one original request.
func (b *RetryBudget) Deposit() {
	now := time.Now().Unix()
	b.mu.Lock()
	b.bucket(now).requests++
	b.mu.Unlock()
}

func (b *RetryBudget) remainingLocked(now int64) float64 {
	var req, ret float64
	for i := range b.buckets {
		if bk := &b.buckets[i]; now-bk.sec < budgetWindow {
			req += bk.requests
			ret += bk.retries
		}
	}
	return b.minPerSec*budgetWindow + b.percent/100*req - ret
}

// TryRetry reports whether one more retry fits the budget, and if so spends it.
func (b *RetryBudget) TryRetry() bool {
	now := time.Now().Unix()
	b.mu.Lock()
	defer b.mu.Unlock()
	if !bugs.On(bugs.NoRetryBudget) && b.remainingLocked(now) < 1 {
		b.exhausted.Inc()
		return false
	}
	b.bucket(now).retries++
	return true
}

// Remaining returns how many retries the budget allows now.
func (b *RetryBudget) Remaining() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.remainingLocked(time.Now().Unix())
}

func clientIPOf(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}
