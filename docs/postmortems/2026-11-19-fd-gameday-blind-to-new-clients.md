# Postmortem: the connection-exhaustion game day couldn't see the harm it was meant to catch

**Date:** 2026-11-19, game day · **Severity if in production:** n/a. This was a gap in the test, not in edge-lb. Without the fix, a regression that removed the per-IP connection cap would have shipped with a passing game day. · **Status:** fixed · **Blameless.**

## Summary

The fd-exhaustion scenario has one client IP (127.0.0.2) hold 1,500 idle TLS connections against a listener with `max_conns: 800` and `max_conns_per_ip: 200`, on an edge-lb whose fd limit is 1024. The check that matters is whether everyone else can still get in.

To test the test, the deliberate bug `no-per-ip-limit` switches the per-IP cap off and the game day is re-run. It did report FAIL, but only because a mechanism check ("were connections rejected for `max_conns_per_ip`?") never became true. **Clients saw 0 errors in 51,764 requests.** If someone had rewritten that mechanism check, the game day would have passed with the protection gone.

## Why the clients saw nothing

The load generator, like most well-behaved clients, keeps a small pool of keep-alive connections. They were opened during the 60 s warm-up, before the attack, and never needed replacing. The attacker filled the listener to `max_conns`. After that, edge-lb closed every *new* connection at accept, but the load generator never opened one. The harm, new users turned away, was real, but nothing in the scenario was a new user.

## Fix

The scenario now runs a **new-connection probe** from 127.0.0.1: every 100 ms, a fresh TLS handshake and one GET, with keep-alive off. More than 1% of probes failing is a failed check, based on what clients experienced, not on how edge-lb works inside.

The `no-per-ip-limit` run after the fix:

| | |
|---|---|
| fresh connections from a normal client | **2,569 of 2,601 failed** (first error: `EOF`, closed at accept by `max_conns`) |
| requests on existing keep-alive connections | 1 of 51,904 failed |
| `EdgeLBConnectionsRejected` (ticket, `reason="max_conns"`) | 16.5 s after the attack began |
| `EdgeLBFileDescriptorsExhausted` (**page**) | 41.5 s |
| attacker | 3.6 million connection attempts, up to 1,378 open from its side at once |

With the cap on (the normal game day), the probe's fresh connections succeed while the attacker is capped at 200. That result is in the README table.

## Lessons

- A check of a mechanism ("the cap fired") passes or fails with the mechanism, even when users are fine or hurting. Checks should measure what users experience, and the mechanism should be a diagnostic.
- Load generators with connection pools hide accept-path failures. Any fault that affects new connections (accept queue, TLS handshake, fd limits, SYN floods) needs a client that keeps making new connections.

## Action items

- [x] New-connection probe in the fd-exhaustion scenario, and a check that fails on > 1% probe failures.
- [ ] Not done: run the probe in every scenario. Today only fd-exhaustion has it. A certificate that fails to load would also break only new handshakes, but edge-lb rejects such a reload before it takes effect, and `TestExpiredCertIsRejectedOnReload` tests that.
