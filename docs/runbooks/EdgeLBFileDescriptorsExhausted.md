# EdgeLBFileDescriptorsExhausted

**Severity:** page. Either open file descriptors have been above 80% of `RLIMIT_NOFILE` for 30 s, or `accept()` has failed with EMFILE.

## What it means

Every client connection, upstream connection and listening socket uses a file descriptor. At the limit, edge-lb can't accept new clients or open new upstream connections. (On EMFILE it counts the error, backs off and retries; it doesn't crash.) The usual causes are a client or an attack holding many idle connections, a connection leak, or a limit set too low for the traffic.

## Queries

```sh
promtool query instant "$PROM" 'process_open_fds{job="edge-lb"} / process_max_fds{job="edge-lb"}'
promtool query instant "$PROM" 'sum by (listener, reason) (increase(edgelb_accept_errors_total[5m]))'
promtool query instant "$PROM" 'edgelb_downstream_connections'
```

## Diagnosis

1. The process's real limit and current count:
   ```sh
   pid=$(pgrep -x edge-lb | head -1)
   grep 'open files' "/proc/$pid/limits"
   ls "/proc/$pid/fd" | wc -l
   ```
2. Who holds the connections? Count established connections per client IP on the listener port (8443 in the game day):
   ```sh
   ss -Htn state established '( sport = :8443 )' | awk '{print $4}' | sed 's/:[0-9]*$//' | sort | uniq -c | sort -rn | head
   ```
   One IP with hundreds of connections means an abusive or broken client. Many IPs, evenly spread, means real traffic has outgrown the limit.
3. Is the per-IP cap on, and is it working?
   ```sh
   edge-lb ctl metrics edgelb_downstream_connections_rejected_total
   ```

## Mitigation

- **One client IP:** lower `max_conns_per_ip` on the listener. Edit the config, check it and reload. Reloading needs no restart and drops no connections.
  ```sh
  sed -i.bak 's/"max_conns_per_ip": 200/"max_conns_per_ip": 150/' "$EDGE_CONFIG"
  edge-lb -config "$EDGE_CONFIG" -check
  edge-lb ctl reload
  ```
  If it keeps coming back, block the IP at the network edge.
- **Real traffic outgrew the limit:** raise `LimitNOFILE` (systemd) or the container's ulimit, and restart edge-lb in a quiet period. Keep `max_conns` well below the fd limit, because each proxied request also needs an upstream connection.

## Recover

Once the client is blocked, put the per-IP cap back:

```sh
mv "$EDGE_CONFIG.bak" "$EDGE_CONFIG"
edge-lb -config "$EDGE_CONFIG" -check
edge-lb ctl reload
```

## Escalate

If it's an attack, page security and declare sev-2.
