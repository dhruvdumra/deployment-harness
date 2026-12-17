---
title: ImagePullBackOff and stuck rollouts
tags: [kubernetes, image, rollout, deploy]
alerts: [KubeDeploymentReplicasMismatch, KubeDeploymentRolloutStuck]
---

# ImagePullBackOff and stuck rollouts

A new pod can't pull its image, so the rollout stops: the old pods keep
serving, the new one sits in `ImagePullBackOff` or `ErrImagePull`.

## Confirm

1. `k8s_get_deployments`: ready is below desired, or the revision moved but
   the new ReplicaSet has no ready pods.
2. `k8s_events`: `Failed to pull image ... not found` (a typo in the tag, or a
   tag that was never pushed) or `unauthorized` (pull credentials).
3. `k8s_rollout_history`: which revision changed the image, and the last one
   that ran.

## Fix

- **Wrong or missing tag**: roll back to the last good revision with the
  deploy-rollback skill, then fix the tag in the source that deploys it.
- **Registry credentials**: a person fixes the `imagePullSecrets`; the agent
  never touches Secrets.
- **Registry outage**: wait; the old pods are still serving. Don't scale down.
