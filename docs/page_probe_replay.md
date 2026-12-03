# Replay the Firecracker page-probe experiment

The probe measures five reads of one 4 KiB guest page. The Firecracker studies
route requests through Knative ingress, the PulseNet activator, and the worker's
vHive relay. The cache control restores the same snapshot six times through
one relay process with working-set prefetch disabled.

## Record the warmer working set at capture time

With the [cluster prerequisites](#run-on-another-cluster) in place, run the
replay with `--record-warmer-working-set` alongside `--with-aes`.

```bash
WORKER=bench@worker.example.internal WORKER_NODE=worker-01 MINIO_HOST=192.168.50.10 \
    tools/page_probe/rerun.sh --with-aes --record-warmer-working-set
```

After taking the snapshots, the replay starts a fresh recording relay with
working-set prefetch disabled. It restores revision `0` of each warmer and
invokes the configured AES workload once. vHive records the backing-file
page indices it faults during the restore and request, then attaches the
trace to the snapshot in MinIO on VM teardown. After 4 KiB conversion, the
runner maps those indices to unsalted content hashes using that warmer's
staged recipe.

| File under the run directory | Contents |
|---|---|
| `record_aes_<language>/working_set_pages.csv` | Raw vHive `pfn` trace in fault order |
| `record_aes_<language>/working-set.tsv` | Unique backing-file page indices and their content MD5s in first-fault order |
| `aes-cache-reuse/<language>/eligible-probes.txt` | Candidate MD5s confirmed by both lazy calibration restores and eligible for the paired controls |

The recording includes restore and request faults. Use the calibration list
to check which pages were fetched into the relay cache under the actual
lazy-restore settings. To use pages seen in both the recording and calibration,
intersect their content hashes. The example preserves calibration rank and
selects up to five pages for `AES_PROBE_LIST` in the [batch below](#run-100-paired-trials-and-sweep-a-page-list).

```bash
run=data/out/bench/page-probe-RUN_ID
language=go
awk -F '\t' '
    FNR == NR { if (FNR > 1) recorded[$2] = 1; next }
    $1 in recorded { print; if (++selected == 5) exit }
' \
    "$run/record_aes_$language/working-set.tsv" \
    "$run/aes-cache-reuse/$language/eligible-probes.txt" > "$run/$language-probes.txt"
```

## Configure and run a batch

Run from the Loader checkout with the [cluster prerequisites](#run-on-another-cluster).
The stock `tools/page_probe/rerun.sh --with-aes` captures and measures both AES
implementations with three paired trials each. The following edits to
`rerun.sh` and `recipes.py` make the warmer image, page list, and trial count
configurable for an experiment checkout.

### Select the cache-warming image

The Knative manifest's image reference is the relay's lookup key. Keep that
reference and point it at the Linux amd64 eStargz guest image you want to test.
The same map is used for capture, calibration, and measurement.

| Warmer | Image reference in the manifest | Default Firecracker guest image |
|---|---|---|
| Go AES | `docker.io/vhiveease/aes-go:latest` | `ghcr.io/leokondrashov/aes-go:esgz` |
| Python AES | `docker.io/vhiveease/aes-python:latest` | `ghcr.io/leokondrashov/aes-python:esgz` |

In [rerun.sh](../tools/page_probe/rerun.sh), replace the `jq` command that
writes `$private/image_map.json` with this block, before the worker copy.
The optional overrides leave omitted entries at their pinned defaults. The
copy records the complete map alongside the results.

```bash
jq --arg basic "$probe_image" --arg guest "$probe_guest_image" \
    --arg go_guest "${AES_GO_GUEST_IMAGE:-}" \
    --arg python_guest "${AES_PYTHON_GUEST_IMAGE:-}" '
    . + {($basic): $guest}
      + (if $go_guest == "" then {} else {"docker.io/vhiveease/aes-go:latest": $go_guest} end)
      + (if $python_guest == "" then {} else {"docker.io/vhiveease/aes-python:latest": $python_guest} end)
    ' "$private/vhive/cmd/relay/image_map.json" > "$private/image_map.json"
cp "$private/image_map.json" "$out/image_map.json"
```

Use an image reference that the worker and guest can pull, and use an immutable
tag or digest so a subsequent capture can use the same build. The replacement
must accept the arguments and environment from its bundled Knative manifest,
serve `aes.Aes/ShowEncryption` on port 50051, accept the 45,000-byte request,
and return `encryptionInfo` containing `ciphertext:`. To use a different
workload, update the capture manifest, metadata, and Loader study in
`capture_aes()` and the warmer revision and RPC handling in
[recipes.py](../tools/snapshot_cache_reuse/recipes.py) and
[run.py](../tools/snapshot_cache_reuse/run.py).

To run one warmer per replay, insert the following after argument parsing in
`rerun.sh`, before worker or cluster setup. In the `if $with_aes` block after
probe capture, replace the two `capture_aes` calls with
`for language in "${aes_languages[@]}"; do capture_aes "$language"; done`.
In the final `if $with_aes` block, replace the two `measure_aes` calls with
`for language in "${aes_languages[@]}"; do measure_aes "$language"; done`.
Use `for language in "${aes_languages[@]}"; do record_aes_working_set "$language"; done`
in the recording block to record only the selected warmers.

```bash
case ${AES_LANGUAGE:-both} in
    both) aes_languages=(go python) ;;
    go|python) aes_languages=("$AES_LANGUAGE") ;;
    *) die 'AES_LANGUAGE must be go, python, or both' ;;
esac
if [[ -n ${AES_PROBE_LIST:-} && ${#aes_languages[@]} -ne 1 ]]; then
    die 'Set AES_LANGUAGE to go or python when supplying a probe list'
fi
```

### Choose which guest pages to probe

A target is the unsalted 32-character content MD5 of one 4 KiB page. The
probe always reads the same guest address. `controls()` finds the marker
page's unique 16-byte recipe entry, points it at the chosen bytes, and keeps
`info_file` and `snap_file` from the captured probe. The pair-shared and
private variants read identical bytes. The paired warmer recipe uses the
pair-shared key for those bytes, and only the private probe uses the private
key. `variants/plan.json` records the content MD5, the actual chunk keys, the
zero-based probe and warmer recipe slots, and the expected first byte.

Use the first replay of each image to discover eligible targets. A qualifying
page occurs in both `calibration-{1,2}/cached-keys.txt` traces, has exactly one
slot in the staged warmer recipe, and is present in the base snapshot. The
generator excludes the zero page and checks for conflicts with the probe
recipe. Each run needs at least two eligible pages because `base-shared` uses
a different page from the pair-shared and private probes.

In `recipes.py`, add `import os` to the imports. Replace
`shared, pair_content = candidates[:2]` inside `controls()` with this block.
The selector pins the pair-shared and private probes and picks the first
remaining eligible page for the base-shared control.

```python
target_hex = os.environ.get("AES_PROBE_MD5")
if target_hex is None:
    shared, pair_content = candidates[:2]
else:
    pair_content = bytes.fromhex(target_hex)
    if pair_content not in candidates:
        raise ValueError(f"{revision}: page {target_hex} failed calibration")
    shared = next(key for key in candidates if key != pair_content)
```

The paired runner exports the eligible pages in calibration rank order to
`eligible-probes.txt` beside `variants/`.

### Run 100 paired trials and sweep a page list

In `rerun.sh`, keep the locals, `stage-4k` command, and optional working-set
mapping in `measure_aes()`.
Replace its single `run.py` invocation with the block below. The trial count
applies to each target. Each paired trial uses a fresh relay for each of the
two conditions, cold and after AES. At 100 trials, each variant produces
100 first-read samples per condition. The runner alternates the order of the
conditions. If the experiment MinIO and worker are already running, the
standalone `run.py` accepts `--trials 100` directly.

```bash
    local target target_out
    local -a targets=("")
    local -A seen_targets=()
    if [[ -n ${AES_PROBE_LIST:-} ]]; then
        mapfile -t targets < "$AES_PROBE_LIST"
        ((${#targets[@]} > 0)) || die 'Probe list is empty'
        for target in "${targets[@]}"; do
            [[ $target =~ ^[0-9a-f]{32}$ ]] || die "Invalid probe MD5: $target"
            [[ -z ${seen_targets[$target]:-} ]] || die "Duplicate probe MD5: $target"
            seen_targets[$target]=1
        done
    fi

    for target in "${targets[@]}"; do
        target_out="$out/aes-cache-reuse/$language"
        if [[ -n $target ]]; then
            target_out="$target_out/$target"
        fi
        (
            unset AES_PROBE_MD5
            if [[ -n $target ]]; then export AES_PROBE_MD5="$target"; fi
            python3 "$tools/run.py" --aes "$language" --staged "$aes_staged" --probe-source "$probe_source" \
                --mc-config "$private/mc" --worker "$WORKER" --endpoint "$endpoint" \
                --worker-env "$worker_dir/relay.env" --worker-bundle "$worker_dir" --host-iface "${HOST_IFACE:-}" \
                --grpcurl "$grpcurl" --aes-proto "$proto_dir/aes/aes.proto" \
                --probe-proto "$proto_dir/helloworld/helloworld.proto" \
                --probe-manifest "$stage/workloads/container/page_probe.yaml" --aes-manifest "$aes_manifest" \
                --out "$target_out" --trials "${AES_TRIALS:-3}"
        )
    done
```

Start with one trial to capture the new image and get its candidate list.
Set the cluster variables and substitute your published guest image below.
`OUT_DIR` must be a fresh path. With no `AES_PROBE_LIST`, selection is automatic.

```bash
export WORKER=bench@worker.example.internal
export WORKER_NODE=worker-01
export MINIO_HOST=192.168.50.10
sweep="$PWD/data/out/bench/warmer-sweep"
mkdir -p "$sweep"
go_guest=ghcr.io/your-org/aes-go:v2-esgz

AES_LANGUAGE=go AES_GO_GUEST_IMAGE="$go_guest" AES_TRIALS=1 \
    OUT_DIR="$sweep/go-v2-smoke" tools/page_probe/rerun.sh --with-aes --record-warmer-working-set
```

To run 100 pairs on one selected page, put one hash in the list. For a sweep,
put one distinct lowercase hash per line, with no header or blank lines. This
example selects the first five eligible pages. Each target reuses the capture
within the new run and repeats the two calibrations against that capture. A
hash that no longer qualifies stops the replay with a calibration error.

```bash
head -n 5 "$sweep/go-v2-smoke/aes-cache-reuse/go/eligible-probes.txt" \
    > "$sweep/go-v2-probes.txt"

AES_LANGUAGE=go AES_GO_GUEST_IMAGE="$go_guest" AES_TRIALS=100 \
    AES_PROBE_LIST="$sweep/go-v2-probes.txt" \
    OUT_DIR="$sweep/go-v2-batch" tools/page_probe/rerun.sh --with-aes
```

For an offline retargeting check against retained calibration files, run
`recipes.py controls` with `AES_PROBE_MD5` set to a hash from the list. Use a
fresh directory for the generated variants.

```bash
run="$sweep/go-v2-smoke"
replay="$run/aes-cache-reuse/go"
target=$(head -n 1 "$replay/eligible-probes.txt")
AES_PROBE_MD5="$target" python3 tools/snapshot_cache_reuse/recipes.py controls --aes go \
    "$run/convert/snapshots" "$run/aes-go-staged" "$sweep/retarget-go/variants" \
    "$replay"/calibration-{1,2}/cached-keys.txt
jq '."pair-shared", .private' "$sweep/retarget-go/variants/plan.json"
```

### Sweep several warming images

Repeat the one-trial discovery run for each image. Use `AES_LANGUAGE=python`
and `AES_PYTHON_GUEST_IMAGE` for Python builds. For a matched comparison of
the same page bytes across images, use hashes that occur in every image's
`eligible-probes.txt`. For example, `comm -12` on two sorted, deduplicated
lists gives the common hashes for two images. Per-image lists instead measure
pages from each image's own working set.

Create a tab-separated file with four fields per row and no header. Supply a
unique run label, `go` or `python`, the guest image reference, and the absolute
path to its probe list. The labels become subdirectories of the sweep output.
Here is an example after preparing both lists and publishing both images.

```bash
printf '%s\t%s\t%s\t%s\n' \
    go-v2 go "$go_guest" "$sweep/go-v2-probes.txt" \
    python-v2 python ghcr.io/your-org/aes-python:v2-esgz "$sweep/python-v2-probes.txt" \
    > "$sweep/images.tsv"

(
    set -euo pipefail
    while IFS=$'\t' read -r -u 3 label language guest probes; do
        case $language in
            go) override="AES_GO_GUEST_IMAGE=$guest" ;;
            python) override="AES_PYTHON_GUEST_IMAGE=$guest" ;;
            *) printf 'Invalid warmer runtime for %s\n' "$label" >&2; exit 1 ;;
        esac
        env "$override" AES_LANGUAGE="$language" AES_PROBE_LIST="$probes" AES_TRIALS=100 \
            OUT_DIR="$sweep/batches/$label" tools/page_probe/rerun.sh --with-aes
    done 3< "$sweep/images.tsv"
)
```

Each row captures fresh snapshots for its image and stages the warmer once.
The probes for that image share the capture and experiment object store.
Run rows and targets serially because they share the worker relay port and
cluster-wide Knative settings. The standalone paired runner retains logs and
worker phase directories until replay cleanup, so budget disk space for
`2 × trials × pages` measurement phases per image, plus two calibrations per
page. For example, five pages at 100 pairs use 1,000 measurement phases per
image. If a row fails, keep its output for diagnosis and retry it with a new
label and output directory.

Use `batches/<label>/aes-cache-reuse/<language>/<md5>/summary.json` for first-read
medians and sample counts and `samples.jsonl` for individual replies.
`latency_ns[0]` is the first read. Compare `pair-shared` with `private` for the
same hash and check `cached_before_probe` and `relay_hits`. Save the image
map and `variants/plan.json` with the timing results.

## Retarget the saved Go/Python matrix

The [100-trial matrix runner](../data/out/bench/aes-page-probe-matrix-100-20261202/run.sh)
loads prebuilt `go.recipe`, `python.recipe`, and their `*-copy.recipe`
controls. The `prepare` commands in the earlier
[Go/Python generator](../data/out/bench/aes-page-probe-matrix-20261130/matrix.py)
and [Python-only generator](../data/out/bench/aes-page-probe-python-only-20261130/matrix.py)
reproduce the December Go and Python files, respectively. Each reads the
retained probe recipe, finds its marker key, and writes a copy with one key
replaced by the chosen page's content MD5. In the retained files, that is
zero-based slot `59490` at byte offset `951840`. The generators' `key = min(eligible, ...)`
line selects the page. To pin one there, assign its content MD5 to `key` and
check that it is in `eligible` before writing the files.

For the 100-trial runner, use a fresh sibling output directory with the run
scripts and inputs. Choose a key in the target warmer's `warmed-keys.txt`
and check that it is absent from the other warmer's cache. In the selected
runtime's recipe, replace the previous measured key from `plan.json` at its
single 16-byte slot with the new key. The copy control should use a fresh
alias at that same slot and store the exact 4 KiB page in `<runtime>-copy.chunk`.
Update `key`, `content_md5`, `first_byte`, and the recorded `snapshot_slots`
in both plan entries to match the generated files, then run the copied
`run.sh` to start a fresh matrix.

## Run on another cluster

Start with a dedicated Linux amd64 Kubernetes cluster running a compatible
Knative Serving and ingress setup, and one vHive Firecracker worker. The script
installs the experiment-specific artifacts on top of that infrastructure. The
worker needs KVM, firecracker-containerd with the vHive `proxy` snapshotter,
the host stargz/demux services, and the stock guest squashfs with its stargz
service. The repository's
[vHive worker setup](../scripts/setup/create_multinode.sh) points to the
`scripts/setup_pulsenet.sh` bootstrap in vHive. Keep relay port 8080 free on the
worker. The script sets the worker's `loader-nodetype` label if needed and
requires it to be the sole node labeled `worker` or `singlenode`. Use one run
at a time because the activator and queue-proxy settings are cluster-wide.

Run from this Loader checkout on a Linux amd64 host. Install Go 1.23 or later,
Docker (to fetch MinIO), Git LFS, `kubectl`, `kn`, `mc` (the MinIO client), `jq`, `envsubst`,
Python 3, OpenSSL, curl, and SSH clients. The current kubeconfig needs access
to create temporary RBAC, label the worker, change Knative configuration, and
manage Knative services in `default`. The Loader host must resolve and reach
plain HTTP Knative service URLs on port 80. It must accept MinIO connections on
a private IP reachable from the worker. The worker needs batch-mode SSH,
passwordless sudo, and tmux. Both probe tags must allow anonymous HTTPS pulls
from Knative, the worker, and its Firecracker guests.

```bash
WORKER=bench@worker.example.internal \
WORKER_NODE=worker-01 \
MINIO_HOST=192.168.50.10 \
tools/page_probe/rerun.sh
```

Use `--with-aes` to also capture Go and Python AES snapshots in the same
MinIO bucket as the probe. The runner captures all snapshots before
measurement, then calibrates and runs paired trials for Go followed by
Python. Each benchmark needs two distinct qualifying pages.

Knative uses `ghcr.io/hyscale-lab/page-probe:latest` for the container baseline.
The relay maps that reference to `ghcr.io/hyscale-lab/page-probe:esgz` for
Firecracker. These images are pulled over HTTPS using the stock guest rootfs.
The script builds Loader, the patched relay, and the snapshot converter. It
stages a run-specific relay image map and Loader metadata, then starts an
isolated MinIO server. The initial capture phase records all requested
workloads. Each subsequent relay phase uses a fresh worker snapshot
directory. Cleanup restores Knative settings and deletes the run's services.

| Stage | Measurement or artifact |
|---|---|
| `container` | Container baseline through the synchronous activator |
| `prepare_snapshots` | Base snapshot and `cold-page-probe-0` through `cold-page-probe-5` |
| `prepare_aes_go`, `prepare_aes_python` | Optional AES capture studies using the same capture relay |
| `record_working_sets`, `record_aes_go`, `record_aes_python` | Optional recording relay logs, AES recording studies, raw PFNs, and mapped 4 KiB hashes |
| `base` | Restore the original snapshots through PulseNet |
| `convert` | Convert the dedicated store to full-mode 4 KiB recipes |
| `aws_4k` | Lazy 4 KiB restores with working-set prefetch enabled |
| `same_snapshot` | Six serial restores with working-set prefetch disabled |
| `aes-cache-reuse/go`, `aes-cache-reuse/python` | Optional paired cold and AES-warmed cache trials |

The default output is `data/out/bench/page-probe-<run-id>/`. It retains the
MinIO data and conversion directories for inspection, so allow several
gigabytes of free disk space on both hosts. Each Loader study records its
effective config and trace-level gRPC replies in `loader.log`. Relay phases
record `relay.log` and any `hit_rates.csv` produced at shutdown. The
same-snapshot control writes the raw `samples.jsonl` and a `summary.json` after
verifying one remote snapshot download, five local reuses, six distinct VMs,
zero prefetched pages, and five hits for the measured page's cache key. The
optional AES output also includes a `variants/plan.json` and per-phase access
traces for each implementation. If cleanup fails, `worker-dir.txt` identifies
where to find the worker logs.

Run `tools/page_probe/rerun.sh --help` for overrides. The activator, queue-proxy,
and autoscaler images default to the tags used in the recorded experiment.
The PulseNet image must discover the selected worker's Kubernetes InternalIP
and route to relay port 8080.

## Source and image publishing

| Destination | Artifacts |
|---|---|
| GitHub | The Loader checkout with this script, the probe build context, study configs, workload manifest, Loader trace logging change, the AES tools, and the vHive relay patch. The runner applies the patch to the pinned vHive commit. |
| GHCR | `ghcr.io/hyscale-lab/page-probe:latest` from `tools/page_probe/image/Dockerfile` and its eStargz variant `ghcr.io/hyscale-lab/page-probe:esgz` from `ctr-remote images optimize --oci`. Both tags use the same Linux amd64 probe binary. |
| Target cluster | The relay installation and image map, Knative config, dedicated MinIO store, snapshots, and generated Loader metadata. The runner generates these using that cluster's addresses. |

For a mirror, set `PROBE_IMAGE_REPO` to the HTTPS repository name and provide
the same `:latest` and `:esgz` tags.

## Read and verify the measurements

The probe fills an anonymous, page-aligned mapping before snapshotting, then makes the page read-only. `SayHello` times five individual reads of the first byte using the guest's Go monotonic clock. The reply's `message` field contains JSON with `page_size_bytes`, `latency_ns`, and `values`. `latency_ns[0]` is the first access after restoring that guest. The next four entries measure repeat reads of the same byte while its page is resident. These timings include timer and read overhead within the guest. Loader's request timing and the activator's `function-delay` trailer provide separate end-to-end and routing measurements.

Set `out` to the new run’s `same_snapshot/` directory. For the direct cache control, list the first access from each stored reply and compute the median and range over restores 2–6.

```bash
jq -r '[.restore, .latency_ns[0], (.latency_ns[1:] | join(","))] | @tsv' "$out/samples.jsonl"
grep -E 'Using (remote )?snapshot for rev|created VM with ID|Pre-inserting working set' "$out/relay.log"
grep '^b9640ea1a4a9f385de82ff2d8810490f,' "$out/hit_rates.csv"
```

For trace-mode Loader studies, the same JSON is in each `vSwarm gRPC reply` log line. Set `log_file` to the study's `loader.log` before running this extraction.

```bash
python3 - "$log_file" <<'PY'
import json
import re
import statistics
import sys

first_reads = []
with open(sys.argv[1]) as log:
    for line in log:
        if 'msg="vSwarm gRPC reply"' not in line:
            continue
        field = re.search(r' response=("(?:[^"\\]|\\.)*")', line)
        sample = json.loads(json.loads(field[1]))
        assert sample["page_size_bytes"] == 4096 and len(sample["latency_ns"]) == 5
        first_reads.append(sample["latency_ns"][0])
print(f"n={len(first_reads)} median={statistics.median(first_reads)} ns "
      f"range={min(first_reads)}–{max(first_reads)} ns")
PY
```

The first cache-test call downloaded `cold-page-probe-0`. The next five reused its local snapshot metadata and restored distinct VMs. The relay logged zero prefetched pages each time. For the retained snapshot, the probe chunk appears once in the recipe. Its full-security key is `MD5(MD5(page bytes) || "cold-page-probe-0")`, using the inner digest as raw bytes. The page bytes are the text `vHive lazy restore probe` repeated and truncated to 4,096 bytes. The matching cache counter recorded five hits. A fresh VM still faults the page in, and the worker can serve that fault from its cached chunk after the first restore.

The recorded cold first read was **13.14 ms**. The following five first reads ranged from **176 to 306 µs**, with a median of **198 µs**. The earlier **3.72 ms** median came from a separate control using six different snapshots. Compare cache reuse using the same-snapshot run.

- [Same-snapshot timings and VM IDs](../data/out/bench/Nov_23_0618/aws_4k_repeat_021538/restore_timings.csv)
- [Same-snapshot relay log](../data/out/bench/Nov_23_0618/aws_4k_repeat_021538/relay_3.log)
- [Same-snapshot worker cache counters](../data/out/bench/Nov_23_0618/aws_4k_repeat_021538/hit_rates_3.csv)
- [All guest samples](../data/out/bench/Nov_23_0618/page_probe_access_latencies.csv) and [study summaries](../data/out/bench/Nov_23_0618/page_probe_summary.json)

## Measure cross-function reuse after AES

This experiment pairs both `aes-go-45000-45450` and `aes-python-45000-45450`
with the page-probe function. The converter stores 4 KiB chunks under content
hashes. The runner stages an unsalted recipe for each AES implementation using
those existing chunks. Calibration restores each AES snapshot twice with fresh
relay caches and runs a 45,000-byte encryption request each time. For each
implementation the runner selects two distinct nonzero pages that AES fetched
early in both restores. Both
pages occur in the retained Firecracker base snapshot, and each occurs at one
offset in the AES snapshot.

Each probe variant restores the same probe VM snapshot and times five reads at
the same guest address. A single recipe entry puts the selected bytes at that
address. The variants model three sharing scopes.

| Probe | Chunk key used at the measured address |
|---|---|
| Base shared | The content key of the first selected page, also used by AES |
| AES–probe pair shared | A synthetic key for the second selected page, used by AES at that page's original offset and by this probe |
| Private | A separate key for the same bytes as the pair-shared page, used only by this probe |

The pair and private probes use identical bytes so the comparison varies cache
visibility alone. The AES guest sees its original memory bytes. The probe
recipe keeps the template's other page keys, which isolates the measured page
from incidental sharing with AES. The relay runs with 4 KiB lazy loading and
working-set prefetch disabled. These recipe-level controls isolate the latency effect of each cache-key
relationship.

### Paired trial output

Each trial runs two fresh relay processes. One serves the three probes from
an initially empty relay cache. The other serves AES first and then the same
three probes, serially, from fresh VMs. The runner verifies target cache
presence before each probe and checks the exact key's hit counter after
each phase. The object store and Linux filesystem caches can carry state
across phases, so the runner alternates which phase goes first.

Use `summary.json` in each of `aes-cache-reuse/go/` and `aes-cache-reuse/python/`
for per-condition first-read median and range. The same directories contain
`samples.jsonl` with individual first reads, repeat reads, and full RPC times.
With three trials, the ranges describe the observed variation. For standalone
AES tooling, use `--aes go` or `--aes python`.
