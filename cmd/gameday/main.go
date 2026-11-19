//go:build linux

// Command gameday runs the real edge-lb, real backends, real load, Prometheus
// with the repo's alert rules and Alertmanager with the repo's routing, then
// injects faults one at a time and measures time to detect (fault start to
// the alert arriving at the webhook receiver) and time to mitigate.
//
// It runs itself inside a new user + network namespace (unshare -rn), so it
// needs no root, can use tc netem, and can't clash with ports on the host.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

type harness struct {
	repo, binDir, toolsDir, work, out string
	warmup                            time.Duration
}

func (h *harness) bin(name string) string  { return filepath.Join(h.binDir, name) }
func (h *harness) tool(name string) string { return filepath.Join(h.toolsDir, name) }

func logf(f string, a ...any) {
	fmt.Printf("%s %s\n", time.Now().Format("15:04:05.000"), fmt.Sprintf(f, a...))
}

func main() {
	repo := flag.String("repo", ".", "repository root")
	binDir := flag.String("bin", "bin", "directory with edge-lb, backend, loadgen")
	tools := flag.String("tools", "", "directory with prometheus, promtool, alertmanager (default $TOOLS_DIR/bin or .tools/bin)")
	only := flag.String("scenarios", "all", "comma-separated scenario names, or all")
	bugsFlag := flag.String("bugs", "", "inject these bugs into edge-lb (test only); results go to results-bugs-*.md")
	out := flag.String("out", "gameday/results", "results directory")
	readme := flag.String("readme", "", "README to update between the gameday markers")
	warmup := flag.Duration("warmup", 60*time.Second, "clean traffic before each fault")
	workBase := flag.String("work", "", "parent directory for logs, TSDB and configs (default: $TMPDIR)")
	runbookCheck := flag.Bool("runbook-check", false, "run every sh block in docs/runbooks against a live stack instead")
	flag.Parse()

	abs := func(p string) string { a, _ := filepath.Abs(p); return a }
	h := &harness{repo: abs(*repo), binDir: abs(*binDir), out: abs(*out), warmup: *warmup}
	switch {
	case *tools != "":
		h.toolsDir = abs(*tools)
	case os.Getenv("TOOLS_DIR") != "":
		h.toolsDir = filepath.Join(os.Getenv("TOOLS_DIR"), "bin")
	default:
		h.toolsDir = filepath.Join(h.repo, ".tools/bin")
	}

	// Re-exec inside a new user + network namespace.
	if os.Getenv("EDGELB_GAMEDAY_NETNS") == "" {
		self, _ := os.Executable()
		cmd := exec.Command("unshare", append([]string{"-rn", "--", self}, os.Args[1:]...)...)
		cmd.Env = append(os.Environ(), "EDGELB_GAMEDAY_NETNS=1", "TOOLS_DIR="+filepath.Dir(h.toolsDir))
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				os.Exit(ee.ExitCode())
			}
			fmt.Fprintln(os.Stderr, "unshare -rn failed (unprivileged user namespaces disabled?):", err)
			os.Exit(1)
		}
		return
	}
	if out, err := exec.Command("ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "ip link set lo up: %v %s\n", err, out)
		os.Exit(1)
	}
	raiseNofile()
	for _, b := range []string{h.bin("edge-lb"), h.bin("backend"), h.bin("loadgen"), h.tool("prometheus"), h.tool("alertmanager")} {
		if _, err := os.Stat(b); err != nil {
			fmt.Fprintf(os.Stderr, "missing %s (run make build and scripts/fetch-tools.sh)\n", b)
			os.Exit(1)
		}
	}
	var err error
	if *workBase != "" {
		os.MkdirAll(*workBase, 0o755)
	}
	h.work, err = os.MkdirTemp(*workBase, "edge-lb-gameday-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.MkdirAll(h.out, 0o755)
	logf("game day: work dir %s (logs, TSDB, configs)", h.work)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() { <-sig; logf("interrupted: stopping every process"); stopAll(); os.Exit(130) }()

	if *runbookCheck {
		ok := h.runbookCheck()
		stopAll()
		if !ok {
			os.Exit(1)
		}
		return
	}

	var results []Result
	failed := 0
	for _, s := range scenarios() {
		if *only != "all" && !contains(strings.Split(*only, ","), s.name) {
			continue
		}
		r := h.runScenario(s, *bugsFlag)
		results = append(results, r)
		if !r.Pass {
			failed++
		}
		stopAll()
	}
	name := "latest"
	if *bugsFlag != "" {
		name = "bugs-" + strings.ReplaceAll(*bugsFlag, ",", "+")
	}
	if err := h.writeResults(name, *bugsFlag, results); err != nil {
		logf("writing results: %v", err)
	}
	if *readme != "" && *bugsFlag == "" && *only == "all" {
		if err := updateReadme(*readme, markdownTable(results)); err != nil {
			logf("README: %v", err)
		}
	}
	logf("done: %d scenarios, %d failed; results in %s", len(results), failed, h.out)
	if failed > 0 {
		os.Exit(1)
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if strings.TrimSpace(y) == x {
			return true
		}
	}
	return false
}

// Result is one scenario's outcome.
type Result struct {
	Scenario     string     `json:"scenario"`
	Fault        string     `json:"fault"`
	Bugs         string     `json:"bugs,omitempty"`
	DetectedBy   string     `json:"detected_by"`
	Severity     string     `json:"severity"`
	TTDSeconds   float64    `json:"ttd_seconds"` // -1: not detected
	Mitigation   string     `json:"mitigation"`
	TTMSeconds   float64    `json:"ttm_seconds"` // -1: not mitigated
	Requests     int        `json:"requests"`    // sent during the fault window
	ClientErrors int        `json:"client_errors"`
	ErrorKinds   string     `json:"client_error_kinds,omitempty"`
	ErrPct       float64    `json:"client_error_pct"`
	SlowPct      float64    `json:"client_slow_pct"`
	WorstP99ms   float64    `json:"worst_1s_p99_ms"`
	ErrorSeconds int        `json:"seconds_with_errors"`
	FaultSeconds float64    `json:"fault_seconds"`
	Alerts       []AlertRel `json:"alerts"`
	Noise        []string   `json:"alerts_before_fault,omitempty"`
	Notes        []string   `json:"notes,omitempty"`
	Checks       []string   `json:"failed_checks,omitempty"`
	Pass         bool       `json:"pass"`
	Started      time.Time  `json:"started"`
}

// AlertRel is a received alert relative to fault start.
type AlertRel struct {
	AfterSeconds float64 `json:"after_fault_s"`
	Status       string  `json:"status"`
	Name         string  `json:"alertname"`
	Severity     string  `json:"severity"`
	Summary      string  `json:"summary"`
}

func (h *harness) runScenario(s scenario, bugs string) (r Result) {
	r = Result{Scenario: s.name, Fault: s.fault, Bugs: bugs, TTDSeconds: -1, TTMSeconds: -1, Started: time.Now()}
	logf("=== %s: %s %s", s.name, s.fault, map[bool]string{true: "(bugs: " + bugs + ")", false: ""}[bugs != ""])
	e, err := h.newEnv(s.name, bugs)
	defer func() {
		if e != nil {
			e.close()
			r.Notes = append(r.Notes, e.notes...)
			copyFile(filepath.Join(e.dir, "alerts.jsonl"), filepath.Join(h.out, "alerts-"+s.name+suffix(bugs)+".jsonl"))
		}
	}()
	if err != nil {
		r.Checks = append(r.Checks, "stack failed to start: "+err.Error())
		logf("  FAIL: %v", err)
		return r
	}
	logf("  stack up; %v of clean traffic", h.warmup)
	time.Sleep(h.warmup)
	for _, a := range e.sink.since(r.Started) {
		if a.Status == "firing" {
			r.Noise = append(r.Noise, a.Alertname+"/"+a.Severity)
		}
	}

	t0 := time.Now()
	logf("  inject: %s", s.fault)
	var stopProbe func() (int, int, string)
	if s.probeNewConns {
		stopProbe = e.probeNewConns()
	}
	if err := s.inject(e); err != nil {
		r.Checks = append(r.Checks, "inject: "+err.Error())
		logf("  FAIL inject: %v", err)
		return r
	}
	// Watch the whole fault window. Isolation can flap (an endpoint on a
	// lossy link passes two health checks and comes back), so time to
	// mitigate is when the faulty part last left the traffic path for good.
	// The on-call runs the runbook once: when the alert arrives if the LB
	// hasn't isolated the fault, or later if the fault comes back into
	// rotation ("if it keeps getting ejected, drain it").
	deadline := t0.Add(4 * time.Minute)
	var tDet, tIso, stopAt time.Time
	isolatedNow, ranRunbook, entries := false, false, 0
	how := ""
	for {
		now := time.Now()
		if !stopAt.IsZero() && now.After(stopAt) {
			break
		}
		if stopAt.IsZero() && (now.After(deadline) || (!tDet.IsZero() && isolatedNow)) {
			stopAt = now.Add(20 * time.Second) // fault stays on so client numbers cover life after mitigation
		}
		ok, why := s.isolated(e)
		if ok && !isolatedNow {
			tIso, how = now, why
			entries++
			logf("  out of the traffic path after %.1fs: %s", now.Sub(t0).Seconds(), why)
		} else if !ok && isolatedNow {
			logf("  back in the traffic path after %.1fs (fault still active)", now.Sub(t0).Seconds())
		}
		isolatedNow = ok
		if tDet.IsZero() {
			if a, found := e.sink.first(t0, s.expect); found {
				tDet = a.At
				r.DetectedBy, r.Severity = a.Alertname, a.Severity
				logf("  detected after %.1fs: %s (%s)", tDet.Sub(t0).Seconds(), a.Alertname, a.Severity)
			}
		}
		if !tDet.IsZero() && !isolatedNow && !ranRunbook && s.runbook != "" {
			ranRunbook = true
			cmd := s.runbook
			if len(s.runbookVars) > 0 {
				cmd = strings.Join(s.runbookVars, " ") + " bash -c '" + s.runbook + "'"
			}
			logf("  on-call runs the runbook after %.1fs: %s", time.Since(t0).Seconds(), cmd)
			if outp, err := e.run(cmd); err != nil {
				e.note("runbook command failed: %v: %s", err, firstLines(outp, 3))
			}
			continue
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !tDet.IsZero() {
		r.TTDSeconds = round1(tDet.Sub(t0).Seconds())
	}
	if isolatedNow {
		r.TTMSeconds = round1(tIso.Sub(t0).Seconds())
		if ranRunbook && strings.Contains(how, "drained") || ranRunbook && !strings.Contains(s.runbook, "drain") {
			r.Mitigation = "runbook: `" + s.runbook + "` (" + how + ")"
		} else {
			r.Mitigation = "automatic: " + how
		}
	}
	if entries > 1 {
		e.note("the faulty part left the traffic path %d times: it came back %d time(s) while the fault was still active", entries, entries-1)
	}
	tClear := time.Now()
	if stopProbe != nil {
		ok, failed, first := stopProbe()
		e.note("new-connection probe (a fresh TLS connection + GET every 100 ms from 127.0.0.1): %d ok, %d failed%s",
			ok, failed, map[bool]string{true: " (first error: " + first + ")", false: ""}[first != ""])
		if ok+failed > 0 && float64(failed)/float64(ok+failed) > 0.01 {
			r.Checks = append(r.Checks, fmt.Sprintf("new clients turned away: %d of %d fresh connections failed", failed, ok+failed))
		}
	}
	if err := s.clear(e); err != nil {
		r.Checks = append(r.Checks, "clear: "+err.Error())
	}
	logf("  fault cleared after %.0fs", tClear.Sub(t0).Seconds())
	if s.afterClear != nil {
		if err := s.afterClear(e); err != nil {
			r.Checks = append(r.Checks, err.Error())
			logf("  check failed: %v", err)
		}
	}
	time.Sleep(3 * time.Second)
	e.loadgen.stop(10 * time.Second) // flushes the last second of stats
	r.FaultSeconds = round1(tClear.Sub(t0).Seconds())

	st := readStats(e.statsPath, t0, tClear)
	r.Requests, r.ClientErrors, r.WorstP99ms, r.ErrorSeconds = st.sent, st.errs, st.worstP99, st.errSeconds
	if st.errs > 0 {
		r.ErrorKinds = fmt.Sprintf("5xx %d, connection %d, client timeout (2 s) %d, over in-flight cap %d", st.e5xx, st.eConn, st.eTimeout, st.eOverload)
	}
	if st.sent > 0 {
		r.ErrPct = round3(100 * float64(st.errs) / float64(st.sent))
		r.SlowPct = round3(100 * float64(st.slow) / float64(st.sent))
	}
	for _, a := range e.sink.since(t0) {
		r.Alerts = append(r.Alerts, AlertRel{AfterSeconds: round1(a.At.Sub(t0).Seconds()), Status: a.Status,
			Name: a.Alertname, Severity: a.Severity, Summary: a.Summary})
	}

	if tDet.IsZero() {
		r.Checks = append(r.Checks, fmt.Sprintf("no expected alert (%s) within 4m", strings.Join(s.expect, ", ")))
	}
	if tIso.IsZero() {
		r.Checks = append(r.Checks, "fault never isolated or mitigated")
	}
	if r.ErrPct > s.maxErrPct {
		r.Checks = append(r.Checks, fmt.Sprintf("clients saw %.2f%% errors over the fault window (page-rate burn is %.2f%%)", r.ErrPct, s.maxErrPct))
	}
	if r.SlowPct > s.maxSlowPct {
		r.Checks = append(r.Checks, fmt.Sprintf("%.2f%% of client requests over 250 ms (page-rate burn is %.1f%%)", r.SlowPct, s.maxSlowPct))
	}
	r.Pass = len(r.Checks) == 0
	logf("  %s: TTD %s, TTM %s, client errors %d/%d (%.3f%%), slow %.2f%%, worst p99 %.0f ms",
		map[bool]string{true: "PASS", false: "FAIL"}[r.Pass], secs(r.TTDSeconds), secs(r.TTMSeconds),
		r.ClientErrors, r.Requests, r.ErrPct, r.SlowPct, r.WorstP99ms)
	for _, c := range r.Checks {
		logf("    failed check: %s", c)
	}
	return r
}

func suffix(bugs string) string {
	if bugs == "" {
		return ""
	}
	return "-bugs-" + strings.ReplaceAll(bugs, ",", "+")
}

func round1(x float64) float64 { return float64(int64(x*10+0.5)) / 10 }
func round3(x float64) float64 { return float64(int64(x*1000+0.5)) / 1000 }

func secs(x float64) string {
	if x < 0 {
		return "none"
	}
	return fmt.Sprintf("%.1f s", x)
}

type stats struct {
	sent, errs, slow, errSeconds     int
	e5xx, eConn, eTimeout, eOverload int
	worstP99                         float64
}

// readStats sums the loadgen's per-second records whose send second falls
// in [from, to).
func readStats(path string, from, to time.Time) stats {
	var st stats
	f, err := os.Open(path)
	if err != nil {
		return st
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	lo, hi := from.Truncate(time.Second).UnixMilli(), to.UnixMilli()
	for sc.Scan() {
		var raw map[string]float64
		if json.Unmarshal(sc.Bytes(), &raw) != nil {
			continue
		}
		if t := int64(raw["t"]); t < lo || t >= hi {
			continue
		}
		e := int(raw["err_5xx"] + raw["err_conn"] + raw["err_timeout"] + raw["err_overload"])
		st.e5xx += int(raw["err_5xx"])
		st.eConn += int(raw["err_conn"])
		st.eTimeout += int(raw["err_timeout"])
		st.eOverload += int(raw["err_overload"])
		st.sent += int(raw["sent"])
		st.errs += e
		st.slow += int(raw["slow"])
		if e > 0 {
			st.errSeconds++
		}
		if raw["p99_ms"] > st.worstP99 {
			st.worstP99 = raw["p99_ms"]
		}
	}
	return st
}

// ---- reporting ----

func markdownTable(rs []Result) string {
	var b strings.Builder
	b.WriteString("| Fault | Detected by | Time to detect | Mitigation | Time to mitigate | Client errors (fault window) | Requests > 250 ms | Worst 1 s p99 | Result |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range rs {
		det := "not detected"
		if r.TTDSeconds >= 0 {
			det = fmt.Sprintf("`%s` (%s)", r.DetectedBy, r.Severity)
		}
		mit := r.Mitigation
		if mit == "" {
			mit = "not mitigated"
		}
		res := "pass"
		if !r.Pass {
			res = "**FAIL**: " + strings.Join(r.Checks, "; ")
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %d of %d (%.3f%%) | %.2f%% | %.0f ms | %s |\n",
			r.Fault, det, secs(r.TTDSeconds), mit, secs(r.TTMSeconds), r.ClientErrors, r.Requests, r.ErrPct,
			r.SlowPct, r.WorstP99ms, res)
	}
	return b.String()
}

func (h *harness) writeResults(name, bugs string, rs []Result) error {
	b, _ := json.MarshalIndent(rs, "", "  ")
	if err := os.WriteFile(filepath.Join(h.out, name+".json"), b, 0o644); err != nil {
		return err
	}
	var md strings.Builder
	fmt.Fprintf(&md, "# Game day results (%s)\n\n", name)
	fmt.Fprintf(&md, "Generated by `cmd/gameday` on %s. Do not edit by hand.\n\n", time.Now().UTC().Format("2006-01-02 15:04 MST"))
	if bugs != "" {
		fmt.Fprintf(&md, "**Injected bugs: `%s`.** A FAIL here means the game day caught the bug.\n\n", bugs)
	}
	md.WriteString("Load: 200 req/s open-loop HTTPS from `loadgen`. Prometheus scrapes every 5 s and evaluates every 5 s; Alertmanager group_wait is 5 s. ")
	md.WriteString("Time to detect = fault injected to the first expected alert arriving at the webhook receiver. ")
	md.WriteString("Time to mitigate = fault injected to the faulty part leaving the traffic path (or the fault being neutralized), whether the LB did it or the runbook command did.\n\n")
	md.WriteString(markdownTable(rs))
	for _, r := range rs {
		fmt.Fprintf(&md, "\n## %s\n\n%s. Fault held for %.0f s. Requests in the fault window: %d; errors: %d over %d distinct seconds.\n\n",
			r.Scenario, r.Fault, r.FaultSeconds, r.Requests, r.ClientErrors, r.ErrorSeconds)
		if r.ErrorKinds != "" {
			fmt.Fprintf(&md, "Client errors by kind: %s.\n\n", r.ErrorKinds)
		}
		if len(r.Noise) > 0 {
			fmt.Fprintf(&md, "Alerts firing before the fault (noise): %s\n\n", strings.Join(r.Noise, ", "))
		}
		if len(r.Alerts) > 0 {
			md.WriteString("| After fault | Status | Alert | Severity | Summary |\n|---|---|---|---|---|\n")
			sort.Slice(r.Alerts, func(i, j int) bool { return r.Alerts[i].AfterSeconds < r.Alerts[j].AfterSeconds })
			for _, a := range r.Alerts {
				fmt.Fprintf(&md, "| %.1f s | %s | %s | %s | %s |\n", a.AfterSeconds, a.Status, a.Name, a.Severity, a.Summary)
			}
			md.WriteString("\n")
		}
		for _, n := range r.Notes {
			fmt.Fprintf(&md, "- %s\n", n)
		}
		for _, c := range r.Checks {
			fmt.Fprintf(&md, "- **failed check:** %s\n", c)
		}
	}
	return os.WriteFile(filepath.Join(h.out, name+".md"), []byte(md.String()), 0o644)
}

var readmeMarkers = regexp.MustCompile(`(?s)(<!-- gameday:begin -->\n).*?(<!-- gameday:end -->)`)

func updateReadme(path, table string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !readmeMarkers.Match(b) {
		return fmt.Errorf("no <!-- gameday:begin --> / <!-- gameday:end --> markers in %s", path)
	}
	stamp := fmt.Sprintf("_Generated by `make gameday` on %s; see [gameday/results/latest.md](gameday/results/latest.md) for every alert received._\n\n",
		time.Now().UTC().Format("2006-01-02"))
	out := readmeMarkers.ReplaceAll(b, []byte("${1}"+strings.ReplaceAll(stamp+table, "$", "$$")+"${2}"))
	return os.WriteFile(path, out, 0o644)
}
