// Command backend is the game day's test backend: HTTP or TCP echo, with
// faults switchable over an admin port.
package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/wshuv-o/go-load-balancer-oncall/internal/backend"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:9001", "serving address")
	admin := flag.String("admin", "", "fault-control address (empty = none)")
	id := flag.String("id", "b1", "backend id, returned in responses")
	mode := flag.String("mode", "http", "http or tcp (echo)")
	pp := flag.Bool("proxy-protocol", false, "require a PROXY v2 header on every connection")
	flag.Parse()

	b := backend.New(*id, *pp)
	var err error
	if *mode == "tcp" {
		err = b.ServeTCP(*listen)
	} else {
		err = b.ServeHTTP(*listen)
	}
	if err != nil {
		log.Fatal(err)
	}
	if *admin != "" {
		srv := &http.Server{Addr: *admin, Handler: b.AdminHandler(), ReadHeaderTimeout: 5 * time.Second}
		go func() { log.Fatal(srv.ListenAndServe()) }()
	}
	log.Printf("backend %s serving %s on %s (admin %s, proxy-protocol %v)", *id, *mode, b.Addr(), *admin, *pp)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	b.Close()
}
