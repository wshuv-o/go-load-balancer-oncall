# On-call for edge-lb

This is how edge-lb would be run by a small team with one person on call at a time. It covers what wakes someone up, how incidents are graded and escalated, and what gets handed over at the end of a shift.

## Page or ticket

**A page means a human has to act now, or users will be hurt (or already are).** Anything that can wait for working hours is a ticket. Every alert in [`rules.yml`](../deploy/prometheus/rules.yml) has a `severity` label. Alertmanager routes `page` to the pager and `ticket` to the ticket queue, and a page inhibits the ticket for the same problem.

| Alert | Severity | Why this severity |
|---|---|---|
| EdgeLBAvailabilityBudgetBurn (14.4x, 1h+5m) | **page** | 2% of the month's error budget in an hour. At that rate the budget is gone in about two days. |
| EdgeLBAvailabilityBudgetBurn (6x, 6h+30m) | ticket | A slow burn. It matters this week, not tonight. |
| EdgeLBLatencyBudgetBurn (14.4x / 6x) | **page** / ticket | Same reasoning, for the 250 ms latency SLO. |
| EdgeLBDown | **page** | No metrics and possibly no traffic. |
| EdgeLBClusterDegraded | **page** | Half the capacity is gone, and the next failure means 503s. |
| EdgeLBFileDescriptorsExhausted | **page** | edge-lb can't accept clients or open upstream connections. |
| EdgeLBCertExpiringSoon (< 3 days) | **page** | An outage with a known start time. |
| EdgeLBCertExpiringSoon (< 14 days) | ticket | Enough time to fix the renewal job in working hours. |
| EdgeLBEndpointDown | ticket | edge-lb has already routed around it. A human only needs to fix the backend. |
| EdgeLBEndpointEjected | ticket | Same: outlier ejection already contained it. |
| EdgeLBEndpointFlapping | ticket | The LB takes it out each time it fails; a human should keep it out until it is fixed. |
| EdgeLBUpstreamLatencyHigh | ticket | A cause, not a symptom. If users feel it, the latency burn alert pages. |
| EdgeLBRetryBudgetExhausted | ticket | The budget is protecting the backends. Find out why retries are needed. |
| EdgeLBConfigReloadFailed | ticket | The old config is still serving. Nothing is broken; a change just didn't ship. |
| EdgeLBConnectionsRejected | ticket | The per-IP cap is containing one client. If real clients are turned away, the fd page fires. |

The rule behind the table: **page on symptoms users feel, or will feel soon. Ticket on causes the LB has already contained.** The game days check this. A killed backend, a backend returning 30% errors and a connection-exhaustion attack all opened tickets and paged nobody, because clients saw nothing (see the results table in the README).

## Severity levels

| Sev | Meaning | Examples | Response |
|---|---|---|---|
| **sev-1** | Most or all traffic through edge-lb is failing | edge-lb down with no failover; an expired cert; a bad config applied to every instance | Page the on-call and the secondary. Incident commander named in 5 minutes. Status page updated. Updates every 30 minutes. |
| **sev-2** | A meaningful share of users affected, or one more failure from sev-1 | availability page firing; cluster degraded; fd exhaustion | Page the on-call. Pull in the owning service team. Updates every hour. |
| **sev-3** | Contained, no user impact | an endpoint ejected or down; a reload rejected; cert < 14 days | A ticket, handled in working hours. |

Any responder can raise the severity; lower it only after impact has stopped.

## Escalation

1. **Primary on-call:** acknowledge within 5 minutes (sev-1/2). Start from the alert's `runbook_url`.
2. **Secondary on-call:** paged automatically if the primary hasn't acknowledged in 10 minutes, or by the primary at any time.
3. **Owning service team:** when the cause is a backend (the usual case once edge-lb has isolated it).
4. **Edge-lb owner:** when the cause is edge-lb itself (a crash, a bug, a regression after an upgrade).
5. **Security:** for connection-exhaustion or abuse traffic.

If you're unsure whether to escalate, escalate. Being pulled in for nothing costs less than an incident that runs on.

## During an incident

- Mitigate first, then diagnose. Draining an endpoint (`edge-lb ctl drain`) and rolling back a config (`cp $EDGE_CONFIG.last-good $EDGE_CONFIG && edge-lb ctl reload`) are safe and reversible.
- Note every action in the incident channel with a timestamp. The postmortem timeline is built from these notes.
- Don't raise the retry budget, ejection limits or connection caps mid-incident to make an alert stop. They exist to limit the damage.

## Shift handover template

Copy this into the handover channel at the end of each shift.

```text
edge-lb on-call handover: <outgoing> -> <incoming>, <date>

Pages this shift: <n>   Tickets opened: <n>
Open incidents:
  - <sev> <title> - status, next step, owner
Silences active (amtool silence query):
  - <matcher> until <time> - why
Drained endpoints (edge-lb ctl status):
  - <cluster>/<endpoint> - why, who to ask before undraining
Config changes shipped: <version, what changed> / rejected reloads: <why>
Error budget (30d): availability <x>% left, latency <y>% left
Certificates expiring < 30 days: <name, date, renewal status>
Watch out for: <anything flaky, planned maintenance, a risky deploy>
```

Before you hand over, check the parts that are easy to forget:

```sh
edge-lb ctl status
amtool --alertmanager.url="$AM" silence query
promtool query instant "$PROM" '1 - (edgelb:sli_errors:ratio_rate6h / 0.001)'
```

## After an incident

Every sev-1 and sev-2 gets a blameless postmortem within five working days, using the format in [docs/postmortems](postmortems/). It covers what happened, the impact, how it was detected and how fast, the root cause, what went well and what didn't, and action items with owners. Every action item gets a ticket.
