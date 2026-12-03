#!/usr/bin/env bash
set -euo pipefail

root=$(realpath "$1")
shift
here=$(dirname "$0")
status=$root/status.tsv
failed=0
rerun_list=
exec 9>"$root/run.lock"
flock -n 9

hook() { bash "$here/hooks.sh" "$root" "$@"; }
report() { printf '%s\t%s\t%s\n' "$(date -u +%FT%TZ)" "$1" "$2" | tee -a "$status"; }
record() {
    local name=$1
    shift
    report "$name" running
    if "$@"; then
        report "$name" completed
        return 0
    fi
    report "$name" failed
    failed=1
    return 1
}
loader() {
    local phase=$1
    go run ./tools/multi_loader --failFast --multiLoaderConfigPath "$root/$phase.json" > "$root/$phase.log" 2>&1
    local result=$?
    if ((result)); then tail -25 "$root/$phase.log" >&2; fi
    return "$result"
}
wait_for_process() {
    local pid=$1
    while kill -0 "$pid" 2>/dev/null; do sleep 15; done
}
ensure_converted() {
    local scope=$1 mode=$2
    if [[ -f $root/convert-$scope-$mode.ok ]]; then return; fi
    record "convert-$scope-$mode" hook convert "$scope" "$mode"
}
trace() {
    local mode=$1
    ensure_converted trace "$mode" || return
    hook activator trace && loader "trace-$mode"
}

retry_trace_replay() {
    local phase=$1
    hook clean-trace && hook activator trace || return
    if loader "$phase"; then return; fi
    mv -- "$root/$phase.log" "$root/$phase-first-attempt.log" || return
    hook clean-trace && hook activator trace || return
    loader "$phase"
}

resume_trace() {
    local mode=$1 study studies name phase experiment original result=0
    if ! ensure_converted trace "$mode" || ! hook activator trace; then return 1; fi
    original=$root/trace-$mode.json
    studies=$(jq -ce '.Studies[]' "$original") || return
    while IFS= read -r study; do
        name=$(jq -r '.Name' <<< "$study")
        experiment=$name
        if [[ -n $rerun_list ]]; then
            grep -Fxq -- "$name" "$rerun_list" || continue
            experiment=rerun-$name
        fi
        phase=resume-$experiment-$(date -u +%Y%m%dT%H%M%SZ)
        if awk -F '\t' -v name="$experiment" '$2 == name {state=$3} END {exit state != "completed"}' "$status"; then
            continue
        fi
        jq --argjson study "$study" '.Studies = [$study | del(.PostStudyScript)]' "$original" > "$root/$phase.json" || return
        record "$experiment" retry_trace_replay "$phase" || result=1
    done <<< "$studies"
    hook clean-trace || return
    return "$result"
}
raw_ready() {
    local bucket revision file missing=$root/micro-missing-snapshots.txt
    : > "$missing"
    bucket=$(basename "$root" | tr '[:upper:]' '[:lower:]')-micro-raw
    while read -r revision; do
        for file in info_file snap_file mem_file working_set_pages; do
            if ! mc stat "minio/$bucket/$revision/$file" >/dev/null 2>&1; then
                printf '%s\n' "$revision" >> "$missing"
                printf 'Missing snapshot object %s/%s\n' "$revision" "$file" >&2
                break
            fi
        done
    done < "$root/micro-revisions.txt"
    [[ ! -s $missing ]]
}
capture() {
    if raw_ready; then return; fi
    if [[ -f $root/micro-capture.json ]]; then
        hook start micro raw 10 0 && hook activator micro && loader micro-capture || true
        hook collect micro "$root/micro-capture" || true
    fi
    if raw_ready; then return; fi
    if [[ ! -f $root/micro-capture.json ]]; then return 1; fi
    jq --rawfile missing "$root/micro-missing-snapshots.txt" '
        ($missing | split("\n")) as $revisions
        | .Studies |= map(select(("cold-" + .Config.RpsFunction + "-0") as $rev | $revisions | index($rev)))
    ' "$root/micro-capture.json" > "$root/micro-capture-retry.json" || return
    if [[ $(jq '.Studies | length' "$root/micro-capture-retry.json") == 0 ]]; then return 1; fi
    hook start micro raw 10 0 && hook activator micro && loader micro-capture-retry || true
    hook collect micro "$root/micro-capture-retry" || true
    raw_ready
}
micro() {
    local mode=$1 rate=$2 phase=micro-$1-$2gbps result=0
    local policy=${3:-remote}
    if [[ $policy == local ]]; then phase=micro-$mode-local; fi
    ensure_converted micro "$mode" || return
    if [[ $rate == 10 ]]; then hook footprint micro "$mode" || return; fi
    hook start micro "$mode" "$rate" 1048576 "$policy" && hook activator micro && loader "$phase" || result=1
    hook collect micro "$root/$phase" || result=1
    return "$result"
}
pilot() {
    local result=0
    if [[ ! -f $root/convert-micro-chunks128.ok ]]; then
        hook convert micro chunks128 "$root/micro-pilot-revisions.txt" || return
    fi
    hook start micro chunks128 10 32768 && hook activator micro && loader micro-pilot || result=1
    hook collect micro "$root/micro-pilot" || result=1
    if ((result == 0)); then hook retire micro chunks128 || result=1; fi
    return "$result"
}
initial_baseline() {
    if [[ -n ${1:-} ]]; then
        wait_for_process "$1"
        grep -q 'All studies completed' "$root/baseline.log"
    else
        loader baseline
    fi
}
restore() {
    local result=$?
    trap - EXIT
    hook restore || result=1
    exit "$result"
}
trap restore EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ ${1:-} == --trace-only ]]; then
    if [[ -n ${2:-} ]]; then
        rerun_list=$(realpath "$2")
        [[ -s $rerun_list ]]
    fi
    for mode in pages sabre snapshare snapshare-minus full-dedup; do
        group=trace-$mode
        if [[ -n $rerun_list ]]; then
            grep -Eq "^trace-$mode-[0-9]+gib$" "$rerun_list" || continue
            group=rerun-$group
        fi
        bucket="minio/$(basename "$root" | tr '[:upper:]' '[:lower:]')-trace-$mode"
        if ! mc stat "$bucket" >/dev/null 2>&1 && [[ -f $root/convert-trace-$mode.ok ]]; then
            unlink "$root/convert-trace-$mode.ok"
        fi
        if awk -F '\t' -v name="$group" '$2 == name {state=$3} END {exit state != "completed"}' "$status"; then
            continue
        fi
        record "$group" resume_trace "$mode" || true
        if ! record "retire-$group" bash "$here/retire-buckets.sh" "$root" "trace-$mode"; then exit 1; fi
    done
    exit "$failed"
fi

record trace-container initial_baseline "${1-}" || true
if [[ -n ${2:-} ]]; then
    wait_for_process "$2"
    if [[ $(grep -c 'finished commiting snapshot' "$root/convert-trace-chunks.log") == 701 ]] &&
       ! grep -Eq 'level=(error|fatal)' "$root/convert-trace-chunks.log"; then
        touch "$root/convert-trace-chunks.ok"
        report convert-trace-chunks completed
    fi
fi
record micro-pilot pilot || true
record trace-chunks trace chunks || true
micro_ready=false
if record micro-capture capture; then micro_ready=true; fi
if "$micro_ready"; then
    record micro-chunks-10gbps micro chunks 10 || true
fi
for mode in pages sabre snapshare snapshare-minus full-dedup; do
    record "trace-$mode" trace "$mode" || true
    if "$micro_ready"; then record "micro-$mode-10gbps" micro "$mode" 10 || true; fi
    if [[ $mode == snapshare ]] && "$micro_ready"; then
        record micro-snapshare-local micro snapshare 10 local || true
    fi
done
record micro-container bash -c 'bash "$1/hooks.sh" "$2" activator micro-container && go run ./tools/multi_loader --failFast --multiLoaderConfigPath "$2/micro-container.json" > "$2/micro-container.log" 2>&1' _ "$here" "$root" || true
if "$micro_ready"; then
    for mode in chunks pages sabre snapshare snapshare-minus full-dedup; do
        for rate in 5 2 1; do record "micro-$mode-${rate}gbps" micro "$mode" "$rate" || true; done
    done
    for size in 8 16 32 64 256; do record "micro-chunks$size-10gbps" micro "chunks$size" 10 || true; done
fi
exit "$failed"
