package lb

import (
	"encoding/json"
	"net/http"
	"sort"
	"time"
)

// Status is what GET /admin/status returns.
type Status struct {
	Version    int64            `json:"version"`
	ConfigPath string           `json:"config_path"`
	Listeners  []ListenerStatus `json:"listeners"`
	Clusters   []ClusterStatus  `json:"clusters"`
}

// ListenerStatus describes one live listener.
type ListenerStatus struct {
	Name        string       `json:"name"`
	Address     string       `json:"address"`
	Protocol    string       `json:"protocol"`
	Connections float64      `json:"connections"`
	Certs       []CertStatus `json:"certs,omitempty"`
}

// CertStatus is one loaded certificate.
type CertStatus struct {
	ServerName string    `json:"server_name"`
	NotAfter   time.Time `json:"not_after"`
	DaysLeft   float64   `json:"days_left"`
}

// ClusterStatus describes one cluster.
type ClusterStatus struct {
	Name            string  `json:"name"`
	Policy          string  `json:"lb_policy"`
	Available       int     `json:"available"`
	Endpoints       []State `json:"endpoints"`
	RetryBudgetLeft float64 `json:"retry_budget_remaining"`
}

// Status snapshots the running state.
func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Version: s.version, ConfigPath: s.path}
	for name, ll := range s.live {
		ls := ListenerStatus{Name: name, Address: ll.sock.ln.Addr().String(), Protocol: ll.proto,
			Connections: s.m.downConns.With(name).Value()}
		if cs := ll.rt.Load().certs; cs != nil {
			for sn, exp := range cs.expiry {
				ls.Certs = append(ls.Certs, CertStatus{ServerName: sn, NotAfter: exp.UTC(),
					DaysLeft: float64(int(time.Until(exp).Hours()/24*100)) / 100})
			}
		}
		st.Listeners = append(st.Listeners, ls)
	}
	sort.Slice(st.Listeners, func(i, j int) bool { return st.Listeners[i].Name < st.Listeners[j].Name })
	for _, cc := range s.cur.cfg.Clusters {
		cl := s.cur.clusters[cc.Name]
		cs := ClusterStatus{Name: cc.Name, Policy: cc.LBPolicy, RetryBudgetLeft: cl.budget.Remaining()}
		for _, ep := range cl.endpoints {
			e := ep.state()
			if e.Available {
				cs.Available++
			}
			cs.Endpoints = append(cs.Endpoints, e)
		}
		st.Clusters = append(st.Clusters, cs)
	}
	return st
}

// refreshGauges sets the per-endpoint gauges just before a scrape.
func (s *Server) refreshGauges() {
	rt := s.rtp.Load()
	b2f := func(b bool) float64 {
		if b {
			return 1
		}
		return 0
	}
	for name, cl := range rt.clusters {
		s.m.retryBudgetRemaining.With(name).Set(cl.budget.Remaining())
		for _, ep := range cl.endpoints {
			s.m.endpointHealthy.With(name, ep.Addr).Set(b2f(ep.healthy.Load()))
			s.m.endpointEjected.With(name, ep.Addr).Set(b2f(ep.ejected.Load()))
			s.m.endpointDrained.With(name, ep.Addr).Set(b2f(ep.drained.Load()))
			s.m.endpointInflight.With(name, ep.Addr).Set(float64(ep.inflight.Load()))
		}
	}
}

func (s *Server) findEndpoint(cluster, addr string) *Endpoint {
	rt := s.rtp.Load()
	if cl := rt.clusters[cluster]; cl != nil {
		for _, ep := range cl.endpoints {
			if ep.Addr == addr {
				return ep
			}
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func (s *Server) adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		s.refreshGauges()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		s.m.reg.Write(w)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /admin/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.Status())
	})
	mux.HandleFunc("GET /admin/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.rtp.Load().cfg)
	})
	mux.HandleFunc("POST /admin/reload", func(w http.ResponseWriter, r *http.Request) {
		v, err := s.Reload()
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"applied": false, "version": v, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"applied": true, "version": v})
	})
	drain := func(on bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			cl, addr := r.URL.Query().Get("cluster"), r.URL.Query().Get("endpoint")
			ep := s.findEndpoint(cl, addr)
			if ep == nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "no endpoint " + addr + " in cluster " + cl})
				return
			}
			ep.drained.Store(on)
			s.log.Warn("endpoint drain changed by operator", "cluster", cl, "endpoint", addr, "drained", on)
			writeJSON(w, http.StatusOK, ep.state())
		}
	}
	mux.HandleFunc("POST /admin/drain", drain(true))
	mux.HandleFunc("POST /admin/undrain", drain(false))
	return mux
}
