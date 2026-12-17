#!/usr/bin/env bash
# Start Prometheus (localhost:9090) and Loki (localhost:3100) in Docker, for
# the observability integration test and for trying the tools locally.
# Stop them with scripts/obs-down.sh.
set -euo pipefail
cd "$(dirname "$0")/.."

PROMETHEUS_IMAGE=${PROMETHEUS_IMAGE:-prom/prometheus:v3.1.0}
LOKI_IMAGE=${LOKI_IMAGE:-grafana/loki:3.3.2}

docker rm -f devops-lab-prometheus devops-lab-loki >/dev/null 2>&1 || true
docker run -d --name devops-lab-prometheus -p 9090:9090 \
  -v "$PWD/tests/observability:/etc/prometheus:ro" \
  "$PROMETHEUS_IMAGE" --config.file=/etc/prometheus/prometheus.yml >/dev/null
docker run -d --name devops-lab-loki -p 3100:3100 \
  "$LOKI_IMAGE" -config.file=/etc/loki/local-config.yaml >/dev/null

wait_for() {
  for _ in $(seq 1 90); do
    if curl -fsS "$1" >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "$2 did not become ready at $1" >&2
  docker logs --tail 50 "$3" >&2 || true
  return 1
}
wait_for http://localhost:9090/-/ready Prometheus devops-lab-prometheus
wait_for http://localhost:3100/ready Loki devops-lab-loki
echo "Prometheus: http://localhost:9090  Loki: http://localhost:3100"
