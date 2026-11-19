package metrics

import (
	"strings"
	"testing"
)

func TestExposition(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounterVec("t_requests_total", "Requests.", "code")
	c.With("2xx").Add(3)
	c.With(`we"ird`).Inc()
	h := r.NewHistogramVec("t_latency_seconds", "Latency.", []float64{0.1, 0.5}, "l")
	h.With("a").Observe(0.05)
	h.With("a").Observe(0.1) // le is inclusive
	h.With("a").Observe(2)
	r.NewGaugeFunc("t_up", "Up.", func() float64 { return 1 })

	var b strings.Builder
	r.Write(&b)
	out := b.String()
	for _, want := range []string{
		`t_requests_total{code="2xx"} 3`,
		`t_requests_total{code="we\"ird"} 1`,
		`t_latency_seconds_bucket{l="a",le="0.1"} 2`,
		`t_latency_seconds_bucket{l="a",le="0.5"} 2`,
		`t_latency_seconds_bucket{l="a",le="+Inf"} 3`,
		`t_latency_seconds_count{l="a"} 3`,
		`t_latency_seconds_sum{l="a"} 2.15`,
		"# TYPE t_latency_seconds histogram",
		"t_up 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	c.Delete("2xx")
	b.Reset()
	r.Write(&b)
	if strings.Contains(b.String(), `code="2xx"`) {
		t.Error("deleted child still exported")
	}
}
