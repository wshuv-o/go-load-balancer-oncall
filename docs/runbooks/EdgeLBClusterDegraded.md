# EdgeLBClusterDegraded

**Severity:** page. For 1 minute, fewer than half of a cluster's endpoints have been able to take traffic (healthy, not ejected, not drained).

## What it means

The remaining endpoints are each carrying at least twice their normal share. One more failure and edge-lb starts returning 503 "no healthy upstream". If every endpoint is out, edge-lb ignores outlier ejection for the healthy ones ("panic mode") rather than fail every request. Failed health checks and draining still take an endpoint out.

## Queries

```sh
promtool query instant "$PROM" 'edgelb:endpoints_available:ratio'
promtool query instant "$PROM" 'edgelb_endpoint_healthy == 0 or edgelb_endpoint_ejected == 1 or edgelb_endpoint_drained == 1'
```

## Diagnosis

```sh
edge-lb ctl status
```

For each endpoint that's out, the status says why:
- `healthy=false`: active health checks are failing. Check the backend directly. For an HTTP check, that's `GET /healthz` on the endpoint:
  ```sh
  curl -sS --max-time 2 "http://$ENDPOINT/healthz" || echo "health check fails from here too"
  ```
- `ejected=until ...`: outlier detection removed it for 5xx or connect errors. See [EdgeLBEndpointEjected](EdgeLBEndpointEjected.md).
- `drained=true`: someone drained it. Check the incident channel before you undrain it.

## Mitigation

- Undrain anything that was drained by mistake:
  ```sh
  edge-lb ctl undrain "$CLUSTER" "$ENDPOINT"
  ```
- Restart or replace the failed backends. edge-lb puts them back after `healthy_threshold` passing checks (2 s in the game-day config).
- If backends are failing from overload (the survivors can't take the extra share), add capacity before doing anything else.

## Escalate

Page the owning service team immediately. This is sev-2, or sev-1 if 503s are reaching clients.
