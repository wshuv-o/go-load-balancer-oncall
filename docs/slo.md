# SLOs

Both SLOs are measured per listener, by edge-lb itself, over a rolling 30 days.

| SLO | SLI | Target | Error budget |
|---|---|---|---|
| Availability | requests with a non-5xx response ÷ all requests (`edgelb_http_requests_total`) | 99.9% | 0.1% of requests, about 43 minutes of full outage a month |
| Latency | requests completed within 250 ms ÷ all requests (`edgelb_http_request_duration_seconds_bucket{le="0.25"}`) | 99% | 1% of requests |

What counts:
- **5xx from either side counts.** The SLI is what the client got: edge-lb's own 502/503/504, and a backend's 5xx that survived retries. A backend 5xx that a retry turned into a 200 doesn't count, which is the point of retrying.
- **499 (the client gave up) is not counted as an error.** It's a 4xx, so it doesn't spend budget.
- **Latency is from the first request byte in to the last response byte out**, retries included.

## Alerts

The multi-window, multi-burn-rate alerts from the Google SRE Workbook, chapter 5:

| Burn rate | Long window | Short window | Budget spent before it fires | Severity |
|---|---|---|---|---|
| 14.4x | 1h | 5m | 2% | page |
| 6x | 6h | 30m | 5% | ticket |

The long window keeps a short blip from paging. The short window lets the alert resolve within about 5 minutes of the burn stopping, instead of an hour. [`rules_test.yml`](../deploy/prometheus/rules_test.yml) tests both behaviours with promtool: a 2-minute burst that pages and resolves, and a 0.05% error rate that never alerts.

The recording rules and the burn-rate alerts are in the same rule group on purpose. When they were in separate groups, the alert sometimes read the previous evaluation's ratio, and `promtool test rules` failed on some runs and passed on others. See [postmortems/2026-11-19-rule-group-race.md](postmortems/2026-11-19-rule-group-race.md).

## Limits of these SLOs

- They measure edge-lb's view. A client that can't reach edge-lb at all (DNS, the network in front of it) is invisible to them. A black-box prober from outside would catch that; this repo doesn't have one.
- The game day runs Prometheus at a 5 s scrape and evaluation interval to keep runs short. At 15-30 s, every detection time grows by up to that much.
- The 30-day window has never actually been observed. Every game day starts from an empty Prometheus, so the 1h and 6h windows hold only the few minutes of data since the run started. Prometheus's `rate()` uses whatever samples the window holds, so a burn shows up in the 1h ratio sooner than it would on a long-lived Prometheus with an hour of clean history. Detection times for the burn-rate alerts are therefore optimistic. The cause alerts (endpoint down or ejected, reload failed, cert, connections) don't depend on long windows.
