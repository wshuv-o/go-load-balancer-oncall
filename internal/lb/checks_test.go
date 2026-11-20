package lb

// Each check below verifies one protection and returns an error if it is
// missing. The normal tests require every check to pass; TestInjectedBugsAreCaught
// switches each deliberate bug on and requires its check to fail.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/backend"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/config"
)

// checkRetryBudget: every backend returns 503 and retries are on for 5xx with
// max_retries 3. Without a budget, each request becomes 4 upstream attempts.
// With it, retries stay near budget_percent (20%) plus the floor.
func checkRetryBudget(t *testing.T) error {
	bs := startBackends(t, 3, false)
	for _, b := range bs {
		b.SetFaults(backend.Faults{ErrorRate: 1})
	}
	c := baseConfig(addrs(bs))
	c.Clusters[0].Retry = &config.Retry{MaxRetries: 3, On: []string{"5xx"}, BudgetPercent: 20, MinRetriesPerSecond: 3}
	h := startLB(t, c)
	const n = 600
	runLoad(context.Background(), newClient(8), h.url("web"), 8, n)
	var attempts int64
	for _, b := range bs {
		attempts += b.Requests.Load()
	}
	ratio := float64(attempts) / n
	t.Logf("retry budget: %d client requests -> %d upstream attempts (%.2fx)", n, attempts, ratio)
	// budget allows 0.2*600 + 3*10 = 150 retries -> 1.25x
	if ratio > 1.35 {
		return fmt.Errorf("retry amplification %.2fx: upstream got %d attempts for %d requests", ratio, attempts, n)
	}
	return nil
}

// checkReadmission: an endpoint ejected for 5xx must come back after its
// ejection time once it is fixed.
func checkReadmission(t *testing.T) error {
	bs := startBackends(t, 3, false)
	c := baseConfig(addrs(bs))
	c.Clusters[0].Outlier = &config.Outlier{Consecutive5xx: 3, BaseEjection: dur(300 * time.Millisecond),
		MaxEjection: dur(time.Second), MaxEjectionPercent: 50}
	h := startLB(t, c)
	bs[0].SetFaults(backend.Faults{ErrorRate: 1})
	client := newClient(4)
	ep := h.s.findEndpoint("app", bs[0].Addr())
	deadline := time.Now().Add(3 * time.Second)
	for !ep.ejected.Load() {
		if time.Now().After(deadline) {
			return fmt.Errorf("endpoint never ejected")
		}
		runLoad(context.Background(), client, h.url("web"), 2, 20)
	}
	bs[0].SetFaults(backend.Faults{})
	before := bs[0].Requests.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	runLoad(ctx, client, h.url("web"), 2, 0)
	cancel()
	if ep.ejected.Load() {
		return fmt.Errorf("endpoint still ejected 1.5 s after a 300 ms ejection")
	}
	if got := bs[0].Requests.Load() - before; got == 0 {
		return fmt.Errorf("re-admitted endpoint got no traffic")
	}
	return nil
}

// checkReloadDropsNothing: 30 reloads under keep-alive load, changing the
// endpoint set and the policy, must not fail a single request.
func checkReloadDropsNothing(t *testing.T) error {
	bs := startBackends(t, 4, false)
	a := addrs(bs)
	c := baseConfig(a[:3])
	// A fixed port, so a naive close-and-rebind reload lands on the same
	// address and the check measures its real drop window.
	listen := freeAddr(t)
	c.Listeners[0].Address = listen
	h := startLB(t, c)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *loadResult)
	go func() { done <- runLoad(ctx, newClient(8), h.url("web"), 8, 0) }()
	variants := [][]string{a[:3], a[:2], a[1:4], a[2:4], a}
	policies := []string{"least_request", "round_robin"}
	for i := 0; i < 30; i++ {
		v := baseConfig(variants[i%len(variants)])
		v.Listeners[0].Address = listen
		v.Clusters[0].LBPolicy = policies[i%2]
		v.Listeners[0].Timers.Request = dur(time.Duration(5+i%3) * time.Second) // in-place change
		if err := h.reload(v); err != nil {
			cancel()
			<-done
			return fmt.Errorf("reload %d rejected: %v", i, err)
		}
		time.Sleep(60 * time.Millisecond)
	}
	cancel()
	res := <-done
	t.Logf("reload under load: 30 reloads, %s", res)
	if res.errs > 0 {
		return fmt.Errorf("%d of %d requests failed during reloads (%s)", res.errs, res.ok+res.errs, res)
	}
	if res.ok < 500 {
		return fmt.Errorf("only %d requests completed; load did not run", res.ok)
	}
	return nil
}

// checkHealthGate: a reload pointing the cluster at dead addresses must be
// rejected, and traffic must keep flowing on the old config.
func checkHealthGate(t *testing.T) error {
	bs := startBackends(t, 2, false)
	h := startLB(t, baseConfig(addrs(bs)))
	dead := []string{freeAddr(t), freeAddr(t)}
	err := h.reload(baseConfig(dead))
	res := runLoad(context.Background(), newClient(4), h.url("web"), 4, 100)
	if err == nil {
		return fmt.Errorf("reload to dead endpoints was applied; then %s", res)
	}
	if !strings.Contains(err.Error(), "health gate") {
		return fmt.Errorf("rejected for the wrong reason: %v", err)
	}
	if res.errs > 0 {
		return fmt.Errorf("traffic failed after a rejected reload: %s", res)
	}
	return nil
}

// checkLeastRequest: with one endpoint 150 ms slower, least-request must
// send it well under its 1/3 round-robin share.
func checkLeastRequest(t *testing.T) error {
	bs := startBackends(t, 3, false)
	bs[2].SetFaults(backend.Faults{Latency: 150 * time.Millisecond})
	h := startLB(t, baseConfig(addrs(bs)))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	res := runLoad(ctx, newClient(8), h.url("web"), 8, 0)
	cancel()
	share := float64(res.count("b3")) / float64(res.ok)
	t.Logf("least_request: slow endpoint got %.1f%% of %d requests", share*100, res.ok)
	if share > 0.10 {
		return fmt.Errorf("slow endpoint got %.1f%% of traffic (round robin would give 33%%)", share*100)
	}
	return nil
}

// checkProxyProtocol: over the TCP listener, the backend must see the
// client's address in the PROXY v2 header, not the LB's.
func checkProxyProtocol(t *testing.T) error {
	b := backend.New("tcp1", true)
	if err := b.ServeTCP("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	c := baseConfig([]string{b.Addr()})
	c.Listeners[0].Protocol = "tcp"
	c.Clusters[0].ProxyProtocol = true
	c.Clusters[0].HealthCheck.Type = "tcp"
	h := startLB(t, c)
	conn, err := net.Dial("tcp", h.s.ListenerAddr("web"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return fmt.Errorf("reading banner: %v", err)
	}
	want := "client=" + conn.LocalAddr().String()
	if !strings.Contains(line, want) {
		return fmt.Errorf("backend saw %q, want %q", strings.TrimSpace(line), want)
	}
	return nil
}

// checkPerIPLimit: with max_conns_per_ip 5, a sixth idle connection from the
// same IP is closed at accept, while another IP still gets through.
func checkPerIPLimit(t *testing.T) error {
	bs := startBackends(t, 1, false)
	c := baseConfig(addrs(bs))
	c.Listeners[0].Limits = config.ConnLimits{MaxConnsPerIP: 5}
	h := startLB(t, c)
	addr := h.s.ListenerAddr("web")
	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for i := 0; i < 5; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	waitFor(t, "5 accepted connections", 2*time.Second, func() bool {
		return h.s.m.downConns.With("web").Value() == 5
	})
	extra, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	conns = append(conns, extra)
	extra.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	_, rerr := extra.Read(make([]byte, 1))
	closed := rerr == io.EOF || (rerr != nil && !isTimeout(rerr))
	// A different source IP is unaffected (127.0.0.2 is loopback on Linux).
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.2")}}
	if other, err := d.Dial("tcp", addr); err == nil {
		fmt.Fprintf(other, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
		other.SetReadDeadline(time.Now().Add(2 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(other), nil)
		other.Close()
		if err != nil || resp.StatusCode != 200 {
			return fmt.Errorf("a different client IP was refused: %v", err)
		}
	}
	if !closed {
		return fmt.Errorf("6th connection from one IP was accepted (limit 5)")
	}
	return nil
}

func isTimeout(err error) bool {
	ne, ok := err.(net.Error)
	return ok && ne.Timeout()
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := l.Addr().String()
	l.Close()
	return a
}
