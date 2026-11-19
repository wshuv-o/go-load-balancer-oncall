package hist

import (
	"math/rand/v2"
	"sort"
	"testing"
	"time"
)

func TestIndexLowerAreInverse(t *testing.T) {
	prev := -1
	for us := uint64(0); us < 1<<22; us += 1 + us/97 {
		i := index(us)
		if i < prev {
			t.Fatalf("index not monotonic at %d", us)
		}
		prev = i
		if lo, hi := lower(i), lower(i+1); us < lo || us >= hi {
			t.Fatalf("us=%d index=%d bucket [%d,%d)", us, i, lo, hi)
		}
	}
}

func TestQuantileWithin4Percent(t *testing.T) {
	var h H
	var xs []time.Duration
	r := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 100000; i++ {
		d := time.Duration(r.ExpFloat64()*5e6) + 100*time.Microsecond
		xs = append(xs, d)
		h.Record(d)
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
	for _, q := range []float64{0.5, 0.9, 0.99, 0.999} {
		exact := xs[int(q*float64(len(xs)))-1]
		got := h.Quantile(q)
		if rel := float64(got-exact) / float64(exact); rel < -0.04 || rel > 0.04 {
			t.Errorf("q%.3f: got %v, exact %v (%.1f%%)", q, got, exact, rel*100)
		}
	}
}
