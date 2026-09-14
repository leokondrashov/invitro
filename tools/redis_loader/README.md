# redis_loader

A constant-rate `memtier_benchmark` load generator for Redis, plus a k8s
deployment that adds Prometheus observability via
[`prometheus-community/prometheus-redis-exporter`](https://github.com/prometheus-community/helm-charts/tree/main/charts/prometheus-redis-exporter).
The goal is simple: hold Redis at a fixed offered request rate and watch
latency over the lifetime of the run -- useful as a baseline, or as the
"victim" side of your own interference experiments (this tool doesn't run
any interferer itself; point it at a Redis instance that's already sharing
resources with whatever else you're running).

## Continuous vs windowed runs (`MODE`)

`memtier_benchmark` has no built-in per-interval JSON export -- a single
invocation only reports one aggregate summary for the whole run. There are
two ways `run_memtier_benchmark.sh` can still give you latency *over time*:

- **`MODE=continuous` (default).** One uninterrupted `memtier_benchmark`
  process runs for the entire `TEST_DURATION` -- one set of connections, no
  restarts, so the offered load has no gaps. It only produces a single
  aggregate JSON/CSV row, though (memtier can't report mid-run stats), so
  the actual *time series* comes from the redis-exporter/Prometheus metrics
  set up by `k8s/deploy.sh` (see below) instead of from this script's own
  output.
- **`MODE=windowed`.** Splits `TEST_DURATION` into consecutive fixed-length
  windows (default 10s), each a *separate* memtier process with its own
  `--json-out-file`, stitched by `parse_results.py` into `timeseries.csv`.
  Use this if you have no Prometheus to read from. Be aware each window
  restart (new connections, stats flush, process exit/spawn) costs ~1-2s of
  dead time where no load is offered at all -- the window cadence will run
  longer than `WINDOW` and drift over the course of the run, it is not
  gap-free the way `continuous` is.

Either way, the *offered* rate is held constant: `TOTAL_RATE` (an aggregate
ops/sec target) is divided evenly across `THREADS * CLIENTS_PER_THREAD`
clients and passed to memtier's per-client `--rate-limit`, so the target
doesn't change over the run (only what Redis *achieves*, and the latency it
delivers, does).

## Open loop vs closed loop (`PIPELINE`)

Whether a connection can send its next request without waiting for the
previous one to finish is controlled by `--pipeline` (env `PIPELINE`,
default `1`). At `PIPELINE=1` each connection is fully synchronous: if
Redis slows down, that connection just stalls until its response arrives,
the achieved rate quietly drops below `--rate-limit`, and the stall time is
invisible in the reported latency -- a classic closed-loop / coordinated
omission artifact that under-reports tail latency exactly when you'd most
want to see it (e.g. during a co-located interference spike).

Raising `PIPELINE` lets a connection queue further requests independent of
how fast prior ones are being answered, closer to true open-loop arrival.
It changes what "latency" measures, though (a pipelined request's latency
includes queueing behind the others sent just ahead of it on the same
connection), so treat `PIPELINE=1` and `PIPELINE>1` runs as different
experiments, not directly comparable numbers.

## Saturating Redis's CPU (`k8s/memtier-job-saturate.yaml`)

Redis executes commands on a single thread, and a GET/SET on data already
sitting in the socket buffer is essentially a memcpy -- cheap. A workload
with a large `DATA_SIZE` (say 100KB) tends to be network-bandwidth-bound
long before Redis's CPU is anywhere near saturated (measured: ~0.2-1 core
used out of several available, throughput capped by the pod's network
path, not compute). To actually load Redis's CPU -- e.g. to measure how a
co-located side process degrades it under contention -- you need the
opposite profile: **tiny payloads, uncapped rate**, so the bottleneck
becomes per-command dispatch overhead (parsing, hashing, dict lookup)
rather than moving bytes. This also means deliberately *not* holding a
constant rate below capacity for this experiment: saturating a resource
requires offering it more load than it can absorb.

`k8s/memtier-job-saturate.yaml` is this profile (`TOTAL_RATE=0` i.e.
uncapped, `DATA_SIZE=64`, small `KEY_MAXIMUM` so the working set stays
cache-resident and this stays a CPU test rather than a memory test).
Verified against the live cluster with a single `redis-bench` replica: this
took Redis from ~0.24 avg cores (idle, at 100KB/DATA_SIZE) to **~1.0-1.06
cores** (essentially 100% of its one execution thread) at ~148,000 ops/sec,
with the memtier client itself using only ~2.2 of its 4 available cores --
so Redis's single-threaded architecture, not the client, was the ceiling
being saturated.

```bash
kubectl apply -f k8s/memtier-job-saturate.yaml
kubectl delete job memtier-bench-saturate # before re-applying, Jobs are immutable
```

A single Redis process will not exceed ~1 core no matter how high
`THREADS`/`CLIENTS_PER_THREAD` go -- that's Redis's real architectural
ceiling, not a tuning problem. That's exactly why `redis-deployment.yaml`
now runs **15 independent replicas** behind the `redis-bench` Service
rather than one: the Service load-balances memtier's connections across
all 15 single-threaded processes, so aggregate CPU usage can scale roughly
with replica count instead of capping at ~1 core fleet-wide. Check
`sum(rate(container_cpu_usage_seconds_total{pod=~"redis-bench.*",container="redis"}[30s]))`
for the fleet-wide total rather than a single pod.

In practice this shifts the bottleneck onto the *client*: with the original
`THREADS=10`/`cpu limit: 4` client driving 15 backends instead of 1,
measured aggregate Redis CPU only reached ~2.1-2.9 cores (up from ~1.06 for
a single replica, so replication helped, but nowhere near a 15x scale-out)
while the client itself measured 5-8 cores against its own 4-core
limit -- it, not any individual Redis replica, was the ceiling. Generating
enough parallel load to actually drive 15 independent backends takes
correspondingly more client resources: `memtier-job-saturate.yaml` now
requests `THREADS=24` and a `4`/`16` CPU request/limit for the client
specifically because of this. Watch the client's own CPU alongside Redis's
when tuning further -- if it's pegged near its limit, that's your ceiling,
not Redis's.

With `THREADS=24`/16-core client, Redis aggregate climbed further to ~3.4
cores, but the client was then measured at ~15.6 of its 16 cores -- i.e.
still the bottleneck, and a single memtier *process* has its own internal
scaling limits (lock contention across many threads) that raising its CPU
limit alone won't fix indefinitely. To push closer to the full ~15-core
Redis ceiling, the next lever is parallelizing the client itself across
*multiple* pods (e.g. a `Job` with `parallelism: N`, each running its own
`run_memtier_benchmark.sh` against the same `redis-bench` Service) rather
than one increasingly large single process -- not currently set up here.

## Local usage

Requires `memtier_benchmark` on `PATH` ([install instructions](https://github.com/RedisLabs/memtier_benchmark#installation)) and `python3`.

```bash
REDIS_HOST=localhost REDIS_PORT=6379 \
THREADS=4 CLIENTS_PER_THREAD=25 TOTAL_RATE=2000 \
TEST_DURATION=300 \
./run_memtier_benchmark.sh                # MODE=continuous by default

# no Prometheus handy? fall back to client-side windowing:
MODE=windowed WINDOW=10 ./run_memtier_benchmark.sh
python3 plot_results.py results/<timestamp>/timeseries.csv
```

All parameters are read from the environment; see the top of
`run_memtier_benchmark.sh` for the full list and defaults (key pattern,
data size, set:get ratio, pipeline depth, auth, etc).

## Kubernetes usage

`k8s/` deploys the same benchmark against Redis running in-cluster, with
Prometheus observability:

- `redis-deployment.yaml` -- **15 independent Redis replicas** behind one
  `Service` (`redis-bench:6379`). They are plain standalone Redis
  processes, not a cluster or replica set -- there is no data sharing
  between them, so a `SET` and a later `GET` for the same key only see each
  other if the Service's per-*connection* load balancing happens to route
  them to the same pod (with 15 replicas, most won't). That's fine for
  aggregate throughput/CPU experiments (a miss is still real work for
  Redis to do) but worth knowing if you care about hit rate. Each pod also
  runs a `redis-exporter` sidecar scraping its own `localhost:6379` --
  scaling replica count is the way to push aggregate Redis CPU usage
  past the ~1-core ceiling of a single (single-threaded) instance.
- `redis-servicemonitor.yaml` -- a `ServiceMonitor` pointed at the
  `redis-bench` Service's `metrics` port. Prometheus resolves a
  ServiceMonitor to the Service's underlying per-pod endpoints and scrapes
  each one directly, so this is what actually gives visibility into all 15
  replicas (a regular client hitting the Service's ClusterIP -- including,
  notably, a naive standalone exporter -- would get load-balanced to just
  one of them). Picked up automatically by the cluster's existing
  `kube-prometheus-stack` install (see `scripts/setup/expose_infra_metrics.sh`
  and `config/prometh_values_kn.yaml`'s `serviceMonitorSelectorNilUsesHelmValues: false`)
  -- no separate Prometheus instance or Helm release needed.
- `memtier-job.yaml` -- a `Job` that runs `run_memtier_benchmark.sh` (mounted
  from a `ConfigMap`) inside the official `redislabs/memtier_benchmark`
  image against `redis-bench`, scheduled *away* from `redis-bench`'s node so
  the load-generator itself doesn't add CPU contention on top of whatever
  else is sharing that node.
- `memtier-job-saturate.yaml` -- same idea, tuned to saturate Redis's CPU
  instead of holding a constant rate (see "Saturating Redis's CPU" below).
- `deploy.sh` / `teardown.sh` -- bring up/tear down Redis + the exporter.
  The memtier `Job`s themselves are launched separately, on demand.

```bash
cd k8s
./deploy.sh                       # 15 redis-bench replicas + sidecar exporters

kubectl apply -f memtier-job.yaml # start a benchmark run (MODE=continuous by default)
kubectl logs -f job/memtier-bench

# watch latency live via Prometheus/Grafana (see below) while the Job runs;
# once it completes, the Job's own output is just an aggregate summary:
kubectl cp $(kubectl get pod -l app=memtier-bench -o jsonpath='{.items[0].metadata.name}'):/results ./results

kubectl delete job memtier-bench  # required before `kubectl apply` on a re-run, Jobs are immutable
./teardown.sh
```

Tune the run by editing the `env:` block in `memtier-job.yaml` (rate,
duration, pipeline depth, client fan-out) before applying. If you're running
your own interference workload against this Redis instance, size
`TEST_DURATION` to span it so the effect shows up in the exporter's latency
metrics. Set `MODE: "windowed"` there instead if you want a self-contained
`timeseries.csv` out of the Job (accepting the inter-window gaps described
above).

Prometheus/Grafana access (already set up by
`scripts/setup/expose_infra_metrics.sh`):

```bash
kubectl port-forward -n monitoring svc/prometheus-operated 9090
kubectl port-forward -n monitoring deployment/prometheus-grafana 3000  # admin / prom-operator
```

Redis exporter metrics (`redis_commands_processed_total`,
`redis_connected_clients`, `redis_memory_used_bytes`,
`redis_commands_duration_seconds_total`, etc.) are scraped every 15s from
every replica and can be graphed alongside the memtier-side `timeseries.csv`
to see both the client-observed latency and the server-side view. Each
series is labeled with `pod`, so aggregate across replicas with `sum(...)`
(throughput, CPU) or `avg(...)` deliberately -- for `redis_latency_percentiles_usec`
specifically, remember it's a *per-pod-computed* quantile, so `avg()` across
pods gives you the average of 15 independent p99s, not a true fleet-wide
p99. `by (pod)` breaks any of these out per replica instead of aggregating.
