---
name: deploy-rollback
description: Roll a Kubernetes deployment back to a known-good revision through the devops MCP server, with human approval where the environment's policy requires it. Use when a rollout broke a service (new pods crash, fail readiness or can't pull their image) and an earlier revision ran fine.
---

# Roll back a bad deployment

A rollback is the right fix when the **pod template** changed for the worse:
a bad image, a broken command or env var set in the deployment, a bad probe.
It is the wrong fix when the cause is outside the template (a ConfigMap or
Secret it reads, a database migration, a dependency that is down): rolling
back changes nothing there, or makes it worse. Find out which first.

## 1. Confirm the environment

Use the environment the user named. If they didn't, ask. In `prod`, say you
are about to propose a change in production.

## 2. Show that the rollout caused it

- `k8s_get_deployments`: ready versus desired replicas, the live revision.
- `k8s_rollout_history`: which revision is live, which one ran before, what
  changed (images, change-cause).
- `k8s_get_pods` and `k8s_events`: the new pods fail (ImagePullBackOff,
  CrashLoopBackOff, readiness failures) while pods of the older revision run
  fine.
- `k8s_logs` with `previous: true` on a crashing new pod, when it crashes.

For a long investigation, delegate it to the `triager` subagent and work from
its report.

## 3. Pick the revision

The default (no `to_revision`) is the revision before the live one. Pick an
older one only when the previous revision was itself bad, and say why.

## 4. Propose

Call `propose_k8s_rollback` with a `reason` the approver can judge alone:

- the evidence: which revision broke what, in one or two sentences;
- the expected effect: which revision's images and settings come back;
- in `prod`: the blast radius (this deployment only? who depends on it?) and
  the rollback plan (roll forward to the current revision's template).

Read the result: the diff must show the change you expect (usually an image
tag) and nothing surprising. Take the warnings seriously.

## 5. Get it approved

- `status: approved` (policy allowed it): go on to apply.
- `status: pending`: show the user the summary, the diff and the warnings, and
  ask them to run `devops-approve <change_id>` **in their own terminal**. Wait
  for them to say it is approved. Never run devops-approve yourself.
- Denied by policy: stop. Tell the user what was denied and why. Don't look
  for another way to make the same change.

## 6. Apply and verify

Call `apply_change`. If it reports that the live state changed, don't
re-propose blindly: find out what changed first.

Then verify: `k8s_get_deployments` until ready equals desired,
`k8s_get_pods` for the new pods, `k8s_events` for new warnings. A rollout
can take a minute or two; check again rather than declaring success early.

## 7. Report

Symptom, evidence, cause, the change (its `change_id`), the outcome, and the
follow-up: the rollback is a stopgap until the bad revision is fixed in the
source that deploys it (the manifest, the chart, the pipeline). Otherwise the
next deploy brings the problem back.
