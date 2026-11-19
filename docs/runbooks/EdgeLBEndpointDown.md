# EdgeLBEndpointDown

**Severity:** ticket. One endpoint has failed active health checks for 30 s.

## What it means

edge-lb has already stopped sending it traffic: an endpoint leaves rotation after `unhealthy_threshold` failed checks (3 s in the game-day config). Clients shouldn't notice unless capacity is short, in which case `EdgeLBClusterDegraded` pages. This ticket exists so that a dead backend doesn't go unnoticed for days.

## Queries

```sh
promtool query instant "$PROM" 'edgelb_endpoint_healthy == 0'
promtool query instant "$PROM" 'sum by (endpoint, result) (increase(edgelb_health_checks_total[5m]))'
```

## Diagnosis

```sh
edge-lb ctl status
curl -sS --max-time 2 "http://$ENDPOINT/healthz" || echo "unreachable from here too"
```

- **Connection refused:** the process is down or not listening.
- **Timeout:** the host is down, there's a network problem, or the process is hung.
- **Non-2xx:** the app is up but reports itself unhealthy, for example because a dependency failed.

## Mitigation

Restart or replace the backend. edge-lb re-admits it after `healthy_threshold` consecutive passing checks, so there's nothing to do on edge-lb. If the endpoint is gone for good, remove it from `endpoints` in the config, then check and reload:

```sh
edge-lb -config "$EDGE_CONFIG" -check
edge-lb ctl reload
```
