//go:build linux

package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

type scenario struct {
	name  string
	fault string
	// expect: alerts that count as detecting this fault (first one wins).
	expect []string
	inject func(e *Env) error
	// isolated reports whether the faulty component is out of the traffic
	// path (or the fault otherwise neutralized), and how.
	isolated func(e *Env) (bool, string)
	// runbook is the mitigation command from the alert's runbook, run as the
	// on-call engineer would when the alert arrives, if the LB hasn't already
	// isolated the fault itself. Variables come from runbookVars.
	runbook     string
	runbookVars []string
	clear       func(e *Env) error
	// afterClear runs after the fault is removed (e.g. check re-admission).
	afterClear func(e *Env) error
	// probeNewConns: also measure whether brand-new client connections get through.
	probeNewConns bool
	// maxErrPct / maxSlowPct: the LB must keep a single fault from burning
	// the error budget at page rate (14.4x) over the fault window.
	maxErrPct, maxSlowPct float64
}

const (
	pageErrPct  = 14.4 * 0.1 // 14.4x burn of a 99.9% availability SLO, in %
	pageSlowPct = 14.4 * 1.0 // 14.4x burn of a 99%-under-250ms latency SLO, in %
)

func notAvailable(addr string) func(e *Env) (bool, string) {
	return func(e *Env) (bool, string) {
		ep, ok := e.endpoint(addr)
		if !ok {
			return false, ""
		}
		switch {
		case ep.Drained:
			return true, "drained"
		case !ep.Healthy:
			return true, "marked unhealthy by active health checks"
		case ep.Ejected:
			return true, "ejected by outlier detection"
		}
		return false, ""
	}
}

var drainCmd = `edge-lb ctl drain "$CLUSTER" "$ENDPOINT"`

func scenarios() []scenario {
	b2, b3 := backendAddr(1), backendAddr(2)
	return []scenario{
		{
			name:     "backend-kill",
			fault:    "backend b2 killed (SIGKILL)",
			expect:   []string{"EdgeLBEndpointDown", "EdgeLBEndpointEjected", "EdgeLBAvailabilityBudgetBurn", "EdgeLBClusterDegraded"},
			inject:   func(e *Env) error { e.backends[1].kill(); return nil },
			isolated: notAvailable(b2),
			runbook:  drainCmd, runbookVars: []string{"CLUSTER=app", "ENDPOINT=" + b2},
			clear: func(e *Env) error {
				if err := e.startBackend(1); err != nil {
					return err
				}
				return e.undrain(b2)
			},
			maxErrPct: pageErrPct, maxSlowPct: pageSlowPct,
		},
		{
			name:     "backend-slow",
			fault:    "backend b2 +500 ms latency",
			expect:   []string{"EdgeLBUpstreamLatencyHigh", "EdgeLBLatencyBudgetBurn"},
			inject:   func(e *Env) error { return e.backendFault(1, "latency=500ms") },
			isolated: notAvailable(b2),
			runbook:  drainCmd, runbookVars: []string{"CLUSTER=app", "ENDPOINT=" + b2},
			clear: func(e *Env) error {
				if err := e.backendFault(1, ""); err != nil {
					return err
				}
				return e.undrain(b2)
			},
			maxErrPct: pageErrPct, maxSlowPct: pageSlowPct,
		},
		{
			name:     "backend-5xx",
			fault:    "backend b2 returns 503 for 30% of requests",
			expect:   []string{"EdgeLBEndpointEjected", "EdgeLBAvailabilityBudgetBurn"},
			inject:   func(e *Env) error { return e.backendFault(1, "error_rate=0.3") },
			isolated: notAvailable(b2),
			runbook:  drainCmd, runbookVars: []string{"CLUSTER=app", "ENDPOINT=" + b2},
			clear: func(e *Env) error {
				if err := e.backendFault(1, ""); err != nil {
					return err
				}
				return e.undrain(b2) // in case the on-call drained it
			},
			afterClear: func(e *Env) error {
				// Once fixed, the endpoint must be re-admitted when its
				// ejection time runs out (and take traffic again).
				ep, _ := e.endpoint(b2)
				wait := 10 * time.Second
				if ep.Ejected {
					wait += max(0, time.Until(ep.EjectedUntil))
				}
				deadline := time.Now().Add(wait)
				for time.Now().Before(deadline) {
					if ep, ok := e.endpoint(b2); ok && ep.Available {
						e.note("b2 re-admitted after the fault was cleared (ejection count %d)", ep.EjectCount)
						return nil
					}
					time.Sleep(500 * time.Millisecond)
				}
				return fmt.Errorf("b2 still not available %v after the fault was cleared (ejected_until had passed)", wait.Round(time.Second))
			},
			maxErrPct: pageErrPct, maxSlowPct: pageSlowPct,
		},
		{
			name:  "network-loss",
			fault: "tc netem on b3's port: 30% packet loss + 100 ms delay each way",
			expect: []string{"EdgeLBUpstreamLatencyHigh", "EdgeLBEndpointDown", "EdgeLBEndpointFlapping",
				"EdgeLBLatencyBudgetBurn", "EdgeLBEndpointEjected", "EdgeLBAvailabilityBudgetBurn"},
			inject:   func(e *Env) error { return netem(true, b3) },
			isolated: notAvailable(b3),
			runbook:  drainCmd, runbookVars: []string{"CLUSTER=app", "ENDPOINT=" + b3},
			clear: func(e *Env) error {
				if err := netem(false, b3); err != nil {
					return err
				}
				return e.undrain(b3)
			},
			maxErrPct: pageErrPct, maxSlowPct: pageSlowPct,
		},
		{
			name:  "bad-config",
			fault: "config pushed with every endpoint pointing at a dead port, then reloaded",
			expect: []string{"EdgeLBConfigReloadFailed", "EdgeLBAvailabilityBudgetBurn", "EdgeLBClusterDegraded",
				"EdgeLBEndpointDown"},
			inject: func(e *Env) error {
				// "Deploy": keep the last good config, write the new one, reload.
				if err := copyFile(e.cfgPath, e.cfgPath+".last-good"); err != nil {
					return err
				}
				if err := e.writeConfig([]string{"127.0.0.1:9011", "127.0.0.1:9012", "127.0.0.1:9013"}); err != nil {
					return err
				}
				out, err := e.run(`edge-lb ctl reload`)
				e.note("reload of the broken config: %s (exit error: %v)", strings.TrimSpace(firstLines(out, 3)), err)
				return nil
			},
			isolated: func(e *Env) (bool, string) {
				st, err := e.status()
				if err != nil || len(st.Clusters) == 0 {
					return false, ""
				}
				for _, ep := range st.Clusters[0].Endpoints {
					if ep.Addr == "127.0.0.1:9011" {
						return false, ""
					}
				}
				if e.metric("edgelb_config_last_reload_successful") == 0 {
					return true, "reload rejected by the health gate; previous config kept"
				}
				return true, "previous config restored"
			},
			runbook: `cp "$EDGE_CONFIG.last-good" "$EDGE_CONFIG" && edge-lb ctl reload`,
			clear: func(e *Env) error {
				if err := copyFile(e.cfgPath+".last-good", e.cfgPath); err != nil {
					return err
				}
				_, err := e.run(`edge-lb ctl reload`)
				return err
			},
			maxErrPct: pageErrPct, maxSlowPct: pageSlowPct,
		},
		{
			name:  "fd-exhaustion",
			fault: "one client IP (127.0.0.2) opens 1,500 idle TLS connections; LB RLIMIT_NOFILE 1024",
			expect: []string{"EdgeLBConnectionsRejected", "EdgeLBFileDescriptorsExhausted",
				"EdgeLBAvailabilityBudgetBurn"},
			inject: func(e *Env) error {
				e.attacker = startAttacker("127.0.0.2", lbTLS, 1500)
				return nil
			},
			probeNewConns: true,
			isolated: func(e *Env) (bool, string) {
				if e.metric(`edgelb_downstream_connections_rejected_total{listener="web-tls",reason="max_conns_per_ip"}`) > 0 {
					return true, "max_conns_per_ip closing the client's extra connections at accept"
				}
				return false, ""
			},
			clear: func(e *Env) error {
				if e.attacker != nil {
					n := e.attacker.stop()
					e.note("attacker: %d connection attempts; at most %d of its connections open at once from its side (accepted, or still in the kernel accept queue)", n.attempts, n.peak)
				}
				return nil
			},
			maxErrPct: pageErrPct, maxSlowPct: pageSlowPct,
		},
		{
			name:   "cert-expiry",
			fault:  "certificate replaced with one that expires in 24 h, then reloaded",
			expect: []string{"EdgeLBCertExpiringSoon"},
			inject: func(e *Env) error {
				if out, err := e.run(`scripts/gen-certs.sh "$CERTS" 1 && edge-lb ctl reload`); err != nil {
					return fmt.Errorf("%v: %s", err, out)
				}
				return nil
			},
			isolated: func(e *Env) (bool, string) {
				st, err := e.status()
				if err != nil {
					return false, ""
				}
				for _, l := range st.Listeners {
					for _, c := range l.Certs {
						if c.DaysLeft < 30 {
							return false, ""
						}
					}
				}
				return true, "certificate renewed"
			},
			runbook:   `scripts/gen-certs.sh "$CERTS" 90 && edge-lb ctl reload && edge-lb ctl status`,
			clear:     func(e *Env) error { return nil },
			maxErrPct: pageErrPct, maxSlowPct: pageSlowPct,
		},
	}
}

// undrain is the runbook's recovery step, run when the fault is cleared.
func (e *Env) undrain(addr string) error {
	out, err := e.run(`edge-lb ctl undrain app ` + addr)
	if err != nil {
		return fmt.Errorf("undrain %s: %v: %s", addr, err, out)
	}
	return nil
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, " ")
}

// netem adds (or removes) packet loss and delay for traffic to and from
// addr's port on the loopback interface. The harness runs in its own user
// and network namespace, so this needs no root.
func netem(on bool, addr string) error {
	tc := "/usr/sbin/tc"
	if _, err := os.Stat(tc); err != nil {
		tc = "tc"
	}
	if !on {
		return exec.Command(tc, "qdisc", "del", "dev", "lo", "root").Run()
	}
	_, port, _ := net.SplitHostPort(addr)
	cmds := [][]string{
		{"qdisc", "add", "dev", "lo", "root", "handle", "1:", "prio", "bands", "4", "priomap",
			"0", "0", "0", "0", "0", "0", "0", "0", "0", "0", "0", "0", "0", "0", "0", "0"},
		{"qdisc", "add", "dev", "lo", "parent", "1:4", "handle", "40:", "netem", "delay", "100ms", "loss", "30%"},
		{"filter", "add", "dev", "lo", "parent", "1:", "protocol", "ip", "prio", "1", "u32", "match", "ip", "dport", port, "0xffff", "flowid", "1:4"},
		{"filter", "add", "dev", "lo", "parent", "1:", "protocol", "ip", "prio", "1", "u32", "match", "ip", "sport", port, "0xffff", "flowid", "1:4"},
	}
	for _, c := range cmds {
		if out, err := exec.Command(tc, c...).CombinedOutput(); err != nil {
			return fmt.Errorf("tc %s: %v: %s", strings.Join(c, " "), err, out)
		}
	}
	return nil
}

// attacker holds n idle connections from source to addr, reopening any the
// server closes: a connection-exhaustion (slowloris-style) client.
type attacker struct {
	stopCh   chan struct{}
	wg       sync.WaitGroup
	mu       sync.Mutex
	open     int
	peak     int
	attempts int
}

type attackStats struct{ attempts, peak int }

func startAttacker(source, addr string, n int) *attacker {
	a := &attacker{stopCh: make(chan struct{})}
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}, Timeout: 2 * time.Second}
	for i := 0; i < n; i++ {
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			for {
				select {
				case <-a.stopCh:
					return
				default:
				}
				a.mu.Lock()
				a.attempts++
				a.mu.Unlock()
				c, err := d.Dial("tcp", addr)
				if err != nil {
					select {
					case <-a.stopCh:
						return
					case <-time.After(200 * time.Millisecond):
					}
					continue
				}
				a.mu.Lock()
				a.open++
				if a.open > a.peak {
					a.peak = a.open
				}
				a.mu.Unlock()
				done := make(chan struct{})
				go func() { c.Read(make([]byte, 1)); close(done) }() // returns when the server closes it
				select {
				case <-a.stopCh:
				case <-done:
				}
				c.Close()
				a.mu.Lock()
				a.open--
				a.mu.Unlock()
				select {
				case <-a.stopCh:
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		}()
	}
	return a
}

func (a *attacker) stop() attackStats {
	select {
	case <-a.stopCh:
	default:
		close(a.stopCh)
	}
	a.wg.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()
	return attackStats{a.attempts, a.peak}
}

// raiseNofile lets the harness (and the attacker) hold many sockets.
func raiseNofile() {
	var r syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r) == nil {
		r.Cur = r.Max
		_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &r)
	}
}
