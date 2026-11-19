# Runbooks

One runbook per alert in [`deploy/prometheus/rules.yml`](../../deploy/prometheus/rules.yml). Every alert's `runbook_url` points here.

| Alert | Severity | Runbook |
|---|---|---|
| EdgeLBAvailabilityBudgetBurn | page (14.4x over 1h/5m), ticket (6x over 6h/30m) | [EdgeLBAvailabilityBudgetBurn.md](EdgeLBAvailabilityBudgetBurn.md) |
| EdgeLBLatencyBudgetBurn | page (14.4x), ticket (6x) | [EdgeLBLatencyBudgetBurn.md](EdgeLBLatencyBudgetBurn.md) |
| EdgeLBDown | page | [EdgeLBDown.md](EdgeLBDown.md) |
| EdgeLBClusterDegraded | page | [EdgeLBClusterDegraded.md](EdgeLBClusterDegraded.md) |
| EdgeLBFileDescriptorsExhausted | page | [EdgeLBFileDescriptorsExhausted.md](EdgeLBFileDescriptorsExhausted.md) |
| EdgeLBCertExpiringSoon | ticket (< 14 days), page (< 3 days) | [EdgeLBCertExpiringSoon.md](EdgeLBCertExpiringSoon.md) |
| EdgeLBEndpointDown | ticket | [EdgeLBEndpointDown.md](EdgeLBEndpointDown.md) |
| EdgeLBEndpointEjected | ticket | [EdgeLBEndpointEjected.md](EdgeLBEndpointEjected.md) |
| EdgeLBEndpointFlapping | ticket | [EdgeLBEndpointFlapping.md](EdgeLBEndpointFlapping.md) |
| EdgeLBUpstreamLatencyHigh | ticket | [EdgeLBUpstreamLatencyHigh.md](EdgeLBUpstreamLatencyHigh.md) |
| EdgeLBRetryBudgetExhausted | ticket | [EdgeLBRetryBudgetExhausted.md](EdgeLBRetryBudgetExhausted.md) |
| EdgeLBConfigReloadFailed | ticket | [EdgeLBConfigReloadFailed.md](EdgeLBConfigReloadFailed.md) |
| EdgeLBConnectionsRejected | ticket | [EdgeLBConnectionsRejected.md](EdgeLBConnectionsRejected.md) |

## Conventions

Commands use these variables. Fill them in from the alert's labels and your deployment:

| Variable | Meaning | Game-day value |
|---|---|---|
| `EDGE_ADMIN` | edge-lb admin address (`edge-lb ctl` reads it) | `127.0.0.1:9901` |
| `EDGE_CONFIG` | path of the running config file | the game day's `edge-lb.json` |
| `PROM` | Prometheus base URL | `http://127.0.0.1:9090` |
| `AM` | Alertmanager base URL | `http://127.0.0.1:9093` |
| `CERTS` | directory with `leaf.pem`, `leaf-key.pem`, `ca.pem` | the game day's `certs/` |
| `CLUSTER`, `ENDPOINT`, `LISTENER` | from the alert's labels | `app`, `127.0.0.1:9002`, `web-tls` |

`edge-lb`, `promtool` and `amtool` must be on `PATH`.

## These commands are tested

`make runbook-check` starts the full game-day stack (edge-lb, three backends, Prometheus, Alertmanager, 200 req/s of traffic). It then runs every `sh` block in this directory, in file order, with `bash -euo pipefail`, and fails if any block exits non-zero. The last run's output is in [gameday/results/runbook-check.md](../../gameday/results/runbook-check.md).

The game day also ran the mitigation commands for the backend-slow, network-loss and cert-expiry faults (and for bad-config in the injected-bug run), at the moment the alert arrived.

Blocks fenced as `text` are examples of output, not commands.

A first look at any edge-lb alert:

```sh
edge-lb ctl status
```
