//go:build linux

package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/lb"
)

// Fixed ports: everything runs inside a private network namespace.
const (
	lbAdmin   = "127.0.0.1:9901"
	lbTLS     = "127.0.0.1:8443"
	promAddr  = "127.0.0.1:9090"
	amAddr    = "127.0.0.1:9093"
	sinkAddr  = "127.0.0.1:9095"
	loadRate  = 200
	sniName   = "app.edge.test"
	nBackends = 3
)

func backendAddr(i int) string      { return fmt.Sprintf("127.0.0.1:%d", 9001+i) }
func backendAdminAddr(i int) string { return fmt.Sprintf("127.0.0.1:%d", 9101+i) }

// proc is a child process. Every child gets Pdeathsig, so nothing outlives
// the harness even if it is killed.
type proc struct {
	name string
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

var (
	procsMu sync.Mutex
	procs   []*proc
)

func start(name, logPath string, env []string, bin string, args ...string) (*proc, error) {
	logf, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		logf.Close()
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	p := &proc{name: name, cmd: cmd, done: make(chan struct{})}
	go func() { p.err = cmd.Wait(); logf.Close(); close(p.done) }()
	procsMu.Lock()
	procs = append(procs, p)
	procsMu.Unlock()
	return p, nil
}

func (p *proc) running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// stop sends SIGTERM to the process group, then SIGKILL after grace.
func (p *proc) stop(grace time.Duration) {
	if !p.running() {
		return
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(grace):
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		<-p.done
	}
}

func (p *proc) kill() {
	if p.running() {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		<-p.done
	}
}

func stopAll() {
	procsMu.Lock()
	ps := append([]*proc(nil), procs...)
	procs = nil
	procsMu.Unlock()
	for i := len(ps) - 1; i >= 0; i-- {
		ps[i].stop(5 * time.Second)
	}
}

// ---- alert sink: the Alertmanager webhook receiver ----

// Received is one alert as delivered by Alertmanager, with the time it arrived.
type Received struct {
	At        time.Time         `json:"received_at"`
	Receiver  string            `json:"receiver"`
	Status    string            `json:"status"`
	Alertname string            `json:"alertname"`
	Severity  string            `json:"severity"`
	Labels    map[string]string `json:"labels"`
	StartsAt  time.Time         `json:"starts_at"`
	Summary   string            `json:"summary"`
}

type sink struct {
	mu   sync.Mutex
	all  []Received
	log  *os.File
	srv  *http.Server
	wake chan struct{}
}

func startSink(logPath string) (*sink, error) {
	f, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	s := &sink{log: f, wake: make(chan struct{}, 1)}
	mux := http.NewServeMux()
	handle := func(receiver string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			now := time.Now()
			var msg struct {
				Alerts []struct {
					Status      string            `json:"status"`
					Labels      map[string]string `json:"labels"`
					Annotations map[string]string `json:"annotations"`
					StartsAt    time.Time         `json:"startsAt"`
				} `json:"alerts"`
			}
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			s.mu.Lock()
			for _, a := range msg.Alerts {
				rec := Received{At: now, Receiver: receiver, Status: a.Status, Alertname: a.Labels["alertname"],
					Severity: a.Labels["severity"], Labels: a.Labels, StartsAt: a.StartsAt, Summary: a.Annotations["summary"]}
				s.all = append(s.all, rec)
				b, _ := json.Marshal(rec)
				s.log.Write(append(b, '\n'))
			}
			s.mu.Unlock()
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
	}
	mux.HandleFunc("POST /page", handle("pager"))
	mux.HandleFunc("POST /ticket", handle("tickets"))
	ln, err := net.Listen("tcp", sinkAddr)
	if err != nil {
		return nil, err
	}
	s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go s.srv.Serve(ln)
	return s, nil
}

func (s *sink) close() {
	s.srv.Close()
	s.log.Close()
}

// first returns the first firing alert received at or after since whose name is in names.
func (s *sink) first(since time.Time, names []string) (Received, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.all {
		if r.Status != "firing" || r.At.Before(since) {
			continue
		}
		for _, n := range names {
			if r.Alertname == n {
				return r, true
			}
		}
	}
	return Received{}, false
}

func (s *sink) since(t time.Time) []Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Received
	for _, r := range s.all {
		if !r.At.Before(t) {
			out = append(out, r)
		}
	}
	return out
}

// ---- the stack ----

// Env is one scenario's running stack.
type Env struct {
	h         *harness
	dir       string
	certs     string
	cfgPath   string
	backends  [nBackends]*proc
	lb        *proc
	prom, am  *proc
	loadgen   *proc
	attacker  *attacker
	sink      *sink
	statsPath string
	bugs      string
	client    *http.Client
	notes     []string
}

func (e *Env) note(f string, a ...any) {
	msg := fmt.Sprintf(f, a...)
	e.notes = append(e.notes, msg)
	logf("    %s", msg)
}

func (e *Env) startBackend(i int) error {
	p, err := start(fmt.Sprintf("backend-%d", i+1), filepath.Join(e.dir, fmt.Sprintf("backend-%d.log", i+1)), nil,
		e.h.bin("backend"), "-listen", backendAddr(i), "-admin", backendAdminAddr(i), "-id", fmt.Sprintf("b%d", i+1))
	if err != nil {
		return err
	}
	e.backends[i] = p
	return waitTCP(backendAddr(i), 5*time.Second)
}

func (e *Env) writeConfig(endpoints []string) error {
	tmpl, err := os.ReadFile(filepath.Join(e.h.repo, "deploy/gameday/edge-lb.json.tmpl"))
	if err != nil {
		return err
	}
	var q []string
	for _, ep := range endpoints {
		q = append(q, `"`+ep+`"`)
	}
	s := strings.ReplaceAll(string(tmpl), "{{CERTS}}", e.certs)
	s = strings.ReplaceAll(s, "{{ENDPOINTS}}", strings.Join(q, ", "))
	tmp := e.cfgPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(s), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, e.cfgPath)
}

func defaultEndpoints() []string {
	var eps []string
	for i := 0; i < nBackends; i++ {
		eps = append(eps, backendAddr(i))
	}
	return eps
}

// newEnv starts backends, the LB, Prometheus, Alertmanager, the alert sink
// and open-loop load, and waits until Prometheus is scraping the LB.
func (h *harness) newEnv(name, bugs string) (*Env, error) {
	dir := filepath.Join(h.work, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	e := &Env{h: h, dir: dir, certs: filepath.Join(dir, "certs"), cfgPath: filepath.Join(dir, "edge-lb.json"),
		statsPath: filepath.Join(dir, "loadgen.jsonl"), bugs: bugs, client: &http.Client{Timeout: 10 * time.Second}}
	if out, err := exec.Command(filepath.Join(h.repo, "scripts/gen-certs.sh"), e.certs, "90").CombinedOutput(); err != nil {
		return nil, fmt.Errorf("gen-certs: %v: %s", err, out)
	}
	for i := 0; i < nBackends; i++ {
		if err := e.startBackend(i); err != nil {
			return e, err
		}
	}
	if err := e.writeConfig(defaultEndpoints()); err != nil {
		return e, err
	}
	var env []string
	args := []string{"-config", e.cfgPath, "-rlimit-nofile", "1024"}
	if bugs != "" {
		env = append(env, "EDGELB_ALLOW_BUGS=1")
		args = append(args, "-inject-bug", bugs)
	}
	var err error
	if e.lb, err = start("edge-lb", filepath.Join(dir, "edge-lb.log"), env, h.bin("edge-lb"), args...); err != nil {
		return e, err
	}
	if err := waitTCP(lbTLS, 10*time.Second); err != nil {
		return e, fmt.Errorf("edge-lb did not start: %w", err)
	}
	if e.sink, err = startSink(filepath.Join(dir, "alerts.jsonl")); err != nil {
		return e, err
	}
	// Prometheus and Alertmanager use the repo's config files unmodified.
	promDir := filepath.Join(dir, "prometheus")
	os.MkdirAll(promDir, 0o755)
	for _, f := range []string{"prometheus.yml", "rules.yml"} {
		if err := copyFile(filepath.Join(h.repo, "deploy/prometheus", f), filepath.Join(promDir, f)); err != nil {
			return e, err
		}
	}
	if e.am, err = start("alertmanager", filepath.Join(dir, "alertmanager.log"), nil, h.tool("alertmanager"),
		"--config.file="+filepath.Join(h.repo, "deploy/alertmanager/alertmanager.yml"),
		"--storage.path="+filepath.Join(dir, "am-data"), "--web.listen-address="+amAddr,
		"--cluster.listen-address="); err != nil {
		return e, err
	}
	if e.prom, err = start("prometheus", filepath.Join(dir, "prometheus.log"), nil, h.tool("prometheus"),
		"--config.file="+filepath.Join(promDir, "prometheus.yml"), "--storage.tsdb.path="+filepath.Join(dir, "prom-data"),
		"--storage.tsdb.retention.time=2h", "--web.listen-address="+promAddr); err != nil {
		return e, err
	}
	if err := waitTCP(amAddr, 15*time.Second); err != nil {
		return e, fmt.Errorf("alertmanager: %w", err)
	}
	if err := waitTCP(promAddr, 15*time.Second); err != nil {
		return e, fmt.Errorf("prometheus: %w", err)
	}
	if e.loadgen, err = start("loadgen", filepath.Join(dir, "loadgen.log"), nil, h.bin("loadgen"),
		"-url", "https://"+lbTLS+"/", "-sni", sniName, "-ca", filepath.Join(e.certs, "ca.pem"),
		"-rate", fmt.Sprint(loadRate), "-c", "400", "-d", "0", "-timeout", "2s", "-stats", e.statsPath,
		"-label", name); err != nil {
		return e, err
	}
	// Wait until Prometheus has scraped the LB.
	deadline := time.Now().Add(30 * time.Second)
	for {
		v, err := e.promQuery(`up{job="edge-lb"}`)
		if err == nil && v == 1 {
			break
		}
		if time.Now().After(deadline) {
			return e, fmt.Errorf("prometheus never scraped edge-lb: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	return e, nil
}

func (e *Env) close() {
	if e.attacker != nil {
		e.attacker.stop()
	}
	for _, p := range []*proc{e.loadgen, e.prom, e.am, e.lb} {
		if p != nil {
			p.stop(10 * time.Second)
		}
	}
	for _, p := range e.backends {
		if p != nil {
			p.stop(5 * time.Second)
		}
	}
	if e.sink != nil {
		e.sink.close()
	}
	stopAll()
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

func waitTCP(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			c.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// promQuery returns the first sample of an instant query.
func (e *Env) promQuery(q string) (float64, error) {
	resp, err := e.client.Get("http://" + promAddr + "/api/v1/query?query=" + urlEscape(q))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var r struct {
		Data struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return 0, err
	}
	if len(r.Data.Result) == 0 {
		return 0, errors.New("no data")
	}
	var v float64
	_, err = fmt.Sscan(fmt.Sprint(r.Data.Result[0].Value[1]), &v)
	return v, err
}

func urlEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// status reads the LB's admin status.
func (e *Env) status() (lb.Status, error) {
	var st lb.Status
	resp, err := e.client.Get("http://" + lbAdmin + "/admin/status")
	if err != nil {
		return st, err
	}
	defer resp.Body.Close()
	err = json.NewDecoder(resp.Body).Decode(&st)
	return st, err
}

func (e *Env) endpoint(addr string) (lb.State, bool) {
	st, err := e.status()
	if err != nil {
		return lb.State{}, false
	}
	for _, c := range st.Clusters {
		for _, ep := range c.Endpoints {
			if ep.Addr == addr {
				return ep, true
			}
		}
	}
	return lb.State{}, false
}

func (e *Env) metric(name string) float64 {
	resp, err := e.client.Get("http://" + lbAdmin + "/metrics")
	if err != nil {
		return -1
	}
	defer resp.Body.Close()
	var sum float64
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, name) {
			var v float64
			if i := strings.LastIndexByte(line, ' '); i > 0 {
				fmt.Sscan(line[i+1:], &v)
				sum += v
			}
		}
	}
	return sum
}

// backendFault calls a backend's fault-control API.
func (e *Env) backendFault(i int, query string) error {
	path := "/fault?" + query
	if query == "" {
		path = "/fault/clear"
	}
	resp, err := e.client.Post("http://"+backendAdminAddr(i)+path, "", nil)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("fault %q: %s", query, resp.Status)
	}
	return nil
}

// run runs a command the way an operator would (runbook commands), with the
// runbook environment, and returns its combined output.
func (e *Env) run(cmdline string, extraEnv ...string) (string, error) {
	cmd := exec.Command("bash", "-euo", "pipefail", "-c", cmdline)
	cmd.Env = append(append(os.Environ(), e.runbookEnv()...), extraEnv...)
	cmd.Dir = e.h.repo
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

func (e *Env) runbookEnv() []string {
	return []string{
		"EDGE_ADMIN=" + lbAdmin,
		"EDGE_CONFIG=" + e.cfgPath,
		"CERTS=" + e.certs,
		"PROM=http://" + promAddr,
		"AM=http://" + amAddr,
		"PATH=" + e.h.binDir + ":" + e.h.toolsDir + ":" + os.Getenv("PATH"),
	}
}

// probeNewConns opens a brand-new TLS connection and sends one request every
// 100 ms from 127.0.0.1, like new users arriving. The loadgen reuses
// keep-alive connections, so on its own it can't see a listener that has
// stopped accepting new clients.
func (e *Env) probeNewConns() (stop func() (ok, failed int, firstErr string)) {
	pool := x509.NewCertPool()
	if pem, err := os.ReadFile(filepath.Join(e.certs, "ca.pem")); err == nil {
		pool.AppendCertsFromPEM(pem)
	}
	done := make(chan struct{})
	var mu sync.Mutex
	var okN, failN int
	var first string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: sniName}, DisableKeepAlives: true}
			c := &http.Client{Transport: tr, Timeout: 2 * time.Second}
			resp, err := c.Get("https://" + lbTLS + "/")
			mu.Lock()
			if err == nil && resp.StatusCode == 200 {
				okN++
			} else {
				failN++
				if first == "" {
					if err != nil {
						first = err.Error()
					} else {
						first = resp.Status
					}
				}
			}
			mu.Unlock()
			if resp != nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			tr.CloseIdleConnections()
		}
	}()
	return func() (int, int, string) {
		close(done)
		wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		return okN, failN, first
	}
}
