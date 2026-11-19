// Package metrics is a small Prometheus text-format registry: counters,
// gauges and histograms with labels, and nothing else. It exists so edge-lb
// has no dependencies.
package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Registry holds metric families and writes them in the text exposition format.
type Registry struct {
	mu       sync.Mutex
	families []family
}

type family interface {
	name() string
	write(w io.Writer)
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{} }

func (r *Registry) add(f family) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, g := range r.families {
		if g.name() == f.name() {
			panic("metrics: duplicate family " + f.name())
		}
	}
	r.families = append(r.families, f)
}

// Write writes every family, sorted by name.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	fs := append([]family(nil), r.families...)
	r.mu.Unlock()
	sort.Slice(fs, func(i, j int) bool { return fs[i].name() < fs[j].name() })
	for _, f := range fs {
		f.write(w)
	}
}

// ---- float helpers ----

type atomicFloat struct{ bits atomic.Uint64 }

func (a *atomicFloat) add(v float64) {
	for {
		old := a.bits.Load()
		if a.bits.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+v)) {
			return
		}
	}
}
func (a *atomicFloat) set(v float64) { a.bits.Store(math.Float64bits(v)) }
func (a *atomicFloat) get() float64  { return math.Float64frombits(a.bits.Load()) }

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func escape(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return strings.ReplaceAll(v, `"`, `\"`)
}

func labelString(names, values []string, extra ...string) string {
	if len(names) == 0 && len(extra) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	n := 0
	for i, k := range names {
		if n > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%s="%s"`, k, escape(values[i]))
		n++
	}
	for i := 0; i+1 < len(extra); i += 2 {
		if n > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%s="%s"`, extra[i], escape(extra[i+1]))
		n++
	}
	b.WriteByte('}')
	return b.String()
}

// vec is the label-children map shared by every metric kind.
type vec[T any] struct {
	fname, help, typ string
	labels           []string
	mu               sync.RWMutex
	children         map[string]*child[T]
	newT             func() *T
}

type child[T any] struct {
	values []string
	v      *T
}

func (v *vec[T]) with(values ...string) *T {
	if len(values) != len(v.labels) {
		panic(fmt.Sprintf("metrics: %s wants %d labels, got %d", v.fname, len(v.labels), len(values)))
	}
	key := strings.Join(values, "\xff")
	v.mu.RLock()
	c, ok := v.children[key]
	v.mu.RUnlock()
	if ok {
		return c.v
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if c, ok = v.children[key]; ok {
		return c.v
	}
	c = &child[T]{values: append([]string(nil), values...), v: v.newT()}
	v.children[key] = c
	return c.v
}

// delete removes a child, so removed endpoints stop being exported.
func (v *vec[T]) delete(values ...string) {
	key := strings.Join(values, "\xff")
	v.mu.Lock()
	delete(v.children, key)
	v.mu.Unlock()
}

func (v *vec[T]) sorted() []*child[T] {
	v.mu.RLock()
	cs := make([]*child[T], 0, len(v.children))
	for _, c := range v.children {
		cs = append(cs, c)
	}
	v.mu.RUnlock()
	sort.Slice(cs, func(i, j int) bool {
		return strings.Join(cs[i].values, "\xff") < strings.Join(cs[j].values, "\xff")
	})
	return cs
}

func (v *vec[T]) header(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", v.fname, v.help, v.fname, v.typ)
}

// ---- Counter ----

// Counter is a monotonically increasing value.
type Counter struct{ f atomicFloat }

// Inc adds one.
func (c *Counter) Inc() { c.f.add(1) }

// Add adds v (v must be >= 0).
func (c *Counter) Add(v float64) { c.f.add(v) }

// Value returns the current value.
func (c *Counter) Value() float64 { return c.f.get() }

// CounterVec is a counter family with labels.
type CounterVec struct{ v *vec[Counter] }

// NewCounterVec registers a counter family.
func (r *Registry) NewCounterVec(name, help string, labels ...string) *CounterVec {
	cv := &CounterVec{v: &vec[Counter]{fname: name, help: help, typ: "counter", labels: labels,
		children: map[string]*child[Counter]{}, newT: func() *Counter { return &Counter{} }}}
	r.add(cv)
	return cv
}

// With returns the child for these label values.
func (c *CounterVec) With(values ...string) *Counter { return c.v.with(values...) }

// Delete removes a child.
func (c *CounterVec) Delete(values ...string) { c.v.delete(values...) }

func (c *CounterVec) name() string { return c.v.fname }
func (c *CounterVec) write(w io.Writer) {
	c.v.header(w)
	for _, ch := range c.v.sorted() {
		fmt.Fprintf(w, "%s%s %s\n", c.v.fname, labelString(c.v.labels, ch.values), formatFloat(ch.v.Value()))
	}
}

// ---- Gauge ----

// Gauge is a value that can go up and down.
type Gauge struct{ f atomicFloat }

// Set sets the value.
func (g *Gauge) Set(v float64) { g.f.set(v) }

// Add adds v (may be negative).
func (g *Gauge) Add(v float64) { g.f.add(v) }

// Value returns the current value.
func (g *Gauge) Value() float64 { return g.f.get() }

// GaugeVec is a gauge family with labels.
type GaugeVec struct{ v *vec[Gauge] }

// NewGaugeVec registers a gauge family.
func (r *Registry) NewGaugeVec(name, help string, labels ...string) *GaugeVec {
	gv := &GaugeVec{v: &vec[Gauge]{fname: name, help: help, typ: "gauge", labels: labels,
		children: map[string]*child[Gauge]{}, newT: func() *Gauge { return &Gauge{} }}}
	r.add(gv)
	return gv
}

// With returns the child for these label values.
func (g *GaugeVec) With(values ...string) *Gauge { return g.v.with(values...) }

// Delete removes a child.
func (g *GaugeVec) Delete(values ...string) { g.v.delete(values...) }

func (g *GaugeVec) name() string { return g.v.fname }
func (g *GaugeVec) write(w io.Writer) {
	g.v.header(w)
	for _, ch := range g.v.sorted() {
		fmt.Fprintf(w, "%s%s %s\n", g.v.fname, labelString(g.v.labels, ch.values), formatFloat(ch.v.Value()))
	}
}

// GaugeFunc is an unlabelled gauge computed at scrape time.
type gaugeFunc struct {
	fname, help string
	fn          func() float64
}

// NewGaugeFunc registers a gauge whose value is read from fn at scrape time.
func (r *Registry) NewGaugeFunc(name, help string, fn func() float64) {
	r.add(&gaugeFunc{fname: name, help: help, fn: fn})
}

func (g *gaugeFunc) name() string { return g.fname }
func (g *gaugeFunc) write(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %s\n", g.fname, g.help, g.fname, g.fname, formatFloat(g.fn()))
}

// ---- Histogram ----

// Histogram counts observations into cumulative buckets.
type Histogram struct {
	upper  []float64
	counts []atomic.Uint64 // len(upper)+1, last is +Inf
	sum    atomicFloat
	count  atomic.Uint64
}

// Observe records one value.
func (h *Histogram) Observe(v float64) {
	i := sort.SearchFloat64s(h.upper, v) // first upper >= v
	h.counts[i].Add(1)
	h.sum.add(v)
	h.count.Add(1)
}

// Count returns the number of observations.
func (h *Histogram) Count() uint64 { return h.count.Load() }

// HistogramVec is a histogram family with labels.
type HistogramVec struct{ v *vec[Histogram] }

// NewHistogramVec registers a histogram family with the given bucket upper bounds.
func (r *Registry) NewHistogramVec(name, help string, buckets []float64, labels ...string) *HistogramVec {
	b := append([]float64(nil), buckets...)
	sort.Float64s(b)
	hv := &HistogramVec{v: &vec[Histogram]{fname: name, help: help, typ: "histogram", labels: labels,
		children: map[string]*child[Histogram]{},
		newT: func() *Histogram {
			return &Histogram{upper: b, counts: make([]atomic.Uint64, len(b)+1)}
		}}}
	r.add(hv)
	return hv
}

// With returns the child for these label values.
func (h *HistogramVec) With(values ...string) *Histogram { return h.v.with(values...) }

// Delete removes a child.
func (h *HistogramVec) Delete(values ...string) { h.v.delete(values...) }

func (h *HistogramVec) name() string { return h.v.fname }
func (h *HistogramVec) write(w io.Writer) {
	h.v.header(w)
	for _, ch := range h.v.sorted() {
		var cum uint64
		for i, ub := range ch.v.upper {
			cum += ch.v.counts[i].Load()
			fmt.Fprintf(w, "%s_bucket%s %d\n", h.v.fname, labelString(h.v.labels, ch.values, "le", formatFloat(ub)), cum)
		}
		cum += ch.v.counts[len(ch.v.upper)].Load()
		fmt.Fprintf(w, "%s_bucket%s %d\n", h.v.fname, labelString(h.v.labels, ch.values, "le", "+Inf"), cum)
		fmt.Fprintf(w, "%s_sum%s %s\n", h.v.fname, labelString(h.v.labels, ch.values), formatFloat(ch.v.sum.get()))
		fmt.Fprintf(w, "%s_count%s %d\n", h.v.fname, labelString(h.v.labels, ch.values), cum)
	}
}
