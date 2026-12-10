#!/usr/bin/env bash
# Delete the local test lab clusters.
set -euo pipefail
for cluster in dev prod; do
  kind delete cluster --name "$cluster"
done
