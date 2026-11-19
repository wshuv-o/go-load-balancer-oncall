# EdgeLBRetryBudgetExhausted

**Severity:** ticket. In the last 5 minutes, edge-lb refused retries because the cluster's retry budget was used up.

## What it means

Retries are capped at `budget_percent` of recent requests (20% over a 10 s window), plus `min_retries_per_second`. The cap stops retries from multiplying the load on a cluster that is already struggling (a retry storm). Once the cap is hit, failures that retries would have hidden reach clients. The alert means the budget is doing its job; the question is why so many requests needed a retry.

## Queries

```sh
promtool query instant "$PROM" 'sum by (cluster) (rate(edgelb_retry_budget_exhausted_total[5m]))'
promtool query instant "$PROM" 'sum by (cluster, reason) (rate(edgelb_retries_total[5m]))'
promtool query instant "$PROM" 'sum by (cluster) (rate(edgelb_retries_total[5m])) / sum by (cluster) (rate(edgelb_http_requests_total[5m]))'
edge-lb ctl metrics edgelb_retry_budget_remaining
```

## Diagnosis

- `reason="connect_error"`: endpoints are refusing connections. Look for `EdgeLBEndpointDown` and ejections.
- `reason="5xx"`: backends are failing requests. If it's one endpoint, it's a bad backend; if it's all of them, it's the app.
- `reason="timeout"` or `"reset"`: backends are slow or crashing.

## Mitigation

Fix or drain the endpoint that's generating the retries (see [EdgeLBEndpointEjected](EdgeLBEndpointEjected.md)). **Don't raise `budget_percent` during an incident.** A bigger budget sends more traffic at backends that are already failing.

```sh
edge-lb ctl status
```
