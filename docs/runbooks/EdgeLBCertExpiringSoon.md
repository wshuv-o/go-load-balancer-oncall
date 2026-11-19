# EdgeLBCertExpiringSoon

**Severity:** ticket when under 14 days to expiry; page when under 3 days.

## What it means

A certificate that edge-lb serves is close to expiry. Once it expires, every TLS client that checks dates (all of them) fails the handshake, which is a full outage for that listener. edge-lb refuses to load an already-expired certificate on reload, so an expired certificate can only be running if it expired while loaded.

## Queries

```sh
promtool query instant "$PROM" '(edgelb_tls_cert_not_after_seconds - time()) / 86400'
edge-lb ctl status
```

## Diagnosis

1. Which certificate is it, and what's on disk now? Renewal may have happened on disk without a reload:
   ```sh
   openssl x509 -in "$CERTS/leaf.pem" -noout -subject -enddate
   ```
2. If the file on disk is newer than what edge-lb reports, the renewal job didn't reload edge-lb. Go to step 2 of Mitigation.
3. If the file on disk is old too, the renewal job is broken (an ACME failure, expired credentials or a rate limit). Check its logs.

## Mitigation

1. Issue a new certificate. In the game day that's the CA script; in production it's your ACME client or CA.
   ```sh
   scripts/gen-certs.sh "$CERTS" 90
   ```
2. Reload, and confirm the new expiry is live. edge-lb swaps certificates without dropping connections.
   ```sh
   edge-lb ctl reload
   edge-lb ctl status
   ```
3. Check from the client side:
   ```sh
   echo | openssl s_client -connect 127.0.0.1:8443 -servername app.edge.test -CAfile "$CERTS/ca.pem" 2>/dev/null | openssl x509 -noout -enddate
   ```

While you fix a broken renewal job, you can silence the ticket (never the page) for as long as the fix needs:

```sh
id=$(amtool --alertmanager.url="$AM" silence add alertname=EdgeLBCertExpiringSoon severity=ticket --duration=1h --comment="renewal job being fixed" --author=oncall)
amtool --alertmanager.url="$AM" silence query
amtool --alertmanager.url="$AM" silence expire "$id"
```

## Escalate

If it's under 24 hours from expiry with no working renewal, declare sev-2 and page the owner of the certificate pipeline.
