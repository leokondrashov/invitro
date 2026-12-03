#!/usr/bin/env bash
set -euo pipefail

root=$(realpath "$1")
shift
run=$(basename "$root" | tr '[:upper:]' '[:lower:]')
[[ $run =~ ^paper-[0-9]{8}t[0-9]{6}z$ && $# -gt 0 ]]
names=()
for study; do
    [[ $study =~ ^(trace|micro)-(pages|sabre|snapshare|snapshare-minus|full-dedup|chunks([0-9]+)?)$ ]]
    names+=("$run-$study")
done
deployment=deployment/minio-deployment
replicas=$(kubectl -n minio get "$deployment" -o jsonpath='{.spec.replicas}')
[[ $replicas == 1 ]]
quarantine="/data/$run-retired"
host=10.0.1.1

start_minio() {
    kubectl -n minio scale "$deployment" --replicas="$replicas"
    kubectl -n minio rollout status "$deployment" --timeout=120s
    curl --fail --silent --show-error --retry 12 --retry-connrefused --retry-delay 2 --max-time 5 \
        http://10.0.1.1:9000/minio/health/ready
}
trap start_minio EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
kubectl -n minio scale "$deployment" --replicas=0
kubectl -n minio wait --for=delete pod -l app=minio --timeout=120s
[[ -z $(kubectl -n minio get pods -l app=minio -o name) ]]
ssh -o BatchMode=yes "$host" sudo -n bash -s -- "$quarantine" "${names[@]}" <<'REMOTE'
set -euo pipefail
quarantine=$1
shift
mkdir -p -- "$quarantine"
for bucket; do
    src=/data/minio/$bucket
    if [[ -d $src && ! -e $quarantine/$bucket ]]; then
        mv -- "$src" "$quarantine/$bucket"
        mkdir -- "$src"
    fi
done
REMOTE
start_minio
trap - EXIT
for bucket in "${names[@]}"; do
    if mc ls minio | awk '{print $NF}' | grep -Fx "$bucket/" >/dev/null; then
        mc rb "minio/$bucket"
    fi
done
# MinIO is online while XFS frees the retired data.
ssh -o BatchMode=yes "$host" sudo -n bash -s -- "$quarantine" "${names[@]}" <<'REMOTE'
set -euo pipefail
quarantine=$1
shift
for bucket; do
    path=$quarantine/$bucket
    [[ -d $path ]] || continue
    find "$path" -mindepth 2 -maxdepth 2 -type d -path '*/_chunks*/*' -print0 |
        xargs -0 -r -P 12 -n 1 bash -c 'find "$1" -xdev -depth -delete' _
    find "$path" -xdev -depth -delete
done
df -h /data/minio
REMOTE
for study; do
    marker=$root/convert-$study.ok
    if [[ -f $marker ]]; then unlink "$marker"; fi
done
