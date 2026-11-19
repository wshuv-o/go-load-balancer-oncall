# EdgeLBLatencyBudgetBurn

**Severity:** page at 14.4x burn over 1h and 5m; ticket at 6x over 6h and 30m.
**SLO:** 99% of requests through a listener complete within 250 ms. edge-lb measures from the first byte in to the last byte out.

## What it means

More than 14.4% of requests (page) or 6% (ticket) are taking over 250 ms. This is a symptom alert.

## Symptoms

Slow responses, and timeouts in clients with short deadlines. `EdgeLBUpstreamLatencyHigh` often fires first, for the slow endpoint.

## Queries

```sh
promtool query instant "$PROM" 'edgelb:sli_slow:ratio_rate5m'
promtool query instant "$PROM" 'histogram_quantile(0.99, sum by (listener, le) (rate(edgelb_http_request_duration_seconds_bucket[5m])))'
```

p99 time to response headers, per endpoint. One endpoint far above the others is the usual cause:

```sh
promtool query instant "$PROM" 'histogram_quantile(0.99, sum by (cluster, endpoint, le) (rate(edgelb_upstream_response_seconds_bucket[5m])))'
```

How traffic is spread right now. least_request sends less to a slow endpoint, so its `active_requests` stays high while its request rate drops:

```sh
promtool query instant "$PROM" 'sum by (endpoint) (rate(edgelb_upstream_requests_total[1m]))'
edge-lb ctl metrics edgelb_endpoint_active_requests
```

## Diagnosis

1. **One slow endpoint:** it shows in the per-endpoint p99. least_request already sends it less, but `round_robin` and `ring_hash` give it a full share. Drain it (see Mitigation).
2. **All endpoints slow:** the cause is the app or something it depends on, not edge-lb. Compare edge-lb's request duration with the upstream response time. If both are high, the backends are slow.
3. **edge-lb itself slow** (request duration high, upstream fast): check CPU and connection count on the edge-lb host, and see [EdgeLBFileDescriptorsExhausted](EdgeLBFileDescriptorsExhausted.md):
   ```sh
   edge-lb ctl metrics process_open_fds
   edge-lb ctl metrics go_goroutines
   ```

## Mitigation

```sh
edge-lb ctl drain "$CLUSTER" "$ENDPOINT"
```

Draining one of N endpoints adds 1/(N-1) more load to each of the others. Check they have headroom before you drain a second one.

## Recover

```sh
edge-lb ctl undrain "$CLUSTER" "$ENDPOINT"
```

## Escalate

If all endpoints are slow, escalate to the owning service team (sev-2 if the page fired).
