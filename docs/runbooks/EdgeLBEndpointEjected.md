# EdgeLBEndpointEjected

**Severity:** ticket. In the last 10 minutes, passive outlier detection ejected an endpoint. That happens after `consecutive_5xx` 5xx responses, timeouts or resets in a row, or `consecutive_connect_errors` connect failures in a row.

## What it means

The endpoint passes health checks but fails real requests. An ejection lasts `base_ejection` × the number of recent ejections (30 s, 60 s, 90 s, and so on, capped at `max_ejection`). After that, the endpoint is re-admitted and tried again. An endpoint that keeps getting ejected is degraded, not dead.

At most `max_ejection_percent` of a cluster can be ejected at once (50% in the game day). Beyond that, failing endpoints stay in and clients see their errors, unless retries hide them.

## Queries

```sh
promtool query instant "$PROM" 'sum by (cluster, endpoint, reason) (increase(edgelb_outlier_ejections_total[30m]))'
promtool query instant "$PROM" 'sum by (endpoint, result) (rate(edgelb_upstream_requests_total[5m]))'
```

## Diagnosis

1. What is it returning? Look at the endpoint's result breakdown in the query above:
   - `5xx`: the app is failing.
   - `connect_error`: the network, or a full accept queue.
   - `timeout`: it's slower than `per_try_timeout`.
2. How often has it been ejected? A rising `eject_count` means it fails again as soon as it's re-admitted:
   ```sh
   edge-lb ctl status
   ```
3. Are clients affected? With retries on, mostly not. Check the error-budget burn:
   ```sh
   promtool query instant "$PROM" 'edgelb:sli_errors:ratio_rate5m'
   ```

## Mitigation

If it keeps getting ejected, drain it until the owning team fixes it. That saves the failed requests each re-admission costs:

```sh
edge-lb ctl drain "$CLUSTER" "$ENDPOINT"
```

## Recover

```sh
edge-lb ctl undrain "$CLUSTER" "$ENDPOINT"
```
