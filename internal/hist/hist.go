// Package hist is a log-linear latency histogram (about 3% relative error)
// with fixed memory, so a long load test doesn't keep every sample.
package hist

import (
	"math/bits"
	"time"
)

const subBits = 5 // 32 sub-buckets per power of two

// H counts durations at microsecond resolution.
type H struct {
	counts [64 << subBits]uint64
	n      uint64
	max    time.Duration
}

func index(us uint64) int {
	if us < 1<<subBits {
		return int(us)
	}
	e := bits.Len64(us) - subBits - 1
	return (e+1)<<subBits + int(us>>uint(e)) - 1<<subBits
}

func lower(i int) uint64 {
	if i < 1<<subBits {
		return uint64(i)
	}
	e := i>>subBits - 1
	sub := uint64(i&(1<<subBits-1)) + 1<<subBits
	return sub << uint(e)
}

// Record adds one duration.
func (h *H) Record(d time.Duration) {
	if d < 0 {
		d = 0
	}
	h.counts[index(uint64(d/time.Microsecond))]++
	h.n++
	if d > h.max {
		h.max = d
	}
}

// Merge adds o into h.
func (h *H) Merge(o *H) {
	for i, c := range o.counts {
		h.counts[i] += c
	}
	h.n += o.n
	if o.max > h.max {
		h.max = o.max
	}
}

// Count returns the number of samples.
func (h *H) Count() uint64 { return h.n }

// Max returns the largest sample.
func (h *H) Max() time.Duration { return h.max }

// Quantile returns the q-quantile (0 < q <= 1), as the upper edge of its bucket.
func (h *H) Quantile(q float64) time.Duration {
	if h.n == 0 {
		return 0
	}
	rank := uint64(q*float64(h.n) + 0.5)
	if rank < 1 {
		rank = 1
	}
	var cum uint64
	for i, c := range h.counts {
		cum += c
		if cum >= rank {
			up := lower(i + 1)
			d := time.Duration(up) * time.Microsecond
			if d > h.max {
				d = h.max
			}
			return d
		}
	}
	return h.max
}
