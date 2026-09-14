# memcached_loader

A memcached CPU stress test for the k8s cluster, meant to be run while a
separate, out-of-scope service is pushed into a CPU spike, so you can
observe the effect on memcached's tail latency.

## Layout

- `loadgen/` — a small Go client implementing an open-loop, Caladan/
  mutilate-style load generator (see "Methodology" below). This is the
  only custom-built image: there's no off-the-shelf tool that does this
  open-loop, continuously-reporting methodology out of the box.
- `k8s/` — manifests: namespace, memcached `Deployment`+`Service` (using
  the official `memcached` image directly, no custom server image
  needed) pinned to the `loader-nodetype=worker` node, and a
  `Deployment` for the load generator scheduled away from that node.

## Methodology

The goal isn't just "generate QPS" — it's to reproduce the kind of
experiment Caladan's evaluation runs: an open-loop client that keeps
measuring tail latency continuously, so that when something else on the
box steals cycles mid-run, the effect shows up as a visible spike in the
latency time series rather than getting smoothed into a single average.

- **Open-loop-ish generation.** Each of the loadgen's TCP connections
  schedules its *next* request at an independently-drawn Poisson
  arrival time (`rand.ExpFloat64()`), computed cumulatively from a
  fixed start, not "sleep after the previous response arrives". This
  means a server-side slowdown shows up as growing latency instead of
  being absorbed by the client (the coordinated-omission problem with
  naive closed-loop benchmarking).
  - Caveat: each connection is still synchronous (one outstanding
    request at a time), so a single connection degrades to closed-loop
    behavior if the server falls far enough behind on that connection's
    own schedule. This is the same tradeoff mutilate makes. Mitigate it
    by using enough connections that each one's own target rate
    (`rate / conns`) is comfortably below what a single connection could
    achieve alone — spread the aggregate rate over more connections
    and more loadgen pods rather than pushing very high per-connection
    rates.
- **Latency measured against intended send time.** Latency is
  `completion_time - scheduled_send_time`, not
  `completion_time - actual_send_time`, so any queuing delay is
  attributed correctly.
- **Continuous percentile reporting.** Every `-report-interval` (default
  1s), the loadgen prints a CSV line with achieved QPS and p50/p99/p99.9
  latency for that window, for the entire run — not just a final
  summary. Trigger your interference spike partway through a run and
  watch the p99/p99.9 columns.
- **CPU-bound, not memory-bound, workload.** Memory throughput is
  explicitly out of scope here, so the workload uses small keys/values
  (64 bytes by default) and a mostly-GET mix (90/10 by default). The
  cost per operation is dominated by hashing, locking and the
  network/syscall path — not by copying large payloads — which is what
  makes it possible to pin memcached's CPU usage rather than its memory
  bandwidth.

## Sizing for >15 sustained cores

The worker node (`loader-nodetype=worker`) has 20 allocatable cores.
`k8s/memcached.yaml` runs memcached with `-t 16` (16 libevent worker
threads, each pinning roughly one core when saturated) and reserves 18
cores (`requests.cpu == limits.cpu == "18"`, Guaranteed QoS) so the
scheduler won't throttle it below the thread count, leaving ~2 cores of
headroom on the node for kube-proxy/flannel/node-exporter daemonsets.

There is no universal "ops/sec per core" constant for memcached — it
depends on the node's NIC/virtualization overhead. `k8s/loadgen.yaml`
starts at 4 loadgen pods × 750k ops/sec (3M ops/sec aggregate) as a
starting point. After deploying:

1. Check actual core usage on the server, e.g. `kubectl top pod -n
   memcached-loader` (needs metrics-server) or `mpstat -P ALL 1` /
   `htop` on `node-002` directly.
2. If usage is below ~15 cores, increase `-rate` and/or `-conns` in
   `k8s/loadgen.yaml`, or add more loadgen replicas, then
   `kubectl apply -f k8s/loadgen.yaml` again.
3. If the loadgen pods themselves are CPU-starved (check `kubectl top
   pod` for the loadgen pods), raise their `resources.requests.cpu` or
   add replicas rather than raising `-rate` further on the same pods.

## Running an experiment

```sh
# Build and push the loadgen image (defaults to
# docker.io/lkondras/memcached-loader-gen; override IMAGE_REPO= if you
# use a different registry/namespace). memcached itself uses the
# official image and needs no build step.
make push

# Deploy namespace + memcached + loadgen.
make deploy

# Watch the latency time series from all loadgen pods.
make logs
# or: ./k8s/watch-latency.sh
```

While `make logs` is running, trigger the CPU spike in the other
(out-of-scope) service. Watch the `p99_us`/`p999_us` columns around that
time window for the tail latency spike; `qps` tells you whether the
server also lost throughput or just got slower.

Tear down with:

```sh
make undeploy
```

## Running the loadgen locally (no image build)

`loadgen/` is a dependency-free Go module (stdlib only), so you can run it
directly with `go run` against any reachable memcached instance — no need
to build/push the Docker image just to try it out:

```sh
cd loadgen
go run . -addr=<host>:11211 [flags...]

# e.g. quick smoke test against a port-forwarded in-cluster memcached
kubectl port-forward -n memcached-loader svc/memcached 11211:11211 &
go run . -addr=localhost:11211 -duration=5s -warmup=false
```

See "Tuning knobs" below for the available flags.

## Tuning knobs (loadgen flags)

| Flag               | Default | Notes                                                          |
|--------------------|---------|-----------------------------------------------------------------|
| `-addr`             | `memcached:11211` | Server address                                        |
| `-conns`            | `64`    | TCP connections (independent Poisson streams) per pod           |
| `-rate`             | `200000`| Aggregate target ops/sec for this pod                           |
| `-get-ratio`        | `0.9`   | Fraction of requests that are GET vs SET                        |
| `-keyspace`         | `100000`| Distinct keys in the working set                                |
| `-value-size`       | `64`    | Value size in bytes — kept small; memory throughput is out of scope |
| `-report-interval`  | `1s`    | How often a CSV latency/throughput line is printed               |
| `-sample-rate`      | `0.02`  | Fraction of requests whose latency is recorded for percentiles  |
| `-duration`         | `0`     | Auto-stop after this long (0 = run until SIGINT/SIGTERM)         |
| `-warmup`           | `true`  | Pre-populate the keyspace with SET before the measured phase     |
