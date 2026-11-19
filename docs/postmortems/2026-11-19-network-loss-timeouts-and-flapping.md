# Postmortem: network-loss game day: client timeouts, a flapping backend, and a harness that overstated mitigation

**Date:** 2026-11-19, game day · **Severity if in production:** sev-3. A handful of client timeouts; slow detection of a degraded backend. · **Status:** fixed (config, a new alert, a harness change) · **Blameless.**

## Summary

The network-loss scenario uses `tc netem` to add 30% packet loss and 100 ms delay each way to one backend's (b3's) traffic, under 200 req/s. The scenario "passed", but reading its logs turned up three problems:

1. **Two client requests timed out at exactly 2.0 s.** The game-day config had `per_try_timeout: 2s`, the same as the client's deadline. An attempt stuck on the lossy link held the request until the client gave up, so the LB's retry to a healthy backend (retries are on for `reset`, which includes per-try timeouts) could never arrive in time.
2. **b3 flapped.** With 30% loss, enough health checks still pass that b3 cleared `healthy_threshold: 2` and rejoined about 20 s after each removal. Every return reset `EdgeLBEndpointDown`'s `for: 30s`, so that alert took 72 s to fire on the second run.
3. **The game-day harness reported mitigation too early.** It recorded the first moment b3 left rotation (5.6 s) as time to mitigate, though b3 came back three times while the fault was still active.

## Impact

Game day only. Run 1: 2 of 12,660 requests failed (0.016%, both client timeouts at 2,000 ms). In production the same config would produce a client timeout per unlucky request whenever a backend's link degrades, and the ticket would arrive more than a minute late.

## Timeline

Run 1 (`per_try_timeout: 2s`, fault injected at 20:33:34.4; times are seconds after the fault, from edge-lb's log):

| t | event |
|---|---|
| +5.5 s | b3 marked unhealthy (3 failed checks); harness logs "isolated after 5.6 s" |
| +20.4 s | b3 healthy again (2 passing checks): back in rotation |
| +31.9 s | b3 ejected for 3 consecutive connect errors |
| +32.6 s | b3 unhealthy |
| +43.6 s | first alert: `EdgeLBEndpointEjected` (ticket) |
| +62.5 / +63.9 / +65.6 / +69.1 s | healthy, re-admitted, unhealthy, healthy |

The loadgen's per-second records show the two failures: `"err_timeout":1 ... "max_ms":2001.118` and `"err_timeout":1 ... "max_ms":2000.763`.

Run 2 (after the fixes below; fault injected at 20:37:04.5):

| t | event |
|---|---|
| +5.2 s | out of rotation (unhealthy) |
| +27.0 s | back in |
| +30.1 s | out |
| +50.0 s | back in |
| +54.1 s | out |
| +71.9 s | `EdgeLBEndpointDown` (ticket) arrives; at that moment b3 is out |
| +74.0 s | b3 back in. The on-call runs the runbook, `edge-lb ctl drain app 127.0.0.1:9003`, and b3 stays out |

Run 2: 0 client errors in 18,309 requests; worst one-second p99 205 ms.

The final game day ran with `EdgeLBEndpointFlapping` in place (see the README table). b3 left rotation, came back once, and was out for good at 35.3 s. `EdgeLBEndpointFlapping` arrived at 47.5 s. Clients saw 0 errors in 13,228 requests. Detection still varies from run to run (40-72 s across these runs), because it depends on when the health checks happen to fail and pass.

## Root causes

1. **Timeout budget:** a per-try timeout must leave room for at least one retry inside the client's deadline. 2 s per try against a 2 s client deadline leaves none.
2. **Health checks can't see partial failure.** A pass/fail check every second, with a threshold of 2, re-admits a backend that fails a third of its packets. Outlier ejection did catch b3 (connect errors), but a later health-check pass and the end of the ejection let it back in.
3. **No alert for "unstable".** Every alert asked "is it down?" (`for: 30s` continuous) or "was it ejected?". None asked "does it keep changing state?"
4. **The harness measured the first transition, not the last.**

## Fixes

- Game-day config `per_try_timeout: 1s`. One retry now fits inside the client's 2 s. Run 2 had 0 timeouts.
- New alert `EdgeLBEndpointFlapping`: `changes(edgelb_endpoint_healthy[10m]) >= 3`, ticket, with a [runbook](../runbooks/EdgeLBEndpointFlapping.md) that says to drain. It has a promtool test (flapping fires; one clean outage doesn't). The network-loss scenario counts it as detection.
- The harness now watches isolation for the whole fault window. Time to mitigate is when the faulty part *last* left the traffic path, and flaps are counted in the results. The on-call runs the runbook if the fault comes back into rotation, which is what the EdgeLBEndpointEjected runbook says to do for a repeat offender.

## What went well

- The client never saw a 5xx: retries plus ejection covered every request that didn't hit the timeout trap.
- The loadgen measures latency from the scheduled send time and records the max per second, so the two 2,000 ms failures were unambiguous.

## Action items

- [x] `per_try_timeout` below the client deadline in the game-day config.
- [x] `EdgeLBEndpointFlapping` + runbook + promtool test.
- [x] Harness: last-transition time to mitigate, flap count, runbook on re-entry.
- [ ] Not done: slow-start or a longer `healthy_threshold` after an ejection (Envoy-style "healthy after ejection" damping). Today a flapping endpoint is contained by an alert and a human, not by the LB.
