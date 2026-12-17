---
title: High HTTP error rate
tags: [http, errors, latency, slo]
alerts: [HighErrorRate, SLOBurnRateHigh]
---

# High HTTP error rate

More requests than usual fail with 5xx.

## Narrow it down

1. Which service and since when:

   ```promql
   sum by (service) (rate(http_requests_total{code=~"5.."}[5m]))
     / sum by (service) (rate(http_requests_total[5m]))
   ```

   Use `prom_query_range` over a few hours and note when it started.
2. Did anything change then? `k8s_rollout_history` for the service, and
   `get_audit_log` for changes made through this harness.
3. What do the errors say? `loki_query` with
   `{namespace="<ns>", app="<service>"} |= "error"` around the start time.
   Group them: `sum by (pod) (count_over_time({app="<service>"} |= "error" [5m]))`
   shows whether one pod or all of them fail.
4. Is it a dependency? Errors that mention timeouts or connection refused to
   another service point there: check that service's error rate.

## Fix

- **Started with a rollout**: roll back (deploy-rollback skill).
- **One bad pod** (the others are fine): a restart of that deployment may
  help; say so with the evidence.
- **A dependency**: investigate it instead; don't restart the healthy caller.
