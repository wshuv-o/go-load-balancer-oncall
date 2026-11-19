# EdgeLBEndpointFlapping

**Severity:** ticket. An endpoint's active health check result changed at least 3 times in 10 minutes (for example down, up, down).

## What it means

The endpoint is neither dead nor healthy. It fails health checks often enough to be taken out, then passes `healthy_threshold` checks in a row and comes back to take real traffic, then fails again. This usually means a lossy network path, an overloaded host, or a backend that crashes and restarts. Each time it comes back, some requests go to it and pay for retries or timeouts.

This alert exists because of the network-loss game day. With 30% packet loss on one backend's link, that backend went in and out of rotation every 20-25 s. `EdgeLBEndpointDown` needs 30 s of continuous failure, so it didn't fire until the 72nd second. See [the postmortem](../postmortems/2026-11-19-network-loss-timeouts-and-flapping.md).

## Queries

```sh
promtool query instant "$PROM" 'changes(edgelb_endpoint_healthy[10m])'
promtool query instant "$PROM" 'sum by (endpoint, result) (increase(edgelb_health_checks_total[10m]))'
```

## Diagnosis

Look for retransmits to the endpoint (a lossy path), and time a request to it directly:

```sh
ss -ti dst "$ENDPOINT" | grep -o 'retrans:[0-9/]*' | sort | uniq -c || true
curl -sS -o /dev/null -w 'connect %{time_connect}s, first byte %{time_starttransfer}s\n' --max-time 5 "http://$ENDPOINT/"
```

## Mitigation

Drain it. A flapping endpoint should stay out until someone has fixed it, not rejoin every 20 s:

```sh
edge-lb ctl drain "$CLUSTER" "$ENDPOINT"
```

## Recover

Once the path or host is fixed, and `changes()` has gone quiet:

```sh
edge-lb ctl undrain "$CLUSTER" "$ENDPOINT"
```
