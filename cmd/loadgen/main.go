// Command loadgen sends HTTP load and records what clients actually saw.
//
// Open loop (-rate N): requests are sent on a fixed schedule whether or not
// earlier ones finished, and latency is measured from the scheduled send
// time, so a stall shows up as latency instead of hiding as lower load
// (coordinated omission). The game day uses this.
//
// Closed loop (-rate 0 -c N): N workers send back to back. The benchmark
// uses this to find maximum throughput.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/hist"
)

// Second is one line of the -stats file.
type Second struct {
	T        int64   `json:"t"` // unix ms, start of the second
	Sent     int     `json:"sent"`
	OK       int     `json:"ok"`
	Err5xx   int     `json:"err_5xx"`
	ErrConn  int     `json:"err_conn"`
	Timeout  int     `json:"err_timeout"`
	Overload int     `json:"err_overload"`
	Slow     int     `json:"slow"` // successful but slower than 250 ms (the latency SLO threshold)
	P50ms    float64 `json:"p50_ms"`
	P99ms    float64 `json:"p99_ms"`
	MaxMs    float64 `json:"max_ms"`
}

const sloThreshold = 250 * time.Millisecond

// Summary is printed as JSON at the end.
type Summary struct {
	Label    string  `json:"label,omitempty"`
	Mode     string  `json:"mode"`
	Seconds  float64 `json:"seconds"`
	Total    uint64  `json:"total"`
	OK       uint64  `json:"ok"`
	Err5xx   uint64  `json:"err_5xx"`
	ErrConn  uint64  `json:"err_conn"`
	Timeout  uint64  `json:"err_timeout"`
	Overload uint64  `json:"err_overload"`
	Slow     uint64  `json:"slow"`
	RPS      float64 `json:"rps"`
	P50ms    float64 `json:"p50_ms"`
	P90ms    float64 `json:"p90_ms"`
	P99ms    float64 `json:"p99_ms"`
	P999ms   float64 `json:"p999_ms"`
	MaxMs    float64 `json:"max_ms"`
}

type result int

const (
	rOK result = iota
	r5xx
	rConn
	rTimeout
	rOverload
)

type window struct {
	mu   sync.Mutex
	sec  Second
	h    hist.H
	all  hist.H
	sum  Summary
	out  *json.Encoder
	curT int64
}

func (w *window) record(sched time.Time, lat time.Duration, r result) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t := sched.Truncate(time.Second).UnixMilli()
	if w.curT == 0 {
		w.curT = t
	}
	for t > w.curT { // flush finished seconds (stats are keyed by send time)
		w.flushLocked()
		w.curT += 1000
	}
	w.sec.Sent++
	w.sum.Total++
	switch r {
	case rOK:
		w.sec.OK++
		w.sum.OK++
		if lat > sloThreshold {
			w.sec.Slow++
			w.sum.Slow++
		}
	case r5xx:
		w.sec.Err5xx++
		w.sum.Err5xx++
	case rConn:
		w.sec.ErrConn++
		w.sum.ErrConn++
	case rTimeout:
		w.sec.Timeout++
		w.sum.Timeout++
	case rOverload:
		w.sec.Overload++
		w.sum.Overload++
	}
	if r != rOverload {
		w.h.Record(lat)
		w.all.Record(lat)
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func (w *window) flushLocked() {
	w.sec.T = w.curT
	w.sec.P50ms, w.sec.P99ms, w.sec.MaxMs = ms(w.h.Quantile(0.5)), ms(w.h.Quantile(0.99)), ms(w.h.Max())
	if w.out != nil {
		_ = w.out.Encode(w.sec)
	}
	w.sec = Second{}
	w.h = hist.H{}
}

func main() {
	url := flag.String("url", "http://127.0.0.1:8080/", "target URL")
	rate := flag.Float64("rate", 200, "requests per second (open loop); 0 = closed loop")
	conc := flag.Int("c", 32, "closed loop: workers; open loop: max requests in flight")
	dur := flag.Duration("d", 30*time.Second, "duration (0 = until SIGTERM)")
	timeout := flag.Duration("timeout", 2*time.Second, "per-request timeout")
	caFile := flag.String("ca", "", "CA certificate to trust (PEM)")
	sni := flag.String("sni", "", "TLS server name")
	host := flag.String("host", "", "Host header")
	statsFile := flag.String("stats", "", "write per-second JSON lines here")
	source := flag.String("source", "", "local IP to send from")
	label := flag.String("label", "", "label for the summary")
	flag.Parse()

	tlsCfg := &tls.Config{ServerName: *sni}
	if *caFile != "" {
		pem, err := os.ReadFile(*caFile)
		if err != nil {
			log.Fatal(err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			log.Fatal("no certificates in ", *caFile)
		}
		tlsCfg.RootCAs = pool
	}
	dialer := &net.Dialer{Timeout: *timeout, KeepAlive: 30 * time.Second}
	if *source != "" {
		dialer.LocalAddr = &net.TCPAddr{IP: net.ParseIP(*source)}
	}
	tr := &http.Transport{
		DialContext:         dialer.DialContext,
		TLSClientConfig:     tlsCfg,
		MaxIdleConns:        *conc,
		MaxIdleConnsPerHost: *conc,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
		ForceAttemptHTTP2:   false,
	}
	client := &http.Client{Transport: tr, Timeout: *timeout}

	w := &window{}
	if *statsFile != "" {
		f, err := os.Create(*statsFile)
		if err != nil {
			log.Fatal(err)
		}
		defer f.Close()
		w.out = json.NewEncoder(f)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if *dur > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *dur)
		defer cancel()
	}

	one := func(sched time.Time) {
		req, _ := http.NewRequest(http.MethodGet, *url, nil)
		if *host != "" {
			req.Host = *host
		}
		resp, err := client.Do(req)
		lat := time.Since(sched)
		r := rOK
		switch {
		case err != nil:
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				r = rTimeout
			} else {
				r = rConn
			}
		default:
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode >= 500 {
				r = r5xx
			}
		}
		w.record(sched, lat, r)
	}

	start := time.Now()
	var wg sync.WaitGroup
	mode := "closed"
	if *rate > 0 {
		mode = "open"
		var inflight atomic.Int64
		interval := time.Duration(float64(time.Second) / *rate)
		next := time.Now()
	loop:
		for {
			select {
			case <-ctx.Done():
				break loop
			default:
			}
			if d := time.Until(next); d > 0 {
				time.Sleep(d)
			}
			sched := next
			next = next.Add(interval)
			if inflight.Load() >= int64(*conc) {
				w.record(sched, 0, rOverload)
				continue
			}
			inflight.Add(1)
			wg.Add(1)
			go func() { defer wg.Done(); defer inflight.Add(-1); one(sched) }()
		}
	} else {
		for i := 0; i < *conc; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ctx.Err() == nil {
					one(time.Now())
				}
			}()
		}
	}
	wg.Wait()
	elapsed := time.Since(start)

	w.mu.Lock()
	w.flushLocked()
	s := w.sum
	s.Label, s.Mode, s.Seconds = *label, mode, elapsed.Seconds()
	s.RPS = float64(s.Total) / elapsed.Seconds()
	s.P50ms, s.P90ms, s.P99ms = ms(w.all.Quantile(0.5)), ms(w.all.Quantile(0.9)), ms(w.all.Quantile(0.99))
	s.P999ms, s.MaxMs = ms(w.all.Quantile(0.999)), ms(w.all.Max())
	w.mu.Unlock()
	b, _ := json.Marshal(s)
	fmt.Println(string(b))
	if s.Total == 0 {
		os.Exit(1)
	}
}
