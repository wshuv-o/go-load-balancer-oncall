# EdgeLBUpstreamLatencyHigh

**Severity:** ticket. For 1 minute, the p99 time to response headers from one endpoint has been above 400 ms.

## What it means

One backend is slow. With `least_request`, edge-lb already sends it fewer requests because its in-flight count stays high, so client latency may still be within the SLO. If `EdgeLBLatencyBudgetBurn` is also firing, clients can feel it.

## Queries

```sh
promtool query instant "$PROM" 'histogram_quantile(0.99, sum by (cluster, endpoint, le) (rate(edgelb_upstream_response_seconds_bucket[2m])))'
promtool query instant "$PROM" 'sum by (endpoint) (rate(edgelb_upstream_requests_total[1m]))'
```

## Diagnosis

1. Compare it with the other endpoints in the cluster, using the same query. A single outlier is that backend's problem. Possible causes are its host, a noisy neighbour, a GC pause, a slow dependency only it uses, or the network path to it (packet loss shows up as latency, through retransmits).
2. Is the network path lossy? From the edge-lb host:
   ```sh
   ss -ti dst "$ENDPOINT" | grep -o 'retrans:[0-9/]*' | sort | uniq -c || true
   ```
   Retransmits on connections to this endpoint, and not the others, point at the network.
3. Time a request to it directly:
   ```sh
   curl -sS -o /dev/null -w 'connect %{time_connect}s, first byte %{time_starttransfer}s\n' --max-time 5 "http://$ENDPOINT/"
   ```

## Mitigation

Drain the endpoint if its slowness is hurting clients (the latency budget is burning) or it's getting worse:

```sh
edge-lb ctl drain "$CLUSTER" "$ENDPOINT"
```

## Recover

```sh
edge-lb ctl undrain "$CLUSTER" "$ENDPOINT"
```
