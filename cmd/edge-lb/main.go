// Command edge-lb is an L4/L7 load balancer.
//
//	edge-lb -config edge-lb.json          serve
//	edge-lb ctl [-admin addr] <command>   talk to a running instance
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/bugs"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/config"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/lb"
	"github.com/wshuv-o/go-load-balancer-oncall/internal/metrics"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "ctl" {
		os.Exit(ctl(os.Args[2:]))
	}
	os.Exit(serve(os.Args[1:]))
}

func serve(args []string) int {
	fs := flag.NewFlagSet("edge-lb", flag.ExitOnError)
	path := fs.String("config", "edge-lb.json", "config file (JSON)")
	check := fs.Bool("check", false, "validate the config and exit")
	level := fs.String("log-level", "info", "debug, info, warn or error")
	nofile := fs.Uint64("rlimit-nofile", 0, "set RLIMIT_NOFILE (0 = leave as is); used by the fd-exhaustion game day")
	inject := fs.String("inject-bug", "", "test only: comma-separated bugs to inject (needs EDGELB_ALLOW_BUGS=1): "+strings.Join(bugs.Names(), ", "))
	fs.Parse(args)

	var lv slog.Level
	_ = lv.UnmarshalText([]byte(*level))
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lv}))

	if *check {
		if _, err := config.Load(*path); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("config ok")
		return 0
	}
	if err := bugs.Enable(*inject); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *inject != "" {
		log.Warn("INJECTED BUGS ACTIVE", "bugs", *inject)
	}
	if *nofile > 0 {
		if err := metrics.SetMaxFDs(*nofile); err != nil {
			log.Error("setting RLIMIT_NOFILE", "err", err)
			return 1
		}
	}

	s := lb.New(*path, log)
	if err := s.Start(); err != nil {
		log.Error("start", "err", err)
		return 1
	}
	log.Info("edge-lb started", "admin", s.AdminAddr(), "pid", os.Getpid())

	sig := make(chan os.Signal, 4)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, sighup)
	for v := range sig {
		if v == sighup {
			_, _ = s.Reload()
			continue
		}
		log.Info("shutting down: draining listeners", "signal", v.String())
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := s.Shutdown(ctx)
		cancel()
		if err != nil {
			log.Error("shutdown", "err", err)
			return 1
		}
		return 0
	}
	return 0
}

const ctlUsage = `usage: edge-lb ctl [-admin host:port] <command>

commands:
  status                      clusters, endpoints and certificates
  reload                      re-read the config file (rejected configs are reported)
  drain   <cluster> <addr>    stop sending new requests to an endpoint
  undrain <cluster> <addr>    put a drained endpoint back
  metrics [prefix]            raw metrics, optionally filtered by name prefix
`

func ctl(args []string) int {
	fs := flag.NewFlagSet("ctl", flag.ExitOnError)
	def := os.Getenv("EDGE_ADMIN")
	if def == "" {
		def = "127.0.0.1:9901"
	}
	admin := fs.String("admin", def, "admin address (default $EDGE_ADMIN or 127.0.0.1:9901)")
	fs.Usage = func() { fmt.Fprint(os.Stderr, ctlUsage) }
	fs.Parse(args)
	a := fs.Args()
	if len(a) == 0 {
		fs.Usage()
		return 2
	}
	base := "http://" + *admin
	client := &http.Client{Timeout: 30 * time.Second}
	do := func(method, path string) (int, []byte, error) {
		req, _ := http.NewRequest(method, base+path, nil)
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, b, err
	}
	switch a[0] {
	case "status":
		code, b, err := do("GET", "/admin/status")
		if err != nil || code != 200 {
			fmt.Fprintf(os.Stderr, "status: %v %s\n", err, b)
			return 1
		}
		var st lb.Status
		if err := json.Unmarshal(b, &st); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		printStatus(st)
	case "reload":
		code, b, err := do("POST", "/admin/reload")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		os.Stdout.Write(b)
		if code != 200 {
			return 1
		}
	case "drain", "undrain":
		if len(a) != 3 {
			fs.Usage()
			return 2
		}
		code, b, err := do("POST", "/admin/"+a[0]+"?cluster="+url.QueryEscape(a[1])+"&endpoint="+url.QueryEscape(a[2]))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		os.Stdout.Write(b)
		if code != 200 {
			return 1
		}
	case "metrics":
		code, b, err := do("GET", "/metrics")
		if err != nil || code != 200 {
			fmt.Fprintf(os.Stderr, "metrics: %v\n", err)
			return 1
		}
		prefix := ""
		if len(a) > 1 {
			prefix = a[1]
		}
		for _, line := range strings.Split(string(b), "\n") {
			if line != "" && !strings.HasPrefix(line, "#") && strings.HasPrefix(line, prefix) {
				fmt.Println(line)
			}
		}
	default:
		fs.Usage()
		return 2
	}
	return 0
}

func printStatus(st lb.Status) {
	fmt.Printf("config version %d (%s)\n\n", st.Version, st.ConfigPath)
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "LISTENER\tADDRESS\tPROTO\tCONNS\tCERT\tDAYS LEFT")
	for _, l := range st.Listeners {
		if len(l.Certs) == 0 {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%.0f\t-\t-\n", l.Name, l.Address, l.Protocol, l.Connections)
		}
		for _, c := range l.Certs {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%.0f\t%s\t%.2f\n", l.Name, l.Address, l.Protocol, l.Connections, c.ServerName, c.DaysLeft)
		}
	}
	tw.Flush()
	fmt.Println()
	tw = tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "CLUSTER\tENDPOINT\tAVAILABLE\tHEALTHY\tEJECTED\tDRAINED\tACTIVE\tEJECTIONS")
	for _, c := range st.Clusters {
		for _, e := range c.Endpoints {
			ej := fmt.Sprint(e.Ejected)
			if e.Ejected {
				ej = "until " + e.EjectedUntil.Local().Format("15:04:05")
			}
			fmt.Fprintf(tw, "%s\t%s\t%v\t%v\t%s\t%v\t%d\t%d\n", c.Name, e.Addr, e.Available, e.Healthy, ej, e.Drained, e.Active, e.EjectCount)
		}
		fmt.Fprintf(tw, "%s\t(%d/%d available, retry budget %.0f)\t\t\t\t\t\t\n", c.Name, c.Available, len(c.Endpoints), c.RetryBudgetLeft)
	}
	tw.Flush()
}
