#!/usr/bin/env bash
# Tail latency/throughput CSV lines from all loadgen pods while you trigger
# the interference spike in the other service. Each line is:
#   time_s,qps,err_per_s,p50_us,p99_us,p999_us,max_us,samples
set -euo pipefail

NAMESPACE="${1:-memcached-loader}"

exec kubectl -n "${NAMESPACE}" logs -l app=memcached-loadgen -f --prefix --max-log-requests=10
