# Benchmark vHive snapshot-cache performance

The Go runner captures functions once and measures them repeatedly on a Firecracker worker. Its two stages share a persistent MinIO `snapshots` bucket. A catalog describes each function's ordinary image, VM-compatible eStargz image, gRPC method, and request. The runner sends those requests directly to the vHive relay. Guest page-read time and client RPC time are separate measurements.

## Set up

Build the command from the Loader root with `go build -o /tmp/page_probe ./tools/page_probe`. The Linux amd64 controller needs SSH, scp, MinIO Client (`mc`), grpcurl, and the vHive relay binary. Preparation also needs vHive's snapshot converter. For the relay, use vHive revision `c46bafa541a48b0b0f5934e03d8ea9b3ba5d8ad2` with the [relay patch](../tools/page_probe/relay-singleflight.patch) and build with `go build -o relay ./cmd/relay`. For lazy conversion, build `go build -o snapshot_converter ./cmd/snapshot_converter` from a vHive checkout that supports the converter’s `-lazy` flag, such as `3ab3250d`.

Use a dedicated vHive worker with Firecracker/containerd, the proxy snapshotter, KVM, tmux, noninteractive sudo, and an unused relay port. Both the worker and the controller need access to the MinIO endpoint. Keep the prepared store and the worker's backing container snapshots available across runs.

```bash
export WORKER=bench@worker.example.internal
export RELAY_ENDPOINT=192.168.50.11:18081
export GRPCURL=/path/to/vhive/bin/grpcurl
export RELAY_BIN=/path/to/relay
export CONVERTER_BIN=/path/to/snapshot_converter
export VSWARM_PROTO="$(go list -m -f '{{.Dir}}' github.com/vhive-serverless/vSwarm-proto)/proto"
```

The three binary overrides default to `grpcurl`, `relay`, and `snapshot_converter` on PATH. Set `HOST_IFACE` if the worker needs an explicit network interface.

### MinIO starts automatically

With the worker and binary settings above, go straight to **Prepare once**. The runner starts MinIO on the controller, generates credentials for the command, and checks connectivity from both the controller and the worker. It stops its server when the command finishes. Snapshot data persists under `<prepare-output>/store/`. Later `run` and `sweep` commands reopen that directory using the saved `catalog.json`. Keep the store alongside the prepared catalog.

The runner uses `MINIO_BIN` if set, then looks for `minio` on PATH. If neither is available, it extracts the Linux amd64 server from `docker.io/pgsty/minio@sha256:b6bfe7239bfc83fb90d31612d9704d86039dd714f7904b3f1ad68f211e602372`, verifies its SHA-256, and caches the binary under the user cache directory. This fallback needs Docker access, either directly or through `sudo -n docker`. The controller still needs the `mc` client on PATH.

| Situation | What to set |
|---|---|
| Fresh preparation with automatic MinIO | Leave `MINIO_ENDPOINT` unset and run `prepare`. |
| Later measurements | Pass `-config <prepare-output>/catalog.json`. |
| Existing local MinIO data directory, including older catalogs | Pass `-store-dir /path/to/store` to `run` or `sweep`. This explicitly selects managed MinIO even if external credentials are exported. The existing server must be stopped before opening its data directory. |
| Worker network requires a fixed API port | Set `MINIO_LISTEN` to a worker-reachable controller address, e.g. `10.0.1.2:19177`. The default uses the controller interface facing the relay and a free port. See `<command-output>/minio.log` for server logs. |
| Already running a dedicated MinIO service | Export `MINIO_ENDPOINT=host:port`, `MINIO_ACCESS_KEY`, and `MINIO_SECRET_KEY` and omit `-store-dir`. These commands use the external service. |

### Run a sweep on this controller now

The live preparation test saved a page-read snapshot and a catalog that points to its local MinIO store. The following runs one cold and one warmed measurement with that snapshot.

```bash
cd /users/lkondras/loader
unset MINIO_ENDPOINT
export WORKER=10.0.1.3 RELAY_ENDPOINT=10.0.1.3:18087
export RELAY_BIN=/tmp/page-probe-relay-check GRPCURL="$HOME/vhive/bin/grpcurl"
catalog=data/out/bench/managed-minio-j2P5rEuS/prepared/catalog.json
work=$(mktemp -d data/out/bench/page-sweep-XXXXXXXX)

go run ./tools/page_probe sweep -config "$catalog" \
    -pages 269708720e9907be0471d693de163315 -trials 1 -out "$work/results"
```

For the older page-read catalog on this controller, use the same worker settings and point the tool at its existing MinIO data directory.

```bash
replay=data/out/bench/page-probe-reproduction-9ISADvQf
work=$(mktemp -d data/out/bench/legacy-sweep-XXXXXXXX)
go run ./tools/page_probe sweep -config "$replay/prepared/catalog.json" \
    -store-dir "$replay/preparation-store" -pages 269708720e9907be0471d693de163315 \
    -trials 1 -out "$work/results"
```

## Prepare once

```bash
/tmp/page_probe prepare -config tools/page_probe/examples/page-read.json -out data/out/bench/prepared-pages
```

Preparation starts with an empty dedicated bucket. It invokes every catalog entry to capture a VM, starts a new relay to restore each function and record its working set, then converts the snapshots into 4 KiB content-addressed recipes. With a compatible converter, `prepare` passes `-lazy` to skip rebuilding the full function memory file after chunking. With older binaries it announces eager conversion. Progress goes to `converter.log`. It maps each backed PFN to its hash in the revision’s recipe, preserving trace order and duplicates. It writes the hashes only to `working-sets/<name>.csv` and keeps the recorded trace in `working-sets/<name>.pfn.csv`. It saves the resolved catalog (including request bodies) as `catalog.json`. Keep the protocol files at their resolved paths. Each command uses a new output directory.

Copy [the example catalog](../tools/page_probe/examples/page-read.json) and add entries under `functions` for more images or probe services.

| Field | Meaning |
|---|---|
| `name` | Unique label used in selections and output paths |
| `image`, `stargz` | Complete ordinary and VM image references, with independently chosen repositories, tags or digests |
| `revision` | Snapshot ID, defaults to `cold-<name>-0`. Supply the existing ID for a retained snapshot |
| `proto`, `method` | Local protobuf file and fully qualified unary RPC |
| `request`, `request_file` | Inline JSON or path to a JSON request. Defaults to an empty object |
| `env`, `args`, `port` | Guest environment entries, arguments and service port (default 50051) |
| `timing_field` | Optional reply field containing the guest measurement as an object or JSON string |
| `chunk_key`, `first_byte` | Optional known benchmark chunk to check for residency and optional expected byte for guest reply validation |

Paths can use environment variables and are resolved relative to the input catalog. A regular function can serve as either a warmer or a measured workload using only its RPC latency. An instrumented probe reports `page_size_bytes`, `latency_ns`, and `values`. The supplied probe times five byte reads at the same guest address.

## Choose the probe and the pages to measure

Use `sweep` when the question is “how long does this probe take to read each of these 4 KiB pages?” Choose the prepared guest once with `-base` and change `-pages` between runs. Use `run -warmers … -probes …` when the question is “what happens when one prepared function runs before another?” Both flags on `run` take **catalog names**.

### Choose the base probe

The catalog from **Prepare once** contains a single instrumented guest, `page-read`, so `sweep` selects it automatically. For a larger catalog, list the entries that return guest timings and pass the desired name as `-base`.

```bash
catalog=data/out/bench/prepared-pages/catalog.json
jq -r '.functions[] | select(.timing_field != null and .timing_field != "") | [.name, .revision] | @tsv' "$catalog"
```

The stock probe times a read at a fixed guest address. Its marker identifies that address's slot in the base recipe and must occur exactly once. For a custom or salted marker, configure the measured marker's `chunk_key` once in the base entry. The pages you want to substitute at that slot belong in `-pages`.

### Choose the page inputs

| Pages you have | Example argument | Where the runner gets the bytes |
|---|---|---|
| One page from the prepared store | `-pages 269708720e9907be0471d693de163315` | Looks up the content MD5 in MinIO. This example is the marker page from the stock `page-read` preparation. |
| New page contents on disk | `-pages ./fixtures/q.bin` | Reads exactly 4096 bytes from the local file and computes its MD5. |
| A short mix of both | `-pages '269708720e9907be0471d693de163315,./fixtures/q.bin'` | Measures each entry in order. Inline paths are relative to the current directory. |
| A repeatable or longer list | `-pages @fixtures/pages.txt` | Reads one hash or path per line. Paths inside the list are relative to the list file. |

For a first sweep, compare the stock marker with a new page filled with the byte `Q`. This example creates both the local fixture and the list file. It works with the catalog from **Prepare once**.

```bash
catalog=data/out/bench/prepared-pages/catalog.json
work=$(mktemp -d data/out/bench/page-choice-XXXXXXXX)
head -c 4096 /dev/zero | tr '\000' Q > "$work/q.bin"
printf '%s\n' '269708720e9907be0471d693de163315' 'q.bin' > "$work/pages.txt"

/tmp/page_probe sweep -config "$catalog" -base page-read \
    -pages "@$work/pages.txt" -trials 3 -out "$work/results"
```

This gives six measurements per page, three cold and three warm. To try another page, add its store MD5 or its 4096-byte file path to the list and rerun with a fresh `-out` directory. Include each distinct page once and use `-trials` for repetitions.

To run prepared functions before the probe, pass their catalog names with `-warmers name1,name2`. Each trial measures each page once cold and once after each named warmer, on a fresh relay for each condition. Results are labeled `cold`, `warm-name1`, and `warm-name2`. A named warmer can miss the page. The probe uses the original chunk key when a selected warmer’s recipe contains the page, so a warmer that reads it can populate the cache.

### Find the result for a chosen page

`sweep.json` maps each input to its content MD5, which is also its results directory name. For example, to read the cold and warm first-read medians for `q.bin` in microseconds, run

```bash
out="$work/results"
jq -r '.pages[] | [.source, .md5] | @tsv' "$out/sweep.json"
page=$(jq -er '.pages[] | select(.source == "q.bin") | .md5' "$out/sweep.json")
jq -r --arg page "$page" '.[$page] | to_entries[] |
    [.key, (.value.first_median_ns / 1000), .value.verified_hits, .value.n] | @tsv' \
    "$out/$page/summary.json"
```

The columns are condition, median first guest read in µs, verified hits, and trial count. The cold phase starts a fresh relay. With `-warmers` omitted, the warm phase first invokes the same fixture on a fresh relay, then restores another VM for the timed read. In this default mode, the sweep patches one copy of the recipe and reuses a run-specific cache key for the measured slot, replacing its backing bytes between fixtures.

To aggregate all pages into a hit-rate CSV, run from the Loader root:

```bash
jq -nr -f tools/page_probe/hit_rates.jq "$out"/*/samples.jsonl > "$out/hit_rates.csv"
```

The [aggregation program](../tools/page_probe/hit_rates.jq) uses each page directory's hash as the row index, with `cold` first and all observed warmer conditions in subsequent columns. Each rate is hits / (hits + misses), from `cached_before_probe` (`true` = hit, `false` = miss), expressed from 0 to 1. Unknown residency is excluded; missing conditions or conditions with no known residency produce blank cells. For files named `samples.json`, change the glob accordingly; both JSON arrays and JSONL are supported.

## Run the matrix

```bash
/tmp/page_probe run -config data/out/bench/prepared-pages/catalog.json \
    -warmers page-read -probes page-read -trials 5 -out data/out/bench/page-read-5
```

For a larger catalog, use selections such as `-warmers backend-v1,backend-v2 -probes page-a,page-b,page-c -trials 20`. Both selections default to all functions. Each warmer–probe pair gets cold and warmed measurements. A fresh relay starts with an empty local cache. The warmed condition invokes the warmer before the probe. Both conditions restore fresh VMs with working-set prefetch disabled. Trial order alternates to reduce bias from persistent host and object-store caches.

By default each probe gets its own pair of relays. Use `-group-probes` to measure the listed probes serially in the same relay per condition, as in the November experiment. Later probes can then reuse chunks fetched by earlier probes.

Each warmer directory contains `samples.jsonl`, `summary.json`, and phase directories with raw replies, relay logs, and hit counters. The summary gives the first-read median and range, the median of subsequent reads, and the number of probes whose configured key was resident before invocation. For ordinary RPCs it reports the client median. Relay counters cover the whole phase. When a chunk key is supplied, the sample's counters refer to that key. Recompute a summary with `/tmp/page_probe summarize path/to/samples.jsonl`.

## Replay the November 24 reference

The retained run is under `data/out/bench/aes_page_cache_reuse_20261124T032344Z`. It used a 45,000-byte encryption request and three prepared probe revisions with controlled sharing. The pair-shared and private pages have identical bytes and distinct cache keys. The following command launches MinIO against the retained copy of the snapshot store on this controller and uses its worker backing snapshots. The recorded run directory alone contains only the changed recipes and two added chunks.

```bash
ref=data/out/bench/aes_page_cache_reuse_20261124T032344Z
export BENCH_REQUEST="$(mktemp)"
jq -n '{plaintextMessage: ("a" * 45000)}' > "$BENCH_REQUEST"
/tmp/page_probe run -config tools/page_probe/examples/retained-20261124.json \
    -store-dir data/out/bench/page-probe-reproduction-9ISADvQf/store \
    -warmers warmer -probes base-shared,pair-shared,private -group-probes -trials 3 \
    -out data/out/bench/november-replay
/tmp/page_probe summarize "$ref/samples.jsonl" | jq -e --slurpfile old "$ref/summary.json" '. == $old[0]'
```

For the historical Loader container baseline, Knative configuration, and six-restore control, read the original notes with `git show a79a0eb:docs/page_probe_replay.md`.

### December 3 replay

Median first guest read in milliseconds across three paired live trials on the original worker, using a copy of the retained store. All nine cold probes missed. Each probe's guest reply and relay counter were checked against its recorded sample.

| Probe | Reference cold | Reference warm | Replay cold | Replay warm | Replay warm hits |
|---|---:|---:|---:|---:|---:|
| base-shared | 3.887 | 0.290 | 3.540 | 0.291 | 3/3 |
| pair-shared | 3.706 | 0.194 | 3.515 | 0.217 | 3/3 |
| private | 3.732 | 3.616 | 3.323 | 3.473 | 0/3 |

[Replay summary](../data/out/bench/page-probe-reproduction-9ISADvQf/replay/warmer/summary.json) · [Raw samples](../data/out/bench/page-probe-reproduction-9ISADvQf/replay/warmer/samples.jsonl)
