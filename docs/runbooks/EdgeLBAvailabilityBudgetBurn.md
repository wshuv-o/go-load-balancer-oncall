# EdgeLBAvailabilityBudgetBurn

**Severity:** page when 5xx responses burn the 30-day error budget at 14.4x over both 1h and 5m (2% of the monthly budget in an hour). Ticket at 6x over 6h and 30m.
**SLO:** 99.9% of requests through a listener get a non-5xx response.

## What it means

Clients are getting 5xx responses. They are either edge-lb's own (502 upstream error, 503 no healthy upstream, 504 per-try timeout) or a backend's 5xx passed through after retries ran out. This is a symptom alert; find the cause below.

## Symptoms

- Clients see 502/503/504. edge-lb's own errors carry an `X-Edge-LB-Error` header (`no healthy upstream`, `upstream connect_error`, `upstream timeout`).
- Usually alongside one of `EdgeLBEndpointEjected`, `EdgeLBEndpointDown`, `EdgeLBClusterDegraded` or `EdgeLBRetryBudgetExhausted`.

## Queries

Current 5xx ratio per listener over 5m and 1h:

```sh
promtool query instant "$PROM" 'edgelb:sli_errors:ratio_rate5m'
promtool query instant "$PROM" 'edgelb:sli_errors:ratio_rate1h'
```

Which cluster, and which upstream result, the errors come from:

```sh
promtool query instant "$PROM" 'sum by (cluster) (rate(edgelb_http_requests_total{code_class="5xx"}[5m]))'
promtool query instant "$PROM" 'sum by (cluster, endpoint, result) (rate(edgelb_upstream_requests_total{result!~"2xx|3xx|4xx"}[5m]))'
```

Budget left: the fraction of the 30-day budget still unspent, if the last 30 days look like the last 6 hours.

```sh
promtool query instant "$PROM" '1 - (edgelb:sli_errors:ratio_rate6h / 0.001)'
```

## Diagnosis

1. **Is one endpoint the source?** In the `upstream_requests_total` query, one endpoint with `5xx`, `connect_error`, `timeout` or `reset` means a bad backend. Check whether it's ejected or unhealthy:
   ```sh
   edge-lb ctl status
   ```
   If it's still `available=true`, outlier detection isn't catching it: the errors aren't consecutive, or `max_ejection_percent` has been reached. Drain it (see Mitigation).
2. **Are all endpoints failing?** Then the problem is behind edge-lb (a shared dependency or a bad app deploy) or a config change. Check when the config last changed:
   ```sh
   promtool query instant "$PROM" 'edgelb_config_version'
   promtool query instant "$PROM" 'time() - edgelb_config_last_reload_timestamp_seconds'
   ```
3. **Is the retry budget exhausted?** If so, retries are being refused, and errors that retries used to hide now reach clients:
   ```sh
   edge-lb ctl metrics edgelb_retry_budget
   ```
4. **503 "no healthy upstream"?** Every endpoint is unhealthy or drained. Go to [EdgeLBClusterDegraded](EdgeLBClusterDegraded.md).

## Mitigation

- **One bad endpoint:** drain it. New requests stop going to it, and in-flight ones finish.
  ```sh
  edge-lb ctl drain "$CLUSTER" "$ENDPOINT"
  ```
- **A bad config push:** put back the last good config and reload. See [EdgeLBConfigReloadFailed](EdgeLBConfigReloadFailed.md#rollback).
- **A bad app deploy:** roll the app back. edge-lb can't fix a fleet that returns 500s.

## Verify and recover

The 5m ratio should fall within a few minutes. The page resolves once the 5m window is clean, even while the 1h window is still high; that's what the short window is for. When the endpoint is fixed, put it back:

```sh
edge-lb ctl undrain "$CLUSTER" "$ENDPOINT"
edge-lb ctl status
```

## Escalate

If more than one cluster is burning, or the cause isn't edge-lb or a single backend, declare an incident (sev-2 or higher, see [docs/oncall.md](../oncall.md)) and page the owning service team.
