// Package config defines edge-lb's JSON configuration and validates it.
// Validation is strict: a reload that fails validation is rejected and the
// running config stays in place.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Duration is a time.Duration that reads "250ms" / "5s" from JSON.
type Duration time.Duration

// D returns the time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// UnmarshalJSON parses a Go duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"5s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v < 0 {
		return fmt.Errorf("negative duration %q", s)
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON writes the duration as a string.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// Config is the whole file.
type Config struct {
	// Admin is the address of the admin/metrics server. It is fixed at
	// startup; a reload can't move it.
	Admin string `json:"admin"`
	// DrainTimeout bounds how long removed listeners and endpoints keep
	// serving in-flight work after a reload.
	DrainTimeout Duration `json:"drain_timeout"`
	// ReloadHealthGate is how long a reload waits for new endpoints' first
	// health checks. A cluster with health checks and no healthy endpoint
	// after this rejects the reload.
	ReloadHealthGate Duration `json:"reload_health_gate"`

	Listeners []Listener `json:"listeners"`
	Clusters  []Cluster  `json:"clusters"`
}

// Listener accepts client connections.
type Listener struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	// Protocol: "http" (plain HTTP/1.1), "https" (TLS-terminated HTTP/1.1),
	// "tcp" (L4) or "tls" (TLS-terminated L4, routed by SNI).
	Protocol string `json:"protocol"`
	// Cluster is the default cluster (and the only one for "tcp").
	Cluster string `json:"cluster"`
	// Routes are tried in order before the default cluster (http/https/tls).
	Routes []Route     `json:"routes"`
	TLS    []TLSCert   `json:"tls"`
	Limits ConnLimits  `json:"limits"`
	Timers ListenTimer `json:"timeouts"`
}

// Route picks a cluster by SNI, Host header and/or path prefix. Empty fields match anything.
type Route struct {
	SNI        string `json:"sni"`
	Host       string `json:"host"`
	PathPrefix string `json:"path_prefix"`
	Cluster    string `json:"cluster"`
}

// TLSCert is one certificate. ServerNames are the SNI names it serves; the
// first cert is the default for clients that send no SNI or an unknown one.
type TLSCert struct {
	CertFile    string   `json:"cert_file"`
	KeyFile     string   `json:"key_file"`
	ServerNames []string `json:"server_names"`
}

// ConnLimits caps downstream connections. 0 means unlimited.
type ConnLimits struct {
	MaxConns      int `json:"max_conns"`
	MaxConnsPerIP int `json:"max_conns_per_ip"`
}

// ListenTimer holds downstream timeouts.
type ListenTimer struct {
	// ReadHeader bounds the TLS handshake and reading request headers (slowloris).
	ReadHeader Duration `json:"read_header"`
	// Idle closes keep-alive / TCP connections with no traffic.
	Idle Duration `json:"idle"`
	// Request bounds a whole HTTP request including retries.
	Request Duration `json:"request"`
}

// Cluster is a set of interchangeable backends.
type Cluster struct {
	Name      string   `json:"name"`
	Endpoints []string `json:"endpoints"`
	// LBPolicy: "least_request" (power of two choices), "round_robin" or "ring_hash".
	LBPolicy string `json:"lb_policy"`
	// HashKey for ring_hash: "client_ip" or "header:<Name>".
	HashKey string `json:"hash_key"`

	ConnectTimeout Duration `json:"connect_timeout"`
	// PerTryTimeout bounds waiting for response headers on one attempt.
	PerTryTimeout Duration `json:"per_try_timeout"`
	// MaxIdlePerEndpoint is the keep-alive pool size per endpoint.
	MaxIdlePerEndpoint int `json:"max_idle_per_endpoint"`
	// ProxyProtocol sends a PROXY v2 header on every upstream connection.
	ProxyProtocol bool `json:"proxy_protocol"`

	HealthCheck *HealthCheck `json:"health_check"`
	Outlier     *Outlier     `json:"outlier"`
	Retry       *Retry       `json:"retry"`
}

// HealthCheck configures active health checking.
type HealthCheck struct {
	Type               string   `json:"type"` // "tcp" or "http"
	Path               string   `json:"path"`
	Interval           Duration `json:"interval"`
	Timeout            Duration `json:"timeout"`
	HealthyThreshold   int      `json:"healthy_threshold"`
	UnhealthyThreshold int      `json:"unhealthy_threshold"`
}

// Outlier configures passive outlier ejection.
type Outlier struct {
	Consecutive5xx           int      `json:"consecutive_5xx"`
	ConsecutiveConnectErrors int      `json:"consecutive_connect_errors"`
	BaseEjection             Duration `json:"base_ejection"`
	MaxEjection              Duration `json:"max_ejection"`
	MaxEjectionPercent       int      `json:"max_ejection_percent"`
}

// Retry configures retries and the retry budget.
type Retry struct {
	MaxRetries int `json:"max_retries"`
	// On: any of "connect-failure", "5xx", "reset". 5xx and reset are only
	// retried for idempotent methods with a replayable body.
	On []string `json:"on"`
	// BudgetPercent: retries may add at most this % on top of requests,
	// measured over the last 10 s.
	BudgetPercent float64 `json:"budget_percent"`
	// MinRetriesPerSecond lets low-traffic clusters retry at all.
	MinRetriesPerSecond float64 `json:"min_retries_per_second"`
}

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse decodes (rejecting unknown fields), applies defaults and validates.
func Parse(b []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.defaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) defaults() {
	if c.DrainTimeout == 0 {
		c.DrainTimeout = Duration(30 * time.Second)
	}
	if c.ReloadHealthGate == 0 {
		c.ReloadHealthGate = Duration(5 * time.Second)
	}
	for i := range c.Listeners {
		l := &c.Listeners[i]
		if l.Timers.ReadHeader == 0 {
			l.Timers.ReadHeader = Duration(5 * time.Second)
		}
		if l.Timers.Idle == 0 {
			l.Timers.Idle = Duration(60 * time.Second)
		}
		if l.Timers.Request == 0 {
			l.Timers.Request = Duration(15 * time.Second)
		}
	}
	for i := range c.Clusters {
		cl := &c.Clusters[i]
		if cl.LBPolicy == "" {
			cl.LBPolicy = "least_request"
		}
		if cl.ConnectTimeout == 0 {
			cl.ConnectTimeout = Duration(1 * time.Second)
		}
		if cl.PerTryTimeout == 0 {
			cl.PerTryTimeout = Duration(5 * time.Second)
		}
		if cl.MaxIdlePerEndpoint == 0 {
			cl.MaxIdlePerEndpoint = 64
		}
		if h := cl.HealthCheck; h != nil {
			if h.Interval == 0 {
				h.Interval = Duration(time.Second)
			}
			if h.Timeout == 0 {
				h.Timeout = Duration(500 * time.Millisecond)
			}
			if h.HealthyThreshold == 0 {
				h.HealthyThreshold = 2
			}
			if h.UnhealthyThreshold == 0 {
				h.UnhealthyThreshold = 3
			}
			if h.Type == "http" && h.Path == "" {
				h.Path = "/healthz"
			}
		}
		if o := cl.Outlier; o != nil {
			if o.BaseEjection == 0 {
				o.BaseEjection = Duration(30 * time.Second)
			}
			if o.MaxEjection == 0 {
				o.MaxEjection = Duration(5 * time.Minute)
			}
			if o.MaxEjectionPercent == 0 {
				o.MaxEjectionPercent = 50
			}
		}
		if r := cl.Retry; r != nil {
			if len(r.On) == 0 {
				r.On = []string{"connect-failure"}
			}
			if r.BudgetPercent == 0 {
				r.BudgetPercent = 20
			}
			if r.MinRetriesPerSecond == 0 {
				r.MinRetriesPerSecond = 3
			}
		}
	}
}

func validHostPort(s string) error {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return err
	}
	if host == "" {
		return errors.New("empty host (use 0.0.0.0 to listen on all interfaces)")
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 0 || p > 65535 {
		return fmt.Errorf("bad port %q", port)
	}
	return nil
}

// Validate checks the whole config and returns every problem it finds.
func (c *Config) Validate() error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }

	if c.Admin == "" {
		bad("admin: required")
	} else if err := validHostPort(c.Admin); err != nil {
		bad("admin %q: %v", c.Admin, err)
	}

	clusters := map[string]bool{}
	for i, cl := range c.Clusters {
		where := fmt.Sprintf("clusters[%d] %q", i, cl.Name)
		if cl.Name == "" {
			bad("%s: name required", where)
		}
		if clusters[cl.Name] {
			bad("%s: duplicate cluster name", where)
		}
		clusters[cl.Name] = true
		if len(cl.Endpoints) == 0 {
			bad("%s: at least one endpoint required", where)
		}
		seen := map[string]bool{}
		for _, e := range cl.Endpoints {
			if err := validHostPort(e); err != nil {
				bad("%s: endpoint %q: %v", where, e, err)
			} else if _, p, _ := net.SplitHostPort(e); p == "0" {
				bad("%s: endpoint %q: port 0", where, e)
			}
			if seen[e] {
				bad("%s: duplicate endpoint %q", where, e)
			}
			seen[e] = true
		}
		switch cl.LBPolicy {
		case "least_request", "round_robin":
		case "ring_hash":
			if cl.HashKey != "client_ip" && !strings.HasPrefix(cl.HashKey, "header:") {
				bad("%s: ring_hash needs hash_key \"client_ip\" or \"header:<Name>\"", where)
			}
		default:
			bad("%s: unknown lb_policy %q", where, cl.LBPolicy)
		}
		if h := cl.HealthCheck; h != nil {
			if h.Type != "tcp" && h.Type != "http" {
				bad("%s: health_check.type must be tcp or http", where)
			}
			if h.Timeout > h.Interval {
				bad("%s: health_check.timeout exceeds interval", where)
			}
		}
		if o := cl.Outlier; o != nil {
			if o.MaxEjectionPercent < 0 || o.MaxEjectionPercent > 100 {
				bad("%s: outlier.max_ejection_percent out of range", where)
			}
		}
		if r := cl.Retry; r != nil {
			if r.MaxRetries < 0 || r.MaxRetries > 5 {
				bad("%s: retry.max_retries must be 0..5", where)
			}
			for _, on := range r.On {
				if on != "connect-failure" && on != "5xx" && on != "reset" {
					bad("%s: retry.on: unknown %q", where, on)
				}
			}
			if r.BudgetPercent < 0 || r.BudgetPercent > 100 {
				bad("%s: retry.budget_percent must be 0..100", where)
			}
		}
	}

	names := map[string]bool{}
	addrs := map[string]bool{}
	for i, l := range c.Listeners {
		where := fmt.Sprintf("listeners[%d] %q", i, l.Name)
		if l.Name == "" {
			bad("%s: name required", where)
		}
		if names[l.Name] {
			bad("%s: duplicate listener name", where)
		}
		names[l.Name] = true
		if err := validHostPort(l.Address); err != nil {
			bad("%s: address %q: %v", where, l.Address, err)
		}
		if _, port, _ := net.SplitHostPort(l.Address); port != "0" && (addrs[l.Address] || l.Address == c.Admin) {
			bad("%s: address %q already in use", where, l.Address)
		}
		addrs[l.Address] = true
		switch l.Protocol {
		case "http", "https", "tcp", "tls":
		default:
			bad("%s: protocol must be http, https, tcp or tls", where)
		}
		tlsProto := l.Protocol == "https" || l.Protocol == "tls"
		if tlsProto && len(l.TLS) == 0 {
			bad("%s: %s listener needs at least one tls cert", where, l.Protocol)
		}
		if !tlsProto && len(l.TLS) > 0 {
			bad("%s: tls certs on a %s listener", where, l.Protocol)
		}
		for j, t := range l.TLS {
			if t.CertFile == "" || t.KeyFile == "" {
				bad("%s: tls[%d]: cert_file and key_file required", where, j)
			}
		}
		if l.Cluster == "" && len(l.Routes) == 0 {
			bad("%s: needs a cluster or routes", where)
		}
		if l.Cluster != "" && !clusters[l.Cluster] {
			bad("%s: unknown cluster %q", where, l.Cluster)
		}
		if l.Protocol == "tcp" && len(l.Routes) > 0 {
			bad("%s: tcp listeners can't route (no SNI or Host); use protocol tls", where)
		}
		for j, r := range l.Routes {
			if !clusters[r.Cluster] {
				bad("%s: routes[%d]: unknown cluster %q", where, j, r.Cluster)
			}
			if l.Protocol == "tls" && (r.Host != "" || r.PathPrefix != "") {
				bad("%s: routes[%d]: tls (L4) routes can match only sni", where, j)
			}
		}
		if l.Limits.MaxConns < 0 || l.Limits.MaxConnsPerIP < 0 {
			bad("%s: negative connection limit", where)
		}
	}
	return errors.Join(errs...)
}
