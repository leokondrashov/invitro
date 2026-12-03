#!/usr/bin/env bash
set -euo pipefail

root=$1 action=$2
shift 2
run=$(basename "$root" | tr '[:upper:]' '[:lower:]')
script=$(dirname "$0")/worker.sh
workers=(10.0.1.{3..10})
ssh_opts=(-o BatchMode=yes -o ConnectTimeout=5)
activator=lkondras/activator-ecd51ca5034883acbe737fde417a3d86

remote() {
    local host=$1 command
    shift
    printf -v command '%q ' bash -s -- "$@"
    ssh "${ssh_opts[@]}" "$host" "$command" < "$script"
}
for_workers() {
    local host pid status=0
    local -a jobs=()
    for host in "${workers[@]}"; do
        "$@" "$host" & jobs+=("$!")
    done
    for pid in "${jobs[@]}"; do wait "$pid" || status=1; done
    return "$status"
}
mode_flags() {
    chunk=4096 security=full coalesced=false sharing=false
    case "$mode" in
        chunks) chunk=131072 ;;
        chunks[0-9]*) chunk=$(( ${mode#chunks} * 1024 )) ;;
        pages) ;;
        sabre) coalesced=true ;;
        snapshare) security=partial; coalesced=true; sharing=true ;;
        snapshare-minus) security=no-image-sharing; coalesced=true; sharing=true ;;
        full-dedup) security=full-dedup ;;
        *) return 2 ;;
    esac
    format=(-chunkSize "$chunk" -chunkCompression -zstdLevel 3)
    if "$coalesced"; then format+=(-wsCoalescing -wsCompression -zstdWSLayout streams8-v1 -zstdFetchers 8); fi
}
select_workers() {
    local scope=$1 label=worker nodes
    local -a names
    if [[ $scope == micro ]]; then label=paper-inactive; fi
    nodes=$(kubectl get nodes -l 'loader-nodetype in (worker,paper-inactive)' -o json |
        jq -r '.items[] | select(any(.status.addresses[];.address=="10.0.1.3")|not) | .metadata.name')
    if [[ -n $nodes ]]; then
        mapfile -t names <<< "$nodes"
        kubectl label node "${names[@]}" "loader-nodetype=$label" --overwrite
    fi
}
set_image() {
    kubectl -n knative-serving set image deploy/activator "activator=$activator:$1"
    kubectl -n knative-serving rollout status deploy/activator --timeout=120s
}
start_worker() {
    local host=$1
    remote "$host" start "$run" "$bucket" "$rate" "${flags[@]}" > "$root/$scope-$mode-$rate-worker-${host##*.}.log" 2>&1
}
collect_worker() {
    local host=$1 result=0
    remote "$host" stop > "$out/tc-${host##*.}.log" 2>&1 || result=1
    scp "${ssh_opts[@]}" "$host:paper-experiments/$run/relay.log" "$out/relay_${host##*.}.log" || result=1
    if ssh "${ssh_opts[@]}" "$host" 'test -r ~/paper-experiments/snapshots/hit_rates.csv'; then
        scp "${ssh_opts[@]}" "$host:paper-experiments/snapshots/hit_rates.csv" "$out/hit_rates_${host##*.}.csv" || result=1
    fi
    return "$result"
}
restore_worker() { remote "$1" restore; }
reap_worker() { remote "$1" reap; }

trace_resources() {
    kubectl -n default get "$1" -o json | jq -r --rawfile revisions "$root/trace-revisions.txt" '
        ($revisions | split("\n") | map({key: ., value: true}) | from_entries) as $trace
        | .items[]
        | (.metadata.labels["serving.knative.dev/service"] // .metadata.name) as $service
        | select($trace[$service | sub("-[0-9]+$"; "")])
        | .metadata.name'
}

clean_trace() {
    local services pending
    services=$(trace_resources ksvc)
    if [[ -n $services ]]; then
        printf '%s\n' "$services" | xargs -r -n 50 kubectl -n default delete ksvc --ignore-not-found --timeout=120s
    fi
    for ((attempt=0; attempt<60; attempt++)); do
        pending=$(trace_resources pods,deployments)
        if [[ -z $pending ]]; then
            for_workers reap_worker
            return
        fi
        sleep 5
    done
    printf 'Trace workload resources did not clear from default\n' >&2
    return 1
}

case "$action" in
    clean-trace) clean_trace ;;
    activator)
        case "$1" in
            trace) select_workers trace; set_image pulsenet ;;
            trace-container) select_workers trace; set_image synchronous ;;
            micro) select_workers micro; set_image pulsenet-random ;;
            micro-container) select_workers micro; set_image synchronous ;;
            *) exit 2 ;;
        esac
        ;;
    convert)
        scope=$1 mode=$2
        mode_flags
        bucket=$run-$scope-$mode
        if [[ $scope == trace ]]; then source=snapshots; else source=$run-micro-raw; fi
        out=$root/convert-$scope-$mode
        mkdir -p "$out"
        if [[ ! -e $out/images ]]; then ln -s /tmp/images "$out/images"; fi
        "${PAPER_CONVERTER:?Set PAPER_CONVERTER to the snapshot_converter binary}" \
            -sourceBucket "$source" -revisions "${3:-$root/$scope-revisions.txt}" -bucket "$bucket" \
            -baseDir "$out" -lazy -mode "$security" -workers "${PAPER_CONVERTER_WORKERS:-12}" \
            "${format[@]}" > "$root/convert-$scope-$mode.log" 2>&1
        find "$out/snapshots" -depth -delete
        touch "$root/convert-$scope-$mode.ok"
        ;;
    start)
        scope=$1 mode=$2 rate=$3 capacity=$4
        if [[ $scope == micro ]]; then workers=(10.0.1.3); fi
        bucket=$run-$scope-$mode
        if [[ $mode == raw ]]; then
            flags=(-baseSnap -upf -ws -wsRecording -j 16)
        else
            mode_flags
            flags=(-chunking -lazy -upf -ws -cacheSize "$capacity" -security "$security" -j 16 "${format[@]}")
            if "$sharing"; then flags+=(-baseSnap); fi
            if [[ $scope == micro && ${5:-remote} == remote ]]; then flags+=(-clean); fi
        fi
        if ! for_workers start_worker; then
            tail -25 "$root/$scope-$mode-$rate-worker-"*.log >&2
            exit 1
        fi
        ;;
    collect)
        scope=$1 out=$2
        if [[ $scope == micro ]]; then workers=(10.0.1.3); fi
        mkdir -p "$out"
        result=0
        for_workers collect_worker || result=1
        awk '
            /request received, image/ { requests++ }
            /Loaded snapshot for rev/ { restores++ }
            /Invocation to .* completed/ { invocations++ }
            /starting from (base snapshot|image)/ { boots++ }
            END {
                print "relay_requests\tsnapshot_restores\trelay_responses\timage_boots"
                printf "%d\t%d\t%d\t%d\n", requests, restores, invocations, boots
                if (!requests || !restores) exit 1
            }
        ' "$out"/relay_*.log > "$out/relay-summary.tsv" || result=1
        if ((result)); then
            printf 'Incomplete relay collection in %s\n' "$out" >&2
            exit "$result"
        fi
        if [[ $scope == micro ]]; then
            phase=$(basename "$out")
            if [[ $phase =~ ^micro-(.+)-1gbps$ || $phase =~ ^micro-(chunks[0-9]+)-10gbps$ ]]; then
                bash "$0" "$root" retire micro "${BASH_REMATCH[1]}"
            fi
        fi
        ;;
    footprint)
        bucket=$run-$1-$2
        ssh "${ssh_opts[@]}" 10.0.1.1 "sudo -n du -sb /data/minio/$bucket; df -T /data/minio" > "$root/footprint-$1-$2.tsv"
        ;;
    retire)
        scope=$1 mode=$2
        mode_flags
        [[ $run =~ ^paper-[0-9]{8}t[0-9]{6}z$ && $scope =~ ^(trace|micro)$ ]]
        bucket=$run-$scope-$mode
        if [[ $scope == trace ]]; then bash "$0" "$root" footprint "$scope" "$mode"; fi
        mc rb --force "minio/$bucket" > "$root/retire-$scope-$mode.log" 2>&1
        unlink "$root/convert-$scope-$mode.ok"
        if [[ $scope == trace && $mode == chunks ]]; then
            for staging in "$root/convert-chunks/snapshots" "$root/convert-chunks-lazy/snapshots"; do
                if [[ -d $staging ]]; then find "$staging" -depth -delete; fi
            done
        fi
        ;;
    restore)
        select_workers trace
        set_image pulsenet
        for_workers restore_worker
        ;;
    *) exit 2 ;;
esac
