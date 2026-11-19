# EdgeLBDown

**Severity:** page. Prometheus has failed to scrape edge-lb's admin endpoint for 1 minute.

## What it means

Either edge-lb is down, and all traffic through it fails, or only its admin listener is unreachable. In the second case traffic may be fine but you can't see it. Find out which first.

## Diagnosis

1. Is the process up, and is the admin endpoint answering?
   ```sh
   curl -fsS --max-time 2 "http://$EDGE_ADMIN/healthz"
   pgrep -ax edge-lb || echo "edge-lb is not running"
   ```
2. Is traffic still flowing? Send a request through the data plane (here, the game day's TLS listener):
   ```sh
   curl -sS --max-time 5 --cacert "$CERTS/ca.pem" --resolve app.edge.test:8443:127.0.0.1 https://app.edge.test:8443/ -o /dev/null -w '%{http_code}\n'
   ```
3. If the process has exited, its last log lines say why. A config error at start-up is logged as `"msg":"start"` with the error. Check the config before restarting:
   ```sh
   edge-lb -config "$EDGE_CONFIG" -check
   ```
4. What Prometheus sees:
   ```sh
   promtool query instant "$PROM" 'up{job="edge-lb"}'
   ```

## Mitigation

- **Process down, config valid:** restart it through your process supervisor (systemd, Kubernetes). A clean start takes under a second, plus one health-check interval for the first checks.
- **Process down, config invalid:** put back the last good config (`$EDGE_CONFIG.last-good`), check it, then restart.
- **Process up, admin unreachable:** traffic is fine and this is a ticket-level problem (a firewall, or the admin bind address). Downgrade the incident.

## Escalate

If edge-lb won't stay up after a restart with a known-good config, page the edge-lb owner. Declare sev-1 if traffic is down.
