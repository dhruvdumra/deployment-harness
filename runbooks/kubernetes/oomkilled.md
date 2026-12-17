---
title: Containers OOMKilled
tags: [kubernetes, memory, oom]
alerts: [KubeContainerOOMKilled, KubeMemoryOvercommit]
---

# Containers OOMKilled

The kernel killed the container because it used more memory than its limit
(exit code 137, reason `OOMKilled`).

## Confirm

1. `k8s_get_pods`: last termination reason `OOMKilled`, restarts climbing.
2. `k8s_describe` the pod: the container's `resources.limits.memory`.
3. With Prometheus, memory against the limit over the last day:

   ```promql
   max by (pod) (container_memory_working_set_bytes{namespace="<ns>", container="<c>"})
     / on (pod) group_left max by (pod) (kube_pod_container_resource_limits{resource="memory", namespace="<ns>", container="<c>"})
   ```

   A steady climb to 1.0 is a leak; a jump at a deploy is a new release
   needing more; spikes match traffic.

## Fix

- **New release uses more memory**: roll back (deploy-rollback skill), then
  raise the limit in the manifest before redeploying.
- **Traffic**: more replicas spread the load (`propose_k8s_scale`), if the
  service scales horizontally.
- **A leak**: rolling back or restarting buys time; the code needs a fix.

Never raise a limit past what the nodes can hold: check node allocatable
memory first.
