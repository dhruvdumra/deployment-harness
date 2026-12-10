#!/usr/bin/env bash
# Create the local test lab: two kind clusters (dev and prod) and the demo
# workloads. Safe to re-run: existing clusters are reused.
#
# Set KIND_IMAGE to pin the Kubernetes version, e.g.
#   KIND_IMAGE=kindest/node:v1.34.0 ./scripts/lab-up.sh
# (hosts still on cgroup v1 need a node image of Kubernetes 1.34 or older).
set -euo pipefail
cd "$(dirname "$0")/.."

for tool in docker kind kubectl; do
  command -v "$tool" >/dev/null || { echo "error: $tool is not installed" >&2; exit 1; }
done

for cluster in dev prod; do
  if kind get clusters 2>/dev/null | grep -qx "$cluster"; then
    echo "kind cluster '$cluster' already exists"
  else
    kind create cluster --name "$cluster" --wait 180s ${KIND_IMAGE:+--image "$KIND_IMAGE"}
  fi
done

# dev gets every scenario; prod only the healthy app (used from Phase 2 on).
kubectl --context kind-dev apply -f tests/fixtures/
kubectl --context kind-prod apply -f tests/fixtures/healthy.yaml

cat <<'MSG'

Lab is up. The broken workloads reach their failure states within a minute or two:
  kubectl --context kind-dev get pods -n demo --watch

Then ask Claude Code: "why are the apps in the demo namespace failing in dev?"
MSG
