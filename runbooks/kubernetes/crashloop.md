---
title: Pods in CrashLoopBackOff
tags: [kubernetes, crashloop, restarts]
alerts: [KubePodCrashLooping]
---

# Pods in CrashLoopBackOff

The container starts, exits, and Kubernetes restarts it with a growing
back-off. The pod never stays Ready.

## Find out why it exits

1. `k8s_get_pods`: the last termination reason and exit code.
   - `OOMKilled` (exit 137): see [oomkilled.md](oomkilled.md).
   - `Error` with exit 1 or 2: the application failed on start.
2. `k8s_logs` with `previous: true`: the crashed instance's last lines. Look
   for a missing environment variable, a config file that doesn't parse, a
   dependency it can't reach.
3. `k8s_events`: failing liveness probes kill healthy-but-slow containers too
   ("Liveness probe failed", then "Killing").
4. With Loki: `loki_query` on `{namespace="<ns>", pod=~"<deployment>-.*"}`
   over the last hour shows every crash, not only the last one.

## Fix

- **A bad release** (it started after a rollout): roll back with the
  deploy-rollback skill.
- **Missing config or secret**: a person fixes the manifest or creates the
  Secret. A restart won't help.
- **A liveness probe that is too strict**: raise `initialDelaySeconds` or
  `failureThreshold` in the manifest.

A rollout restart never fixes a crash loop: the new pods crash the same way.
