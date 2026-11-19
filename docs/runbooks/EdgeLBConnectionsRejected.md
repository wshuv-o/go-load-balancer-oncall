# EdgeLBConnectionsRejected

**Severity:** ticket. In 5 minutes, a listener closed more than 10 client connections at accept time. It does that when it hits `max_conns` (the listener total) or `max_conns_per_ip`.

## What it means

- `reason="max_conns_per_ip"`: one client IP hit its cap. This is usually a misbehaving client (a connection leak, or no keep-alive reuse) or a connection-exhaustion attack. The cap is protecting everyone else, which is why this is a ticket and not a page. A NAT gateway or a big customer's egress IP can also hit the cap legitimately.
- `reason="max_conns"`: the listener is full, and real clients are being turned away. Check [EdgeLBFileDescriptorsExhausted](EdgeLBFileDescriptorsExhausted.md) and capacity.

## Queries

```sh
promtool query instant "$PROM" 'sum by (listener, reason) (rate(edgelb_downstream_connections_rejected_total[5m]))'
promtool query instant "$PROM" 'edgelb_downstream_connections'
```

## Diagnosis

Which IP is it? Count established connections per source on the listener port (8443 in the game day):

```sh
ss -Htn state established '( sport = :8443 )' | awk '{print $4}' | sed 's/:[0-9]*$//' | sort | uniq -c | sort -rn | head
```

## Mitigation

- **An abusive IP:** block it at the network edge. The per-IP cap keeps it contained until then.
- **A legitimate shared IP (NAT) hitting the cap:** raise `max_conns_per_ip` for that listener, then check the config and reload:
  ```sh
  edge-lb -config "$EDGE_CONFIG" -check
  edge-lb ctl reload
  ```
- **`max_conns`:** add capacity (more edge-lb instances) rather than raising the cap past the fd limit.
