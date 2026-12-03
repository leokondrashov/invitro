#!/usr/bin/env bash
set -euo pipefail
umask 077

usage() {
    cat <<'HELP'
Usage: WORKER=user@host WORKER_NODE=kubernetes-node MINIO_HOST=loader-ip tools/page_probe/rerun.sh [--with-aes [--record-warmer-working-set]]

Run the container baseline, snapshot capture, base restore, 4 KiB restore, and
six serial restores of one snapshot. --with-aes also captures snapshots and
runs paired cold versus warmed cache trials for Go AES, then Python AES.
--record-warmer-working-set restores revision 0 of each AES warmer once to
record its working-set pages and saves their 4 KiB content hashes.

Optional environment variables:
  OUT_DIR            new output directory (default: data/out/bench/page-probe-<id>)
  MINIO_PORT         unused port on the Loader host (default: 19000)
  HOST_IFACE         worker interface passed to vHive (default: vHive autodetection)
  VHIVE_REPO         git source containing the pinned vHive revision
  PROBE_IMAGE_REPO   HTTPS repository with :latest and :esgz (default: ghcr.io/hyscale-lab/page-probe)
  SYNC_ACTIVATOR     container baseline activator image
  PULSE_ACTIVATOR    PulseNet activator image that discovers worker nodes on port 8080
  QUEUE_IMAGE        Knative queue-proxy image
  AUTOSCALER_IMAGE   Knative autoscaler image
  DOCKER             Docker executable (default: docker, or noninteractive sudo docker)
HELP
}

die() { printf '%s\n' "$*" >&2; exit 1; }
log() { printf '\n== %s ==\n' "$*"; }

with_aes=false
record_warmer_working_set=false
for option in "$@"; do
    case $option in
        -h|--help) usage; exit 0 ;;
        --with-aes) with_aes=true ;;
        --record-warmer-working-set) record_warmer_working_set=true ;;
        *) usage >&2; exit 2 ;;
    esac
done
if $record_warmer_working_set && ! $with_aes; then
    die '--record-warmer-working-set requires --with-aes'
fi
: "${WORKER:?Set WORKER to the SSH destination}"
: "${WORKER_NODE:?Set WORKER_NODE to the Kubernetes node name}"
: "${MINIO_HOST:?Set MINIO_HOST to the Loader host IP reachable from the worker}"
[[ $MINIO_HOST =~ ^[0-9]+(\.[0-9]+){3}$ ]] || die 'MINIO_HOST must be an IPv4 address'
minio_port=${MINIO_PORT:-19000}
[[ $minio_port =~ ^[0-9]+$ ]] && (( 10#$minio_port >= 1024 && 10#$minio_port <= 65535 )) ||
    die 'MINIO_PORT must be a port from 1024 through 65535'
[[ $(uname -sm) == 'Linux x86_64' ]] || die 'Run on a Linux amd64 Loader host'

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../.." && pwd)
cd "$repo"
vhive_commit=c46bafa541a48b0b0f5934e03d8ea9b3ba5d8ad2
vhive_repo=${VHIVE_REPO:-https://github.com/vhive-serverless/vhive.git}
image=${PROBE_IMAGE_REPO:-ghcr.io/hyscale-lab/page-probe}
[[ $image =~ ^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+$ && ${image%%/*} == *.* ]] ||
    die 'PROBE_IMAGE_REPO must include the registry and repository, without a tag'
probe_image=$image:latest
probe_guest_image=$image:esgz
sync_activator=${SYNC_ACTIVATOR:-docker.io/lkondras/activator-ecd51ca5034883acbe737fde417a3d86:synchronous}
pulse_activator=${PULSE_ACTIVATOR:-docker.io/lkondras/activator-ecd51ca5034883acbe737fde417a3d86:pulsenet-random}
queue_image=${QUEUE_IMAGE:-docker.io/lkondras/queue-39be6f1d08a095bd076a71d288d295b6:fast-drain}
autoscaler_image=${AUTOSCALER_IMAGE:-docker.io/lkondras/autoscaler-12c0fa24db31956a7cfa673210e4fa13:synchronous}
minio_endpoint=$MINIO_HOST:$((10#$minio_port))
minio_image=docker.io/pgsty/minio@sha256:b6bfe7239bfc83fb90d31612d9704d86039dd714f7904b3f1ad68f211e602372
worker_dir=
cluster_config_started=false
worker_label_changed=false
phase=
minio_pid=
minio_container=
private=

for tool in curl envsubst git go jq kn kubectl mc openssl python3 scp ssh tar; do
    command -v "$tool" >/dev/null || die "Missing Loader host tool: $tool"
done
if $record_warmer_working_set; then
    command -v cmp >/dev/null || die 'Missing Loader host tool for working-set recording: cmp'
fi
git lfs version >/dev/null
id=page-probe-$(date -u +%Y%m%d%H%M%S)-$(openssl rand -hex 3)
docker_cmd=("${DOCKER:-docker}")
if ! "${docker_cmd[@]}" info >/dev/null 2>&1; then
    docker_cmd=(sudo -n "${docker_cmd[@]}")
    "${docker_cmd[@]}" info >/dev/null || die 'Docker is unavailable'
fi

# Quote arguments for the worker's SSH login shell.
remote() {
    local command
    printf -v command '%q ' "$@"
    ssh -o BatchMode=yes -o ConnectTimeout=5 -- "$WORKER" "$command"
}
copy_to_worker() {
    scp -q -o BatchMode=yes -- "$@" "$WORKER:$worker_dir/"
}
k() { kubectl -n knative-serving "$@"; }
mc_run() { mc --config-dir "$private/mc" "$@"; }
worker() { remote bash "$worker_dir/worker.sh" "$1" "$worker_dir" "${@:2}"; }
delete_services() {
    kubectl -n default delete ksvc -l "page-probe-run=$id" --ignore-not-found --timeout=90s
}

node=$(kubectl get node "$WORKER_NODE" -o json)
worker_ip=$(jq -er '[.status.addresses[] | select(.type == "InternalIP").address |
    select(test("^[0-9]+(\\.[0-9]+){3}$"))][0]' <<< "$node")
original_worker_label=$(jq -c '.metadata.labels["loader-nodetype"]' <<< "$node")
endpoint=$worker_ip:8080
workers=$(kubectl get nodes -l 'loader-nodetype in (worker,singlenode)' -o json |
    jq -r '.items[].metadata.name')
[[ -z $workers || $workers == "$WORKER_NODE" ]] ||
    die 'Another node is labeled loader-nodetype=worker or singlenode'
existing=$(kubectl -n default get ksvc -o json | jq -r --argjson with_aes "$with_aes" '
    .items[].metadata.name | select(startswith("cold-page-probe-") or
      ($with_aes and test("^cold-aes-(go|python)-45000-45450-")))')
[[ -z $existing ]] || die "Existing Knative service names conflict with this run: $existing"
remote bash -s -- "$worker_ip" <<'WORKER'
set -euo pipefail
[[ $(uname -sm) == 'Linux x86_64' ]]
for tool in curl ip ss sudo tmux; do
    command -v "$tool" >/dev/null
done
ip -o -4 addr show | awk '{print $4}' | cut -d/ -f1 | grep -Fx "$1" >/dev/null
sudo -n test -c /dev/kvm
sudo -n test -S /run/firecracker-containerd/containerd.sock
[[ -z $(ss -H -ltn 'sport = :8080') ]] || { echo 'Worker relay port 8080 is occupied' >&2; exit 1; }
WORKER

out=${OUT_DIR:-data/out/bench/$id}
mkdir -p -- "$(dirname "$out")"
mkdir -- "$out"
out=$(cd "$out" && pwd)
private=$(mktemp -d)
stage=$private/loader
mkdir -p "$stage/workloads/container/yamls" "$stage/pkg/driver/deployment"
log "Writing results to $out"

stop_relay() {
    [[ -n $phase ]] || return 0
    worker stop "$id-$phase" || return 1
    scp -q -o BatchMode=yes -- "$WORKER:$worker_dir/$phase/relay.log" "$out/$phase/relay.log" ||
        printf 'Relay log unavailable for %s\n' "$phase" >&2
    if remote sudo -n test -f "$worker_dir/$phase/snapshots/hit_rates.csv"; then
        remote sudo -n cat "$worker_dir/$phase/snapshots/hit_rates.csv" > "$out/$phase/hit_rates.csv" || return 1
    fi
    phase=
}

stop_minio() {
    if [[ -n $minio_pid ]]; then
        kill "$minio_pid" 2>/dev/null || true
        wait "$minio_pid" 2>/dev/null || true
        minio_pid=
    fi
}

cleanup() {
    local rc=$? failed=0
    trap - EXIT
    set +e
    if $cluster_config_started; then
        delete_services >/dev/null || failed=1
    fi
    stop_relay || failed=1
    if [[ -n $worker_dir ]]; then
        remote rm -f "$worker_dir/relay.env" || failed=1
    fi
    if $cluster_config_started; then
        restore_knative || failed=1
        kubectl delete clusterrolebinding,clusterrole "$id" --ignore-not-found >/dev/null || failed=1
    fi
    if $worker_label_changed; then
        kubectl patch node "$WORKER_NODE" --type merge \
            -p "{\"metadata\":{\"labels\":{\"loader-nodetype\":$original_worker_label}}}" >/dev/null || failed=1
    fi
    stop_minio
    if [[ -n $minio_container ]]; then
        "${docker_cmd[@]}" rm -v "$minio_container" >/dev/null || failed=1
    fi
    if (( rc == 0 && failed == 0 )) && [[ -n $worker_dir ]]; then
        remote sudo -n rm -rf -- "$worker_dir" || failed=1
    fi
    rm -rf -- "$private"
    if (( failed )); then
        printf 'Cleanup incomplete. Inspect %s and %s:%s\n' "$out" "$WORKER" "$worker_dir" >&2
        (( rc != 0 )) || rc=1
    fi
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

log 'Building Loader, relay, and snapshot converter'
git init --quiet "$private/vhive"
GIT_LFS_SKIP_SMUDGE=1 git -C "$private/vhive" fetch --depth=1 "$vhive_repo" "$vhive_commit"
GIT_LFS_SKIP_SMUDGE=1 git -C "$private/vhive" -c advice.detachedHead=false checkout --quiet FETCH_HEAD
git -C "$private/vhive" remote add origin "$vhive_repo"
git -C "$private/vhive" lfs pull --include=bin/grpcurl --exclude='' origin
git -C "$private/vhive" apply "$here/relay-singleflight.patch"
go -C "$private/vhive" build -o "$private/relay" ./cmd/relay
go -C "$private/vhive" build -o "$private/snapshot_converter" ./cmd/snapshot_converter
go build -o "$private/loader-bin" ./cmd/loader.go
grpcurl=$private/vhive/bin/grpcurl
"$grpcurl" -version
proto_dir=$(go list -m -f '{{.Dir}}' github.com/vhive-serverless/vSwarm-proto)/proto
log 'Installing run-specific relay and image map'
candidate_worker_dir=$(remote mktemp -d /tmp/page-probe.XXXXXXXX)
[[ $candidate_worker_dir =~ ^/tmp/page-probe\.[[:alnum:]]{8}$ ]] || die 'Unexpected worker directory from mktemp'
worker_dir=$candidate_worker_dir
printf '%s:%s\n' "$WORKER" "$worker_dir" > "$out/worker-dir.txt"
jq --arg basic "$probe_image" --arg guest "$probe_guest_image" '. + {($basic): $guest}' \
    "$private/vhive/cmd/relay/image_map.json" > "$private/image_map.json"
copy_to_worker "$private/relay" "$private/image_map.json" "$here/worker.sh"
jq -n --arg image "$image" --arg revision "$vhive_commit" --arg worker "$WORKER_NODE" \
    --arg endpoint "$endpoint" --arg context "$(kubectl config current-context)" \
    --arg sync "$sync_activator" --arg pulse "$pulse_activator" --arg queue "$queue_image" \
    --arg autoscaler "$autoscaler_image" --arg probe "$probe_image" --arg probe_guest "$probe_guest_image" \
    --argjson record_warmer_working_set "$record_warmer_working_set" \
    '{image:$image,vhive_revision:$revision,worker:$worker,relay_endpoint:$endpoint,
      context:$context,record_warmer_working_set:$record_warmer_working_set,
      images:{probe:$probe,probe_guest:$probe_guest,
        synchronous:$sync,pulsenet:$pulse,queue:$queue,autoscaler:$autoscaler}}' \
    > "$out/run.json"

# Save only the fields we change, including absent ConfigMap keys as JSON null.
save_config() {
    local map=$1 changes=$2
    k get cm "$map" -o json |
        jq --argjson keys "$changes" '.data as $old | {data:($keys | with_entries(.value = $old[.key]))}' \
        > "$private/$map.json"
}
features='{"kubernetes.podspec-affinity":"enabled"}'
autoscaling='{"allow-zero-initial-scale":"true","initial-scale":"0","container-concurrency-target-percentage":"100"}'
deployment=$(jq -cn --arg queue "$queue_image" '{"queue-sidecar-image":$queue}')
save_config config-features "$features"
save_config config-autoscaler "$autoscaling"
save_config config-deployment "$deployment"
k get deploy activator -o json > "$private/activator.json"
original_autoscaler=$(k get deploy autoscaler -o json |
    jq -er '.spec.template.spec.containers[] | select(.name == "autoscaler").image')
activator_patch() {
    jq -cn --arg image "$1" --argjson env "$2" \
        '{spec:{template:{spec:{containers:[{name:"activator",image:$image,env:[$env]}]}}}}'
}
restore_knative() {
    local original env map failed=0
    original=$(jq -er '.spec.template.spec.containers[] | select(.name == "activator").image' \
        "$private/activator.json")
    env=$(jq -c '[.spec.template.spec.containers[] | select(.name == "activator").env[]? |
        select(.name == "TRAFFIC_SPLIT")][0] // {name:"TRAFFIC_SPLIT","$patch":"delete"}' \
        "$private/activator.json")
    # Replace the named env entry so a restored valueFrom and a value cannot coexist.
    k set env deploy/activator TRAFFIC_SPLIT- >/dev/null || failed=1
    if [[ $(jq -r 'has("$patch")' <<< "$env") == true ]]; then
        k set image deploy/activator "activator=$original" >/dev/null || failed=1
    else
        k patch deploy activator -p "$(activator_patch "$original" "$env")" >/dev/null || failed=1
    fi
    for map in config-features config-autoscaler config-deployment; do
        k patch cm "$map" --type merge --patch-file "$private/$map.json" >/dev/null || failed=1
    done
    k set image deploy/autoscaler "autoscaler=$original_autoscaler" >/dev/null || failed=1
    k rollout status deploy/activator --timeout=120s || failed=1
    k rollout status deploy/autoscaler --timeout=120s || failed=1
    return "$failed"
}
set_activator() {
    k set image deploy/activator "activator=$1"
    k rollout status deploy/activator --timeout=120s
}

log 'Configuring Knative for the benchmark'
cluster_config_started=true
if [[ -z $workers ]]; then
    worker_label_changed=true
    kubectl label node "$WORKER_NODE" loader-nodetype=worker --overwrite
fi
activator_account=$(jq -er '.spec.template.spec.serviceAccountName // "default"' "$private/activator.json")
kubectl create clusterrole "$id" --verb=get,list,watch --resource=nodes
kubectl create clusterrolebinding "$id" --clusterrole="$id" --serviceaccount="knative-serving:$activator_account"
k patch cm config-features --type merge -p "{\"data\":$features}"
k patch cm config-autoscaler --type merge -p "{\"data\":$autoscaling}"
k patch cm config-deployment --type merge -p "{\"data\":$deployment}"
k set image deploy/autoscaler "autoscaler=$autoscaler_image"
k rollout status deploy/autoscaler --timeout=120s
k set env deploy/activator TRAFFIC_SPLIT=1.1

# Run Loader from an isolated workspace and let this script delete its labeled services.
cp pkg/driver/deployment/knative.sh "$stage/pkg/driver/deployment/"
sed -e "/^  namespace: default$/a\  labels: {page-probe-run: $id}" \
    -e "s|^        - image: .*|        - image: $probe_image|" \
    workloads/container/page_probe.yaml > "$stage/workloads/container/page_probe.yaml"
jq -n '{"page-probe":{YamlLocation:"workloads/container/page_probe.yaml",
    PredeploymentPath:[],InvocationParams:{FunctionName:"helloworld"}}}' \
    > "$stage/workloads/container/yamls/deploy_info.json"

study() {
    local name=$1 config=${2:-$repo/config_page_probe.json} function=${3:-}
    local study_dir=$out/${4:-$name}
    local overrides=${5:-'{}'}
    log "${study_dir##*/}"
    mkdir -p "$study_dir"
    jq -e --arg name "$name" --arg function "$function" --arg prefix "$study_dir/experiment" \
        --argjson overrides "$overrides" --slurpfile base cmd/config_vswarm_rps.json '
        .Studies[] | select(.Name == $name) |
        $base[0] + .Config + {
            RpsFunction:(.Sweep[] | select(.Field == "RpsFunction") | .Values |
                if $function == "" then .[0]
                elif index($function) != null then $function
                else error("Unknown RpsFunction: " + $function) end),
            OutputPathPrefix:$prefix, ReuseDeployedFunctions:true
        } + $overrides' "$config" > "$study_dir/config.json"
    (cd "$stage" && "$private/loader-bin" --config "$study_dir/config.json" --verbosity trace) \
        2>&1 | tee "$study_dir/loader.log"
    grep -Eq 'Number of successful invocations:.*[1-9][0-9]*' "$study_dir/loader.log" ||
        die "No successful invocations in ${study_dir##*/}"
    delete_services
}

start_minio() {
    local name=$1
    mkdir "$out/$name"
    MINIO_ROOT_USER=pageprobe MINIO_ROOT_PASSWORD=$minio_password \
        "$private/minio" server "$out/$name" --address "$minio_endpoint" \
        --console-address 127.0.0.1:0 > "$out/$name.log" 2>&1 &
    minio_pid=$!
    for ((i=0; i<30; i++)); do
        kill -0 "$minio_pid" 2>/dev/null || die "MinIO failed to start. See $out/$name.log"
        if curl -fsS --max-time 2 "http://$minio_endpoint/minio/health/ready" >/dev/null 2>&1; then
            remote curl -fsS --max-time 10 "http://$minio_endpoint/minio/health/ready" >/dev/null
            mc_run alias set experiment "http://$minio_endpoint" pageprobe "$minio_password" >/dev/null
            mc_run mb experiment/snapshots
            return
        fi
        sleep 1
    done
    die "MinIO failed to become ready. See $out/$name.log"
}

start_relay() {
    local name=$1
    shift
    phase=$name
    mkdir -p "$out/$phase"
    worker start "$phase" "$id-$phase" "$endpoint" -hostIface "${HOST_IFACE:-}" "$@"
    for ((i=0; i<90; i++)); do
        if [[ -n $(remote ss -H -ltn 'sport = :8080') ]]; then return 0; fi
        remote tmux has-session -t "=$id-$phase" 2>/dev/null || break
        sleep 1
    done
    die "Relay did not start for $phase. See $WORKER:$worker_dir/$phase/relay.log"
}

wait_object() {
    local key=$1
    for ((i=0; i<120; i++)); do
        if mc_run stat "experiment/snapshots/$key" >/dev/null 2>&1; then return 0; fi
        sleep 1
    done
    die "Snapshot object missing: $key"
}

convert() {
    local dir=$1 size=$2 security=$3 workers=4
    # Serial conversion keeps concurrent alias-map uploads from overwriting
    # each other when the shared store contains both AES benchmarks.
    if $with_aes; then workers=1; fi
    mkdir "$dir"
    "$private/snapshot_converter" -minioURL "$minio_endpoint" -minioAccessKey pageprobe \
        -minioSecretKey "$minio_password" -baseDir "$dir" -chunkSize "$size" -mode "$security" \
        -workers "$workers" 2>&1 | tee "$dir/converter.log"
}

capture_aes() {
    local language=$1
    local aes_function=aes-$language-45000-45450
    local aes_manifest=yamls/aes-$language/kn-$aes_function.yaml
    local relative_aes=workloads/container/$aes_manifest

    tar -xzf workloads/container/vSwarm_deploy_metadata.tar.gz -C "$private" \
        yamls/deploy_info.json "$aes_manifest"
    mkdir -p "$stage/$(dirname "$relative_aes")"
    sed "/^  namespace: default$/a\  labels: {page-probe-run: $id}" \
        "$private/$aes_manifest" > "$stage/$relative_aes"
    jq -e --arg aes "$aes_function" --slurpfile metadata "$private/yamls/deploy_info.json" \
        '. + {($aes):($metadata[0][$aes] // error("Missing AES metadata: " + $aes))}' \
        "$stage/workloads/container/yamls/deploy_info.json" > "$private/deploy_info.json"
    mv "$private/deploy_info.json" "$stage/workloads/container/yamls/deploy_info.json"
    study prepare_snapshots config_aes.json "$aes_function" "prepare_aes_$language"
    wait_object "cold-$aes_function-0/mem_file"
}

record_aes_working_set() {
    local language=$1
    local function=aes-$language-45000-45450
    local revision=cold-$function-0
    local study_name=record_aes_$language
    local object=experiment/snapshots/$revision/working_set_pages
    local trace=$out/$study_name/working_set_pages.csv
    local worker_trace=$worker_dir/$phase/snapshots/$revision/working_set_pages
    local i

    # Schedule one cold request for revision 0 and let the relay finish its trace on VM teardown.
    study prepare_snapshots config_aes.json "$function" "$study_name" \
        '{"ExperimentDuration":1,"RpsTarget":0.01,"RpsCooldownSeconds":60}'
    for ((i=0; i<120; i++)); do
        if remote sudo -n cat "$worker_trace" > "$trace.tmp" 2>/dev/null &&
            mc_run cat "$object" 2>/dev/null | cmp -s "$trace.tmp" -; then
            mv -- "$trace.tmp" "$trace"
            return
        fi
        sleep 1
    done
    die "Working-set trace unavailable for $revision. See $out/$study_name and $out/$phase/relay.log"
}

set_activator "$sync_activator"
study container

log 'Starting a fresh MinIO snapshot store'
"${docker_cmd[@]}" pull "$minio_image"
minio_container=$("${docker_cmd[@]}" create "$minio_image")
"${docker_cmd[@]}" cp "$minio_container:/usr/bin/minio" "$private/minio"
"${docker_cmd[@]}" rm -v "$minio_container" >/dev/null
minio_container=
minio_password=$(openssl rand -hex 18)
printf 'MINIO_ARGS=%q\n' "$minio_endpoint;pageprobe;$minio_password" |
    remote bash -c 'umask 077; cat > "$1/relay.env"' _ "$worker_dir"
start_minio snapshot-store

set_activator "$pulse_activator"
start_relay prepare_snapshots -upf -ws -wsRecording -j 16 -baseSnap
study prepare_snapshots
wait_object base/mem_file
for n in {0..5}; do wait_object "cold-page-probe-$n/mem_file"; done
if $with_aes; then
    capture_aes go
    capture_aes python
fi
stop_relay

if $record_warmer_working_set; then
    start_relay record_working_sets -upf -wsRecording -j 16
    for language in go python; do record_aes_working_set "$language"; done
    stop_relay
fi

start_relay base -cacheSize 1000000 -j 16
study base
stop_relay

convert "$out/convert" 4096 full
for n in {0..5}; do wait_object "cold-page-probe-$n/recipe_file"; done
lazy=(-chunking -chunkSize 4096 -cacheSize 1000000 -lazy -upf -j 16 -security full)
start_relay aws_4k "${lazy[@]}" -ws
study aws_4k
stop_relay

log 'Restoring one snapshot six times with working-set prefetch disabled'
start_relay same_snapshot "${lazy[@]}"
name=cold-page-probe-0-$(date -u +%s)
FUNC_NAME=$name CPU_REQUEST=100m CPU_LIMITS=1000m MEMORY_REQUESTS=2048Mi \
    PANIC_WINDOW='"10.0"' PANIC_THRESHOLD='"200.0"' AUTOSCALING_METRIC='"concurrency"' \
    AUTOSCALING_TARGET='"100"' envsubst < "$stage/workloads/container/page_probe.yaml" |
    kubectl -n default create -f -
kubectl -n default wait --for=condition=Ready --timeout=90s ksvc "$name"
url=$(kubectl -n default get ksvc "$name" -o jsonpath='{.status.url}')
[[ $url == http://* ]] || die "Expected a plaintext Knative URL, got $url"
for n in {1..6}; do
    "$grpcurl" -plaintext -max-time 90 -import-path "$proto_dir/helloworld" -proto helloworld.proto \
        -d '{"name":"cache-repeat"}' "${url#http://}:80" helloworld.Greeter/SayHello |
        jq -ce --argjson restore "$n" '.message | fromjson |
            select(.page_size_bytes == 4096 and (.latency_ns | length) == 5 and .values == [118,118,118,118,118]) |
            . + {restore:$restore}' | tee -a "$out/same_snapshot/samples.jsonl"
    sleep 1
done
delete_services
stop_relay
python3 "$here/verify_repeat.py" "$out/same_snapshot" "$name"

measure_aes() {
    local language=$1
    local aes_function=aes-$language-45000-45450
    local tools=$repo/tools/snapshot_cache_reuse
    local probe_source=$out/convert/snapshots
    local aes_staged=$out/aes-$language-staged
    local aes_manifest=$stage/workloads/container/yamls/aes-$language/kn-$aes_function.yaml

    python3 "$tools/recipes.py" stage-4k --aes "$language" "$probe_source" "$aes_staged"
    if $record_warmer_working_set; then
        local recording=$out/record_aes_$language
        python3 "$tools/recipes.py" working-set --aes "$language" "$aes_staged" \
            "$recording/working_set_pages.csv" "$recording/working-set.tsv"
    fi
    python3 "$tools/run.py" --aes "$language" --staged "$aes_staged" --probe-source "$probe_source" \
        --mc-config "$private/mc" --worker "$WORKER" --endpoint "$endpoint" \
        --worker-env "$worker_dir/relay.env" --worker-bundle "$worker_dir" --host-iface "${HOST_IFACE:-}" \
        --grpcurl "$grpcurl" --aes-proto "$proto_dir/aes/aes.proto" \
        --probe-proto "$proto_dir/helloworld/helloworld.proto" \
        --probe-manifest "$stage/workloads/container/page_probe.yaml" --aes-manifest "$aes_manifest" \
        --out "$out/aes-cache-reuse/$language" --trials 3
}

if $with_aes; then
    measure_aes go
    measure_aes python
fi
log "Finished. Results in $out"
