# Postmortem: burn-rate alerts read the previous evaluation's ratios (rule group race)

**Date:** 2026-11-19, during development · **Severity if in production:** sev-4. The alerts still fired, but their timing and `$value` varied by one evaluation interval, and the rule tests were flaky. · **Status:** fixed · **Blameless.**

## Summary

`promtool test rules` gave different answers on different runs of the same file. In one run the latency burn alert's annotation showed 17.29%, and in the next 17.8%. One run had `EdgeLBClusterDegraded` firing at 4m; another had it not firing until 5m.

The SLO alerts were in a different rule group (`edgelb-slo-alerts`) from the recording rules they read (`edgelb-sli`). Prometheus runs rule groups independently. At a given evaluation time an alert might see the ratios recorded in this evaluation, or the ones from the previous one. Rules *within* one group run in order, so later rules see earlier rules' output from the same evaluation.

## Impact

None (found before commit). In production, the effect would have been an extra evaluation interval (5 s here, often 15-60 s) of detection delay on some evaluations, and an alert `$value` one interval stale. The unit tests would have been flaky in CI, and flaky tests get ignored or deleted.

## Detection

The rule unit tests compare exact annotation text, which includes `$value`. A value that changed between identical runs was the clue. Tests that only check whether an alert fires would have hidden this most of the time.

## Root cause

Recording rules and the alerts built on them were split across two groups for tidiness. Nothing orders the two groups' evaluations relative to each other.

## Fix

The recording rules, the burn-rate alerts and `EdgeLBClusterDegraded` (which reads `edgelb:endpoints_available:ratio`) are now one group, `edgelb-slo`, recording rules first. After the fix, 8 consecutive runs of `promtool test rules` passed with identical values. `EdgeLBClusterDegraded` now fires at exactly the expected 4m: one evaluation after the ratio drops below 0.5, plus its 1m `for`.

## Also found while writing these tests

- **The annotations described the wrong window.** In `A and B`, `$value` is the left-hand side's value. The page annotation said "over 5m" but showed the 1h ratio. Fixed to say "over 1h" (page) and "over 6h" (ticket).
- **The expectation was wrong, not the rule.** One test was meant to show that "a 2-minute burst of 50% errors must not page". The rule paged, and the rule was right: 2,000 errors in 2 minutes is 4.6% of a 30-day budget of 43,200 errors. The test now checks the real property: the burst pages, and the page resolves within 5 minutes of the burst ending because the 5m window empties. The 30m window keeps the ticket open longer.

## Action items

- [x] Merge the groups; add a comment in `rules.yml` explaining why they must stay together.
- [x] Check annotation text (and so `$value`) in every rule test.
