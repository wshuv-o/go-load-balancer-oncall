# EdgeLBConfigReloadFailed

**Severity:** ticket. The last config reload was rejected.

edge-lb is still running the previous config, so traffic is fine. But the change you meant to ship isn't live, and every reload will be rejected until the file is fixed.

## Why reloads get rejected

- The file doesn't parse, or it has unknown fields.
- It fails validation: an unknown cluster in a route, a bad address, or duplicate names.
- A certificate can't be loaded, doesn't match its key, doesn't cover its `server_names`, or has already expired.
- **The health gate:** a cluster with health checks would have 0 healthy endpoints after `reload_health_gate` (5 s). This catches configs that point at the wrong port or a decommissioned fleet before they take traffic.
- A new listener address can't be bound.

## Diagnosis

The reload response and edge-lb's log say exactly why:

```sh
edge-lb -config "$EDGE_CONFIG" -check
edge-lb ctl reload || true
promtool query instant "$PROM" 'edgelb_config_last_reload_successful'
promtool query instant "$PROM" 'increase(edgelb_config_reloads_total[1h])'
```

`edge-lb -check` validates only syntax and references. The health gate and the certificate checks run only on a real reload.

## Rollback

Put back the last good config and reload. The game day's deploy step keeps it as `$EDGE_CONFIG.last-good`; use your deploy tool's equivalent.

```sh
cp "$EDGE_CONFIG.last-good" "$EDGE_CONFIG"
edge-lb -config "$EDGE_CONFIG" -check
edge-lb ctl reload
```

The alert resolves when a reload succeeds.

## Escalate

A rejected reload needs no escalation. If a bad config was *applied*, you'll see `EdgeLBAvailabilityBudgetBurn` instead; roll back as above. That can happen if the health gate was off, or if the bad upstream was healthy but wrong.
