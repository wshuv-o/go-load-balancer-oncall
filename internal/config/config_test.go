package config

import (
	"strings"
	"testing"
	"time"
)

const good = `{
  "admin": "127.0.0.1:9901",
  "listeners": [{"name": "web", "address": "127.0.0.1:8080", "protocol": "http", "cluster": "app"}],
  "clusters": [{"name": "app", "endpoints": ["127.0.0.1:9001", "127.0.0.1:9002"],
                "health_check": {"type": "http"}, "outlier": {"consecutive_5xx": 5},
                "retry": {"max_retries": 2, "on": ["connect-failure", "5xx"]}}]
}`

func TestParseAppliesDefaults(t *testing.T) {
	c, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	cl := c.Clusters[0]
	if cl.LBPolicy != "least_request" || cl.ConnectTimeout.D() != time.Second {
		t.Fatalf("defaults not applied: %+v", cl)
	}
	if cl.HealthCheck.Path != "/healthz" || cl.Retry.BudgetPercent != 20 || cl.Outlier.MaxEjectionPercent != 50 {
		t.Fatalf("nested defaults not applied: %+v %+v %+v", cl.HealthCheck, cl.Retry, cl.Outlier)
	}
}

func TestRejectsBrokenConfigs(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"unknown cluster":   {`"cluster": "app"}]`, `"cluster": "nope"}]`, `unknown cluster "nope"`},
		"bad endpoint":      {`"127.0.0.1:9002"`, `"127.0.0.1"`, `missing port`},
		"port zero":         {`"127.0.0.1:9002"`, `"127.0.0.1:0"`, `port 0`},
		"no endpoints":      {`["127.0.0.1:9001", "127.0.0.1:9002"]`, `[]`, `at least one endpoint`},
		"unknown field":     {`"protocol": "http"`, `"protocol": "http", "protcol": 1`, `unknown field`},
		"bad policy":        {`"name": "app",`, `"name": "app", "lb_policy": "fastest",`, `unknown lb_policy`},
		"ring hash no key":  {`"name": "app",`, `"name": "app", "lb_policy": "ring_hash",`, `hash_key`},
		"https without tls": {`"protocol": "http"`, `"protocol": "https"`, `needs at least one tls cert`},
		"bad duration":      {`"admin"`, `"drain_timeout": "soon", "admin"`, `invalid duration`},
		"too many retries":  {`"max_retries": 2`, `"max_retries": 50`, `max_retries`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			src := strings.Replace(good, tc.from, tc.to, 1)
			if src == good {
				t.Fatalf("replacement %q not found", tc.from)
			}
			_, err := Parse([]byte(src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}
