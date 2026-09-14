#!/usr/bin/env bash
#
# MIT License
#
# Copyright (c) 2023 EASL and the vHive community
#
# Permission is hereby granted, free of charge, to any person obtaining a copy
# of this software and associated documentation files (the "Software"), to deal
# in the Software without restriction, including without limitation the rights
# to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
# copies of the Software, and to permit persons to whom the Software is
# furnished to do so, subject to the following conditions:
#
# The above copyright notice and this permission notice shall be included in all
# copies or substantial portions of the Software.
#
# THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
# IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
# FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
# AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
# LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
# OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
# SOFTWARE.
#
#
# Deploys the redis_loader benchmark infrastructure: 15 independent Redis
# replicas behind one Service (redis-deployment.yaml -- see the caveats in
# that file about them not sharing data), each with a redis-exporter
# sidecar, discovered by Prometheus via a ServiceMonitor
# (redis-servicemonitor.yaml) rather than a Helm-installed exporter -- see
# scripts/setup/expose_infra_metrics.sh for how the underlying
# kube-prometheus-stack got installed. The memtier benchmark Job is
# intentionally left out of this script -- launch it separately (and as
# many times as you like) once the infra below is up:
#
#   kubectl apply -f memtier-job.yaml
#
# Usage: ./deploy.sh

set -euo pipefail
cd "$(dirname "$0")"

echo "=== 1/3: deploying redis-bench (15 replicas + exporter sidecars) ==="
kubectl apply -f redis-deployment.yaml
kubectl rollout status deployment/redis-bench --timeout=180s

echo "=== 2/3: registering the ServiceMonitor so Prometheus scrapes all replicas ==="
kubectl apply -f redis-servicemonitor.yaml

echo "=== 3/3: publishing benchmark scripts as a ConfigMap ==="
kubectl create configmap redis-benchmark-scripts \
	--from-file=run_memtier_benchmark.sh=../run_memtier_benchmark.sh \
	--from-file=parse_results.py=../parse_results.py \
	--dry-run=client -o yaml | kubectl apply -f -

cat <<'EOF'

=== redis_loader infra is up ===
Redis:            redis-bench.default.svc.cluster.local:6379 (15 independent replicas, load-balanced per-connection)
Redis exporter:   one sidecar per replica, all scraped via ServiceMonitor into the cluster's Prometheus

Start a benchmark run:
  kubectl apply -f memtier-job.yaml
  kubectl logs -f job/memtier-bench

Pull results out once the Job completes:
  kubectl cp $(kubectl get pod -l app=memtier-bench -o jsonpath='{.items[0].metadata.name}'):/results ./results

If Prometheus/Grafana aren't already port-forwarded (see
scripts/setup/expose_infra_metrics.sh), forward them yourself:
  kubectl port-forward -n monitoring svc/prometheus-operated 9090
  kubectl port-forward -n monitoring deployment/prometheus-grafana 3000  # admin / prom-operator
Redis exporter metrics appear under the "redis_*" series in both, one set
per replica (distinguished by the "pod" label) -- sum/avg across pods to
see the fleet, or break out by pod to see one replica at a time.
EOF
