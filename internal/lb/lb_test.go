package lb

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/backend"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/bugs"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/config"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestRetryBudgetPreventsStorm(t *testing.T)       { must(t, checkRetryBudget(t)) }
func TestEjectedEndpointIsReadmitted(t *testing.T)    { must(t, checkReadmission(t)) }
func TestReloadUnderLoadDropsNothing(t *testing.T)    { must(t, checkReloadDropsNothing(t)) }
func TestReloadRejectsDeadUpstreams(t *testing.T)     { must(t, checkHealthGate(t)) }
func TestLeastRequestAvoidsSlowEndpoint(t *testing.T) { must(t, checkLeastRequest(t)) }
func TestProxyProtocolCarriesClientAddr(t *testing.T) { must(t, checkProxyProtocol(t)) }
func TestPerIPConnectionLimit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs 127.0.0.2 on loopback")
	}
	must(t, checkPerIPLimit(t))
}

// TestInjectedBugsAreCaught switches on each deliberate bug and requires the
// check for the protection it removes to fail.
func TestInjectedBugsAreCaught(t *testing.T) {
	cases := []struct {
		bug   string
		check func(*testing.T) error
	}{
		{bugs.NoRetryBudget, checkRetryBudget},
		{bugs.NeverReadmit, checkReadmission},
		{bugs.DropOnReload, checkReloadDropsNothing},
		{bugs.NoHealthGate, checkHealthGate},
		{bugs.P2CIgnoresLoad, checkLeastRequest},
		{bugs.ProxyWrongSource, checkProxyProtocol},
		{bugs.NoPerIPLimit, checkPerIPLimit},
	}
	if len(cases) != len(bugs.Names()) {
		t.Fatalf("%d bugs defined, %d covered", len(bugs.Names()), len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.bug, func(t *testing.T) {
			if tc.bug == bugs.NoPerIPLimit && runtime.GOOS != "linux" {
				t.Skip("needs 127.0.0.2 on loopback")
			}
			bugs.Set(tc.bug, true)
			defer bugs.Set(tc.bug, false)
			err := tc.check(t)
			if err == nil {
				t.Fatalf("bug %s (%s) was NOT caught", tc.bug, bugs.Descriptions[tc.bug])
			}
			t.Logf("caught %s: %v", tc.bug, err)
		})
	}
}

func TestProxiesWithForwardedHeaders(t *testing.T) {
	bs := startBackends(t, 3, false)
	h := startLB(t, baseConfig(addrs(bs)))
	resp, err := http.Get(h.url("web") + "hello?x=1")
	must(t, err)
	defer resp.Body.Close()
	var r backend.Response
	must(t, json.NewDecoder(resp.Body).Decode(&r))
	if resp.StatusCode != 200 || r.Path != "/hello" || r.XFF != "127.0.0.1" {
		t.Fatalf("status %d, backend saw %+v", resp.StatusCode, r)
	}
	res := runLoad(context.Background(), newClient(4), h.url("web"), 4, 300)
	if res.errs > 0 {
		t.Fatal(res)
	}
	for _, id := range []string{"b1", "b2", "b3"} {
		if res.count(id) == 0 {
			t.Errorf("%s got no traffic", id)
		}
	}
}

func TestRoundRobinIsEven(t *testing.T) {
	bs := startBackends(t, 3, false)
	c := baseConfig(addrs(bs))
	c.Clusters[0].LBPolicy = "round_robin"
	h := startLB(t, c)
	res := runLoad(context.Background(), newClient(1), h.url("web"), 1, 300)
	for _, id := range []string{"b1", "b2", "b3"} {
		if n := res.count(id); n != 100 {
			t.Errorf("%s got %d of 300, want 100", id, n)
		}
	}
}

func TestRingHashIsStickyAndConsistent(t *testing.T) {
	bs := startBackends(t, 4, false)
	c := baseConfig(addrs(bs))
	c.Clusters[0].LBPolicy, c.Clusters[0].HashKey = "ring_hash", "header:X-User"
	h := startLB(t, c)
	client := newClient(2)
	owner := func(user string) string {
		req, _ := http.NewRequest("GET", h.url("web"), nil)
		req.Header.Set("X-User", user)
		resp, err := client.Do(req)
		must(t, err)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.Header.Get("X-Backend")
	}
	before := map[string]string{}
	spread := map[string]int{}
	for i := 0; i < 400; i++ {
		u := fmt.Sprintf("user-%d", i)
		before[u] = owner(u)
		spread[before[u]]++
		if again := owner(u); again != before[u] {
			t.Fatalf("%s moved from %s to %s with no change", u, before[u], again)
		}
	}
	for id, n := range spread {
		if n < 50 || n > 150 {
			t.Errorf("uneven ring: %s owns %d of 400 keys", id, n)
		}
	}
	// Drain b2: only b2's keys may move.
	_, err := http.Post("http://"+h.s.AdminAddr()+"/admin/drain?cluster=app&endpoint="+bs[1].Addr(), "", nil)
	must(t, err)
	moved := 0
	for u, was := range before {
		now := owner(u)
		if was != "b2" && now != was {
			t.Fatalf("%s moved %s -> %s though its owner is still up", u, was, now)
		}
		if was == "b2" {
			if now == "b2" {
				t.Fatalf("%s still on drained b2", u)
			}
			moved++
		}
	}
	t.Logf("ring_hash: drained b2, %d keys moved, %d stayed", moved, len(before)-moved)
}

func TestActiveHealthCheck(t *testing.T) {
	bs := startBackends(t, 2, false)
	h := startLB(t, baseConfig(addrs(bs)))
	ep := h.s.findEndpoint("app", bs[0].Addr())
	bs[0].SetFaults(backend.Faults{HealthzFail: true})
	waitFor(t, "unhealthy", 2*time.Second, func() bool { return !ep.healthy.Load() })
	before := bs[0].Requests.Load()
	res := runLoad(context.Background(), newClient(2), h.url("web"), 2, 100)
	if res.errs > 0 || bs[0].Requests.Load() != before {
		t.Fatalf("unhealthy endpoint got traffic or errors: %s", res)
	}
	bs[0].SetFaults(backend.Faults{})
	waitFor(t, "healthy again", 2*time.Second, func() bool { return ep.healthy.Load() })
}

func TestKilledBackendCausesNoClientErrors(t *testing.T) {
	bs := startBackends(t, 3, false)
	c := baseConfig(addrs(bs))
	c.Clusters[0].Outlier = &config.Outlier{ConsecutiveConnectErrors: 2, BaseEjection: dur(10 * time.Second),
		MaxEjection: dur(time.Minute), MaxEjectionPercent: 50}
	h := startLB(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	done := make(chan *loadResult)
	go func() { done <- runLoad(ctx, newClient(8), h.url("web"), 8, 0) }()
	time.Sleep(400 * time.Millisecond)
	bs[1].Close() // kill: in-flight requests are reset, new connects refused
	res := <-done
	cancel()
	t.Logf("backend killed under load: %s", res)
	if res.errs > 0 {
		t.Fatalf("clients saw errors: %s", res)
	}
}

func TestRetriesHideOneFailingBackend(t *testing.T) {
	bs := startBackends(t, 3, false)
	bs[0].SetFaults(backend.Faults{ErrorRate: 1})
	c := baseConfig(addrs(bs))
	c.Clusters[0].Retry.On = []string{"connect-failure", "5xx"}
	c.Clusters[0].Outlier = &config.Outlier{Consecutive5xx: 5, BaseEjection: dur(10 * time.Second),
		MaxEjection: dur(time.Minute), MaxEjectionPercent: 50}
	h := startLB(t, c)
	res := runLoad(context.Background(), newClient(4), h.url("web"), 4, 400)
	if res.errs > 0 {
		t.Fatalf("clients saw errors: %s", res)
	}
	if !h.s.findEndpoint("app", bs[0].Addr()).ejected.Load() {
		t.Fatal("failing endpoint not ejected")
	}
}

func TestPerTryTimeoutReturns504(t *testing.T) {
	bs := startBackends(t, 1, false)
	bs[0].SetFaults(backend.Faults{Latency: 2 * time.Second})
	c := baseConfig(addrs(bs))
	c.Clusters[0].PerTryTimeout = dur(150 * time.Millisecond)
	h := startLB(t, c)
	start := time.Now()
	resp, err := http.Get(h.url("web"))
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != 504 || time.Since(start) > time.Second {
		t.Fatalf("got %d after %v, want 504 within ~150ms", resp.StatusCode, time.Since(start))
	}
}

func TestNoHealthyUpstreamIs503(t *testing.T) {
	bs := startBackends(t, 1, false)
	h := startLB(t, baseConfig(addrs(bs)))
	bs[0].SetFaults(backend.Faults{HealthzFail: true})
	ep := h.s.findEndpoint("app", bs[0].Addr())
	waitFor(t, "unhealthy", 2*time.Second, func() bool { return !ep.healthy.Load() })
	resp, err := http.Get(h.url("web"))
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("got %d, want 503", resp.StatusCode)
	}
}

func TestReloadRejectsInvalidConfigAndKeepsServing(t *testing.T) {
	bs := startBackends(t, 1, false)
	h := startLB(t, baseConfig(addrs(bs)))
	os.WriteFile(h.path, []byte(`{"admin": "127.0.0.1:0", "listeners": [`), 0o644)
	if _, err := h.s.Reload(); err == nil {
		t.Fatal("truncated config accepted")
	}
	if h.s.m.lastReloadSuccess.With().Value() != 0 {
		t.Fatal("edgelb_config_last_reload_successful not 0 after a rejected reload")
	}
	if res := runLoad(context.Background(), newClient(2), h.url("web"), 2, 50); res.errs > 0 {
		t.Fatal(res)
	}
}

func TestReloadRebindsChangedListenerWithoutErrors(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs SO_REUSEPORT")
	}
	bs := startBackends(t, 2, false)
	c := baseConfig(addrs(bs))
	c.Listeners[0].Address = freeAddr(t)
	h := startLB(t, c)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *loadResult)
	go func() { done <- runLoad(ctx, newClient(8), h.url("web"), 8, 0) }()
	for i := 0; i < 10; i++ {
		c.Listeners[0].Timers.Idle = dur(time.Duration(30+i) * time.Second) // forces a new socket
		must(t, h.reload(c))
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	res := <-done
	t.Logf("10 listener rebinds under load: %s", res)
	if res.errs > 0 {
		t.Fatalf("errors during listener rebind: %s", res)
	}
}

func TestTCPListenerDrainsOnRemoval(t *testing.T) {
	b := backend.New("tcp1", false)
	must(t, b.ServeTCP("127.0.0.1:0"))
	defer b.Close()
	bs := startBackends(t, 1, false)
	c := baseConfig(addrs(bs))
	c.Clusters = append(c.Clusters, config.Cluster{Name: "echo", Endpoints: []string{b.Addr()}, LBPolicy: "round_robin",
		ConnectTimeout: dur(time.Second), PerTryTimeout: dur(time.Second), MaxIdlePerEndpoint: 1})
	c.Listeners = append(c.Listeners, config.Listener{Name: "l4", Address: freeAddr(t), Protocol: "tcp", Cluster: "echo",
		Timers: config.ListenTimer{ReadHeader: dur(time.Second), Idle: dur(10 * time.Second), Request: dur(time.Second)}})
	h := startLB(t, c)
	l4 := h.s.ListenerAddr("l4")
	conn, err := net.Dial("tcp", l4)
	must(t, err)
	defer conn.Close()
	r := bufio.NewReader(conn)
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := r.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	c2 := baseConfig(addrs(bs)) // l4 listener removed
	must(t, h.reload(c2))
	time.Sleep(100 * time.Millisecond)
	if _, err := net.DialTimeout("tcp", l4, 300*time.Millisecond); err == nil {
		t.Fatal("removed listener still accepts")
	}
	fmt.Fprintf(conn, "still here\n")
	line, err := r.ReadString('\n')
	if err != nil || line != "still here\n" {
		t.Fatalf("existing connection broken by drain: %q %v", line, err)
	}
}

func TestTLSTerminationWithSNIRouting(t *testing.T) {
	ca := newCA(t)
	aCert, aKey := ca.leaf(t, time.Now().Add(90*24*time.Hour), "a.edge.test")
	bCert, bKey := ca.leaf(t, time.Now().Add(36*time.Hour), "b.edge.test")
	bsA := startBackends(t, 1, false)
	bsB := startBackends(t, 1, false)
	bsB[0].ID = "B"
	c := baseConfig(addrs(bsA))
	c.Clusters = append(c.Clusters, c.Clusters[0])
	c.Clusters[1].Name, c.Clusters[1].Endpoints = "other", addrs(bsB)
	c.Listeners[0].Protocol = "https"
	c.Listeners[0].TLS = []config.TLSCert{{CertFile: aCert, KeyFile: aKey}, {CertFile: bCert, KeyFile: bKey}}
	c.Listeners[0].Routes = []config.Route{{SNI: "b.edge.test", Cluster: "other"}}
	tlsL4 := c.Listeners[0]
	tlsL4.Name, tlsL4.Address, tlsL4.Protocol = "l4tls", "127.0.0.1:0", "tls"
	c.Listeners = append(c.Listeners, tlsL4)
	h := startLB(t, c)

	for sni, want := range map[string]string{"a.edge.test": "b1", "b.edge.test": "B"} {
		resp, err := ca.client(sni).Get("https://" + h.s.ListenerAddr("web") + "/")
		must(t, err)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if got := resp.Header.Get("X-Backend"); got != want || resp.TLS.PeerCertificates[0].Subject.CommonName != sni {
			t.Errorf("SNI %s: backend %s cert %s", sni, got, resp.TLS.PeerCertificates[0].Subject.CommonName)
		}
		// Same over the L4 TLS listener (TLS terminated, bytes proxied).
		resp, err = ca.client(sni).Get("https://" + h.s.ListenerAddr("l4tls") + "/")
		must(t, err)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if got := resp.Header.Get("X-Backend"); got != want {
			t.Errorf("L4 TLS SNI %s: backend %s", sni, got)
		}
	}
	var sb strings.Builder
	h.s.m.reg.Write(&sb)
	if !strings.Contains(sb.String(), `edgelb_tls_cert_not_after_seconds{listener="web",server_name="b.edge.test"}`) {
		t.Error("cert expiry metric missing")
	}
	st := h.s.Status()
	for _, l := range st.Listeners {
		for _, cs := range l.Certs {
			if cs.ServerName == "b.edge.test" && (cs.DaysLeft < 1.4 || cs.DaysLeft > 1.6) {
				t.Errorf("b.edge.test days_left %.2f, want ~1.5", cs.DaysLeft)
			}
		}
	}
}

func TestExpiredCertIsRejectedOnReload(t *testing.T) {
	ca := newCA(t)
	good, goodKey := ca.leaf(t, time.Now().Add(48*time.Hour), "a.edge.test")
	bad, badKey := ca.leaf(t, time.Now().Add(-time.Minute), "a.edge.test")
	bs := startBackends(t, 1, false)
	c := baseConfig(addrs(bs))
	c.Listeners[0].Protocol = "https"
	c.Listeners[0].TLS = []config.TLSCert{{CertFile: good, KeyFile: goodKey}}
	h := startLB(t, c)
	c.Listeners[0].TLS = []config.TLSCert{{CertFile: bad, KeyFile: badKey}}
	if err := h.reload(c); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired cert reload: %v", err)
	}
}

func TestHTTPProxyProtocolUsesPrivateConnections(t *testing.T) {
	bs := startBackends(t, 1, true)
	c := baseConfig(addrs(bs))
	c.Clusters[0].ProxyProtocol = true
	h := startLB(t, c)
	// Two clients from different source IPs on keep-alive connections: each
	// must be reported as itself, never as the other.
	for _, ip := range []string{"127.0.0.1", "127.0.0.3"} {
		if ip != "127.0.0.1" && runtime.GOOS != "linux" {
			continue
		}
		d := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}}
		cl := &http.Client{Transport: &http.Transport{DialContext: d.DialContext}}
		for i := 0; i < 3; i++ {
			resp, err := cl.Get(h.url("web"))
			must(t, err)
			var r backend.Response
			json.NewDecoder(resp.Body).Decode(&r)
			resp.Body.Close()
			if !strings.HasPrefix(r.Client, ip+":") {
				t.Fatalf("client %s reported as %s", ip, r.Client)
			}
		}
	}
}

func TestAdminDrainStopsTraffic(t *testing.T) {
	bs := startBackends(t, 2, false)
	h := startLB(t, baseConfig(addrs(bs)))
	resp, err := http.Post("http://"+h.s.AdminAddr()+"/admin/drain?cluster=app&endpoint="+bs[0].Addr(), "", nil)
	must(t, err)
	resp.Body.Close()
	before := bs[0].Requests.Load()
	runLoad(context.Background(), newClient(2), h.url("web"), 2, 100)
	if bs[0].Requests.Load() != before {
		t.Fatal("drained endpoint got traffic")
	}
	// Drain survives a reload that keeps the endpoint.
	must(t, h.reload(baseConfig(addrs(bs))))
	if !h.s.findEndpoint("app", bs[0].Addr()).drained.Load() {
		t.Fatal("drain lost on reload")
	}
	resp, err = http.Post("http://"+h.s.AdminAddr()+"/admin/drain?cluster=app&endpoint=1.2.3.4:5", "", nil)
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("unknown endpoint: %d", resp.StatusCode)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	bs := startBackends(t, 1, false)
	h := startLB(t, baseConfig(addrs(bs)))
	runLoad(context.Background(), newClient(1), h.url("web"), 1, 10)
	resp, err := http.Get("http://" + h.s.AdminAddr() + "/metrics")
	must(t, err)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{
		`edgelb_http_requests_total{listener="web",cluster="app",code_class="2xx"} 10`,
		`edgelb_http_request_duration_seconds_bucket{listener="web",cluster="app",le="0.25"}`,
		`edgelb_endpoint_healthy{cluster="app",endpoint="` + bs[0].Addr() + `"} 1`,
		`edgelb_config_last_reload_successful 1`,
		`edgelb_retry_budget_remaining{cluster="app"}`,
		`process_open_fds`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}
