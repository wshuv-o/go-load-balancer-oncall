package lb

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// runHealthCheck actively checks one endpoint until ep.stop closes. The first
// result sets the state directly; after that, healthy/unhealthy thresholds
// of consecutive results apply.
func runHealthCheck(ep *Endpoint, log *slog.Logger) {
	hc := ep.cfg.HealthCheck
	var header *ppHeader
	if ep.cfg.ProxyProtocol {
		header = &ppHeader{local: true} // the LB's own connection, no client
	}
	var client *http.Client
	if hc.Type == "http" {
		t := ep.newTransport(header)
		t.DisableKeepAlives = true
		t.ResponseHeaderTimeout = hc.Timeout.D()
		client = &http.Client{Transport: t, Timeout: hc.Timeout.D(),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		defer t.CloseIdleConnections()
	}
	check := func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), hc.Timeout.D())
		defer cancel()
		if hc.Type == "tcp" {
			c, err := ep.dial(ctx, header)
			if err != nil {
				return false
			}
			c.Close()
			return true
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ep.Addr+hc.Path, nil)
		req.Header.Set("User-Agent", "edge-lb-healthcheck")
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return resp.StatusCode >= 200 && resp.StatusCode < 300
	}

	pass := ep.m.healthChecks.With(ep.Cluster, ep.Addr, "pass")
	fail := ep.m.healthChecks.With(ep.Cluster, ep.Addr, "fail")
	defer func() {
		ep.m.healthChecks.Delete(ep.Cluster, ep.Addr, "pass")
		ep.m.healthChecks.Delete(ep.Cluster, ep.Addr, "fail")
	}()
	first := true
	var ok, bad int
	t := time.NewTicker(hc.Interval.D())
	defer t.Stop()
	for {
		res := check()
		if res {
			pass.Inc()
			ok, bad = ok+1, 0
		} else {
			fail.Inc()
			ok, bad = 0, bad+1
		}
		was := ep.healthy.Load()
		switch {
		case first:
			ep.healthy.Store(res)
			close(ep.firstCheck)
			first = false
			log.Info("first health check", "cluster", ep.Cluster, "endpoint", ep.Addr, "healthy", res)
		case was && bad >= hc.UnhealthyThreshold:
			ep.healthy.Store(false)
			log.Warn("endpoint unhealthy", "cluster", ep.Cluster, "endpoint", ep.Addr, "failures", bad)
		case !was && ok >= hc.HealthyThreshold:
			ep.healthy.Store(true)
			log.Info("endpoint healthy", "cluster", ep.Cluster, "endpoint", ep.Addr)
		}
		select {
		case <-ep.stop:
			return
		case <-t.C:
		}
	}
}
