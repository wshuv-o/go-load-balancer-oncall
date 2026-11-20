package lb

import (
	"runtime"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/metrics"
)

// Version is stamped into edgelb_build_info.
var Version = "dev"

// Latency buckets. 0.25 is the latency SLO threshold, so it must stay a bucket bound.
var latencyBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// Upstream attempt results. The order indexes Endpoint.results.
const (
	res2xx = iota
	res3xx
	res4xx
	res5xx
	resConnectError
	resTimeout
	resReset
	numResults
)

var resultNames = [numResults]string{"2xx", "3xx", "4xx", "5xx", "connect_error", "timeout", "reset"}

type lbMetrics struct {
	reg *metrics.Registry

	httpRequests *metrics.CounterVec
	httpDuration *metrics.HistogramVec

	upstreamRequests *metrics.CounterVec
	upstreamDuration *metrics.HistogramVec
	endpointHealthy  *metrics.GaugeVec
	endpointEjected  *metrics.GaugeVec
	endpointDrained  *metrics.GaugeVec
	endpointInflight *metrics.GaugeVec
	ejections        *metrics.CounterVec
	healthChecks     *metrics.CounterVec

	retries              *metrics.CounterVec
	retryBudgetExhausted *metrics.CounterVec
	retryBudgetRemaining *metrics.GaugeVec
	noHealthy            *metrics.CounterVec

	tcpConns  *metrics.CounterVec
	tcpActive *metrics.GaugeVec
	tcpBytes  *metrics.CounterVec

	downConns     *metrics.GaugeVec
	downRejected  *metrics.CounterVec
	acceptErrors  *metrics.CounterVec
	tlsHandshakes *metrics.CounterVec
	certNotAfter  *metrics.GaugeVec

	reloads           *metrics.CounterVec
	lastReloadSuccess *metrics.GaugeVec
	lastReloadTime    *metrics.GaugeVec
	configVersion     *metrics.GaugeVec
}

func newMetrics() *lbMetrics {
	r := metrics.NewRegistry()
	m := &lbMetrics{reg: r}
	m.httpRequests = r.NewCounterVec("edgelb_http_requests_total",
		"Downstream HTTP requests by final status class (after retries).", "listener", "cluster", "code_class")
	m.httpDuration = r.NewHistogramVec("edgelb_http_request_duration_seconds",
		"Downstream HTTP request duration, first byte in to last byte out.", latencyBuckets, "listener", "cluster")
	m.upstreamRequests = r.NewCounterVec("edgelb_upstream_requests_total",
		"Upstream attempts (including retries) by result.", "cluster", "endpoint", "result")
	m.upstreamDuration = r.NewHistogramVec("edgelb_upstream_response_seconds",
		"Time from sending an upstream attempt to its response headers (or failure).", latencyBuckets, "cluster", "endpoint")
	m.endpointHealthy = r.NewGaugeVec("edgelb_endpoint_healthy", "1 if the active health check passes.", "cluster", "endpoint")
	m.endpointEjected = r.NewGaugeVec("edgelb_endpoint_ejected", "1 if passive outlier detection has ejected the endpoint.", "cluster", "endpoint")
	m.endpointDrained = r.NewGaugeVec("edgelb_endpoint_drained", "1 if an operator drained the endpoint.", "cluster", "endpoint")
	m.endpointInflight = r.NewGaugeVec("edgelb_endpoint_active_requests", "Requests in flight to the endpoint.", "cluster", "endpoint")
	m.ejections = r.NewCounterVec("edgelb_outlier_ejections_total", "Outlier ejections.", "cluster", "endpoint", "reason")
	m.healthChecks = r.NewCounterVec("edgelb_health_checks_total", "Active health checks by result.", "cluster", "endpoint", "result")
	m.retries = r.NewCounterVec("edgelb_retries_total", "Retries sent, by the failure that caused them.", "cluster", "reason")
	m.retryBudgetExhausted = r.NewCounterVec("edgelb_retry_budget_exhausted_total",
		"Retries not sent because the retry budget was used up.", "cluster")
	m.retryBudgetRemaining = r.NewGaugeVec("edgelb_retry_budget_remaining",
		"Retries the budget would allow right now (10 s window).", "cluster")
	m.noHealthy = r.NewCounterVec("edgelb_no_healthy_upstream_total", "Requests or connections with no endpoint to send to.", "cluster")
	m.tcpConns = r.NewCounterVec("edgelb_tcp_connections_total", "Proxied L4 connections by result.", "listener", "cluster", "result")
	m.tcpActive = r.NewGaugeVec("edgelb_tcp_active_connections", "Proxied L4 connections open now.", "listener")
	m.tcpBytes = r.NewCounterVec("edgelb_tcp_bytes_total", "L4 bytes proxied.", "listener", "direction")
	m.downConns = r.NewGaugeVec("edgelb_downstream_connections", "Accepted client connections open now.", "listener")
	m.downRejected = r.NewCounterVec("edgelb_downstream_connections_rejected_total",
		"Client connections closed at accept because of a connection limit.", "listener", "reason")
	m.acceptErrors = r.NewCounterVec("edgelb_accept_errors_total", "accept() errors (EMFILE = out of file descriptors).", "listener", "reason")
	m.tlsHandshakes = r.NewCounterVec("edgelb_tls_handshake_errors_total", "Failed TLS handshakes.", "listener")
	m.certNotAfter = r.NewGaugeVec("edgelb_tls_cert_not_after_seconds",
		"Expiry (unix seconds) of each loaded certificate.", "listener", "server_name")
	m.reloads = r.NewCounterVec("edgelb_config_reloads_total", "Config loads by result.", "result")
	m.lastReloadSuccess = r.NewGaugeVec("edgelb_config_last_reload_successful", "1 if the last reload was applied.")
	m.lastReloadTime = r.NewGaugeVec("edgelb_config_last_reload_timestamp_seconds", "When the last reload was attempted.")
	m.configVersion = r.NewGaugeVec("edgelb_config_version", "Incremented on every applied config.")
	bi := r.NewGaugeVec("edgelb_build_info", "Build information.", "version", "goversion")
	bi.With(Version, runtime.Version()).Set(1)
	start := float64(time.Now().Unix())
	r.NewGaugeFunc("process_start_time_seconds", "Process start time.", func() float64 { return start })
	r.NewGaugeFunc("process_open_fds", "Open file descriptors.", metrics.OpenFDs)
	r.NewGaugeFunc("process_max_fds", "Soft RLIMIT_NOFILE.", metrics.MaxFDs)
	r.NewGaugeFunc("process_resident_memory_bytes", "Resident memory.", metrics.ResidentBytes)
	r.NewGaugeFunc("go_goroutines", "Goroutines.", func() float64 { return float64(runtime.NumGoroutine()) })
	return m
}

// routeStats caches the downstream metric children for one (listener, cluster)
// pair so the request path doesn't build label keys.
type routeStats struct {
	byClass  [4]*metrics.Counter // 2xx, 3xx, 4xx, 5xx
	duration *metrics.Histogram
}

func (m *lbMetrics) routeStats(listener, cluster string) *routeStats {
	rs := &routeStats{duration: m.httpDuration.With(listener, cluster)}
	for i, c := range []string{"2xx", "3xx", "4xx", "5xx"} {
		rs.byClass[i] = m.httpRequests.With(listener, cluster, c)
	}
	return rs
}

func (rs *routeStats) record(code int, d time.Duration) {
	i := 0
	switch {
	case code >= 500:
		i = 3
	case code >= 400:
		i = 2
	case code >= 300:
		i = 1
	}
	rs.byClass[i].Inc()
	rs.duration.Observe(d.Seconds())
}
