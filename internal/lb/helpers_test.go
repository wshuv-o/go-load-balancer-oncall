package lb

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/backend"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/config"
)

func dur(d time.Duration) config.Duration { return config.Duration(d) }

// startBackends starts n HTTP test backends.
func startBackends(t *testing.T, n int, proxyProtocol bool) []*backend.Backend {
	t.Helper()
	var bs []*backend.Backend
	for i := 0; i < n; i++ {
		b := backend.New(fmt.Sprintf("b%d", i+1), proxyProtocol)
		if err := b.ServeHTTP("127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Close() })
		bs = append(bs, b)
	}
	return bs
}

func addrs(bs []*backend.Backend) []string {
	var a []string
	for _, b := range bs {
		a = append(a, b.Addr())
	}
	return a
}

// baseConfig is one plain-HTTP listener in front of one cluster.
func baseConfig(endpoints []string) *config.Config {
	return &config.Config{
		Admin:            "127.0.0.1:0",
		DrainTimeout:     dur(5 * time.Second),
		ReloadHealthGate: dur(2 * time.Second),
		Listeners: []config.Listener{{Name: "web", Address: "127.0.0.1:0", Protocol: "http", Cluster: "app",
			Timers: config.ListenTimer{ReadHeader: dur(5 * time.Second), Idle: dur(60 * time.Second), Request: dur(10 * time.Second)}}},
		Clusters: []config.Cluster{{
			Name: "app", Endpoints: endpoints, LBPolicy: "least_request",
			ConnectTimeout: dur(time.Second), PerTryTimeout: dur(5 * time.Second), MaxIdlePerEndpoint: 64,
			HealthCheck: &config.HealthCheck{Type: "http", Path: "/healthz", Interval: dur(100 * time.Millisecond),
				Timeout: dur(80 * time.Millisecond), HealthyThreshold: 1, UnhealthyThreshold: 2},
			Retry: &config.Retry{MaxRetries: 2, On: []string{"connect-failure", "reset"}, BudgetPercent: 20, MinRetriesPerSecond: 3},
		}},
	}
}

type harness struct {
	t    *testing.T
	s    *Server
	path string
}

func writeConfig(t *testing.T, path string, c *config.Config) {
	t.Helper()
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func startLB(t *testing.T, c *config.Config) *harness {
	t.Helper()
	path := filepath.Join(t.TempDir(), "edge-lb.json")
	writeConfig(t, path, c)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() && os.Getenv("EDGELB_TEST_LOG") != "" {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	s := New(path, log)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return &harness{t: t, s: s, path: path}
}

func (h *harness) reload(c *config.Config) error {
	writeConfig(h.t, h.path, c)
	_, err := h.s.Reload()
	return err
}

func (h *harness) url(listener string) string { return "http://" + h.s.ListenerAddr(listener) + "/" }

func newClient(conns int) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		MaxIdleConns: conns, MaxIdleConnsPerHost: conns, DisableCompression: true}}
}

// loadResult is what a load run saw.
type loadResult struct {
	ok, errs   int64
	firstErr   atomic.Value
	perBackend sync.Map // backend id -> *atomic.Int64
}

func (r *loadResult) count(id string) int64 {
	if v, ok := r.perBackend.Load(id); ok {
		return v.(*atomic.Int64).Load()
	}
	return 0
}

func (r *loadResult) String() string {
	fe, _ := r.firstErr.Load().(string)
	return fmt.Sprintf("ok=%d errors=%d first_error=%q", r.ok, r.errs, fe)
}

// runLoad sends GETs from conc workers until ctx ends (or n requests total if n > 0).
func runLoad(ctx context.Context, client *http.Client, url string, conc int, n int64) *loadResult {
	res := &loadResult{}
	var sent atomic.Int64
	var ok, errs atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < conc; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				if n > 0 && sent.Add(1) > n {
					return
				}
				var info httptrace.GotConnInfo
				tctx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { info = i }})
				req, _ := http.NewRequestWithContext(tctx, "GET", url, nil)
				resp, err := client.Do(req)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					errs.Add(1)
					res.firstErr.CompareAndSwap(nil, fmt.Sprintf("%v (conn reused=%v idle=%v)", err, info.Reused, info.WasIdle))
					continue
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					errs.Add(1)
					res.firstErr.CompareAndSwap(nil, fmt.Sprintf("status %d %s", resp.StatusCode, resp.Header.Get("X-Edge-LB-Error")))
					continue
				}
				ok.Add(1)
				id := resp.Header.Get("X-Backend")
				v, _ := res.perBackend.LoadOrStore(id, &atomic.Int64{})
				v.(*atomic.Int64).Add(1)
			}
		}()
	}
	wg.Wait()
	res.ok, res.errs = ok.Load(), errs.Load()
	return res
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ---- certificates ----

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCA(t *testing.T) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "edge-lb test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// leaf writes a cert/key pair for names, valid until notAfter, and returns the paths.
func (ca *testCA) leaf(t *testing.T, notAfter time.Time, names ...string) (string, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cp, kp := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	kb, _ := x509.MarshalECPrivateKey(key)
	os.WriteFile(cp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
	os.WriteFile(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	return cp, kp
}

func (ca *testCA) client(sni string) *http.Client {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.pem)
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: sni}}}
}
