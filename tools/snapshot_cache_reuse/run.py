"""Run paired Firecracker cache-reuse trials through Knative and PulseNet."""
import argparse
from contextlib import contextmanager
import csv
import json
from pathlib import Path
import re
import shlex
import statistics
import subprocess
import tarfile
import time

from recipes import AES_LANGUAGES, PAGE, REGIONS, aes_function, aes_revision, controls

ROOT = Path(__file__).resolve().parents[2]
WORKLOADS = ROOT / "workloads/container"
VARIABLES = {
    "CPU_REQUEST": "100m", "CPU_LIMITS": "1000m", "MEMORY_REQUESTS": "2048Mi",
    "PANIC_WINDOW": '"10.0"', "PANIC_THRESHOLD": '"200.0"',
    "AUTOSCALING_METRIC": '"concurrency"', "AUTOSCALING_TARGET": '"100"',
}


def run(*args, data=None, check=True):
    return subprocess.run(args, input=data, text=True, stdout=subprocess.PIPE,
                          check=check, timeout=180).stdout.strip()


def read_aes_manifest(path, language):
    if path is not None:
        return path.read_text()
    member = f"yamls/aes-{language}/kn-{aes_function(language)}.yaml"
    extracted = WORKLOADS / member
    if extracted.is_file():
        return extracted.read_text()
    with tarfile.open(WORKLOADS / "vSwarm_deploy_metadata.tar.gz") as archive:
        return archive.extractfile(member).read().decode()


class Experiment:
    def __init__(self, args):
        self.args = args
        self.aes_function = aes_function(args.aes)
        self.aes_revision = aes_revision(args.aes)
        self.aes_manifest = read_aes_manifest(args.aes_manifest, args.aes)
        self.names = {}
        self.remote = None
        self.session = f"snapshot-cache-reuse-{time.time_ns()}"

    def ssh(self, *args, data=None):
        return run("ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5",
                   self.args.worker, shlex.join(args), data=data)

    def kubectl(self, *args, data=None, check=True):
        return run("kubectl", "-n", "default", *args, data=data, check=check)

    @contextmanager
    def services(self, revisions):
        names = []
        try:
            for rev in revisions:
                name = f"{rev}-{time.time_ns() % 10**9:09d}"
                manifest = self.aes_manifest if rev == self.aes_revision else self.args.probe_manifest.read_text()
                for field, value in {**VARIABLES, "FUNC_NAME": name}.items():
                    manifest = manifest.replace(f"${field}", value)
                self.kubectl("create", "-f", "-", data=manifest)
                names.append(name)
                self.kubectl("wait", "--for=condition=Ready", "--timeout=60s", "ksvc", name)
                url = self.kubectl("get", "ksvc", name, "-o", "jsonpath={.status.url}")
                self.names[rev] = (name, url.removeprefix("http://") + ":80")
            yield
        finally:
            if names:
                self.kubectl("delete", "ksvc", *names, "--wait=false", check=False)

    @contextmanager
    def relay(self, out):
        out.mkdir()
        parent = self.args.worker_bundle or "/tmp"
        self.remote = self.ssh("mktemp", "-d", f"{parent}/snapshot-cache-reuse.XXXXXX")
        (out / "worker-dir.txt").write_text(self.remote + "\n")
        endpoint = self.args.endpoint
        self.ssh("bash", "-s", "--", self.remote, self.session, endpoint,
                 self.args.worker_env, self.args.worker_bundle, self.args.host_iface,
                 data='''set -euo pipefail
phase=$1 session=$2 endpoint=$3 credentials=$4 bundle=$5 iface=$6
if ss -H -ltn "sport = :${endpoint##*:}" | read -r _; then
  echo "Worker relay port already in use" >&2
  exit 1
fi
ln -s "$HOME/vhive" "$phase/vhive"
cat > "$phase/start" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
source "$3"
cd "${4:-$HOME/vhive/cmd/relay}"
exec sudo -n env "HOME=$1" ./relay -ss proxy -snapshots remote -dbg -netPoolSize 1 \
  -endpoint "$2" -minioCredentials "$MINIO_ARGS" -chunking -chunkSize 4096 \
  -lazy -upf -cacheSize 1000000 -j 16 -security none -hostIface "$5" > "$1/relay.log" 2>&1
SH
chmod 700 "$phase/start"
tmux new-session -d -s "$session" -- "$phase/start" "$phase" "$endpoint" "$credentials" "$bundle" "$iface"
''')
        try:
            for _ in range(45):
                if self.ssh("ss", "-H", "-ltn", f"sport = :{endpoint.rsplit(':', 1)[1]}"):
                    break
                time.sleep(1)
            else:
                raise RuntimeError(f"relay failed to listen, see {self.remote}/relay.log")
            yield
        finally:
            self.ssh("bash", "-s", "--", self.session, data='''set -eu
if tmux has-session -t "=$1" 2>/dev/null; then
  tmux send-keys -t "$1:0.0" C-c
fi
for i in $(seq 1 40); do
  if ! tmux has-session -t "=$1" 2>/dev/null; then exit 0; fi
  sleep 1
done
exit 1
''')
            for file in ("relay.log", "snapshots/hit_rates.csv", "snapshots/access.txt"):
                subprocess.run(["scp", "-q", "-o", "BatchMode=yes",
                                f"{self.args.worker}:{self.remote}/{file}", str(out)],
                               check=(file == "relay.log"), timeout=60)

    def invoke(self, revision, out):
        aes = revision == self.aes_revision
        proto = self.args.aes_proto if aes else self.args.probe_proto
        request = {"plaintextMessage": "a" * 45000} if aes else {"name": "cache-reuse"}
        rpc = "aes.Aes/ShowEncryption" if aes else "helloworld.Greeter/SayHello"
        print(f"  {revision}", flush=True)
        start = time.monotonic_ns()
        result = json.loads(run(str(self.args.grpcurl), "-plaintext", "-max-time", "90",
                                "-import-path", str(proto.parent), "-proto", proto.name,
                                "-d", "@", self.names[revision][1], rpc,
                                data=json.dumps(request)))
        rpc_ns = time.monotonic_ns() - start
        (out / f"{revision}.reply.json").write_text(json.dumps(result) + "\n")
        if aes:
            if "ciphertext:" not in result.get("encryptionInfo", ""):
                raise ValueError(f"{revision} reply did not contain ciphertext")
            return None
        sample = json.loads(result["message"])
        sample["client_elapsed_ns"] = rpc_ns
        return sample

    def cached(self, key):
        path = f"{self.remote}/snapshots/_chunks/{key[:2]}/{key}"
        return self.ssh("bash", "-c", 'if test -f "$1"; then echo yes; fi', "_", path) == "yes"

    def verify_restore(self, out, revisions):
        log = (out / "relay.log").read_text()
        for rev in revisions:
            if f"Using remote snapshot for rev {rev}\"" not in log:
                raise ValueError(f"{out}: no remote restore for {rev}")
            service = self.names[rev][0]
            if len(re.findall(rf"created VM with ID \S+ and IP \S+ for revision {re.escape(service)}-\d+", log)) != 1:
                raise ValueError(f"{out}: expected one restored VM for {rev}")
        prefetch = re.findall(r"Pre-inserting working set of (\d+) pages", log)
        if prefetch != ["0"] * len(revisions):
            raise ValueError(f"{out}: unexpected prefetch counts {prefetch}")

    def calibrate(self, out):
        with self.relay(out):
            self.invoke(self.aes_revision, out)
            time.sleep(1)
            keys = set(self.ssh("find", f"{self.remote}/snapshots/_chunks",
                                "-mindepth", "2", "-type", "f", "-printf", "%f\\n").splitlines())
        self.verify_restore(out, [self.aes_revision])
        path = out / "cached-keys.txt"
        trace = [line.rsplit(" + ", 1)[1] for line in (out / "access.txt").read_text().splitlines()]
        path.write_text("".join(key + "\n" for key in dict.fromkeys(trace) if key in keys))
        return path

    def measure(self, out, plan, trial, warm):
        revisions = [item["revision"] for item in plan.values()]
        if warm:
            revisions.insert(0, self.aes_revision)
        with self.relay(out):
            if warm:
                self.invoke(self.aes_revision, out)
                time.sleep(1)
            samples = []
            for region, item in plan.items():
                key = item["chunk_key"]
                expected_hit = warm and item["expected_hit_after_aes"]
                before = self.cached(key)
                if before != expected_hit:
                    raise ValueError(f"{out}: {region} cached={before}, expected {expected_hit}")
                sample = self.invoke(item["revision"], out)
                if (sample["page_size_bytes"] != PAGE or len(sample["latency_ns"]) != 5
                        or sample["values"] != [item["first_byte"]] * 5):
                    raise ValueError(f"{out}: invalid probe reply for {region}")
                samples.append(dict(sample, aes_function=self.aes_function, trial=trial, region=region, chunk_key=key,
                                    condition="after-aes" if warm else "cold",
                                    cached_before_probe=before))
        self.verify_restore(out, revisions)
        with (out / "hit_rates.csv").open() as source:
            counts = {row["ChunkHash"]: row for row in csv.DictReader(source)}
        for sample in samples:
            counter = counts[sample["chunk_key"]]
            sample["relay_hits"] = int(counter["Hits"])
            sample["relay_calls"] = int(counter["Calls"])
            # A hit contributes one lookup. A miss can also count the
            # asynchronous cache insertion's second miss lookup.
            if sample["cached_before_probe"]:
                # The calibrated page has one AES slot. Its first lookup
                # misses, cache insertion may recheck, and the probe hits once.
                valid = sample["relay_hits"] == 1 and sample["relay_calls"] in (2, 3)
            else:
                valid = sample["relay_hits"] == 0 and sample["relay_calls"] in (1, 2)
            if not valid:
                raise ValueError(f"{out}: unexpected relay counters for {sample['region']}: {counter}")
        return samples


def upload(args, directory):
    plan = directory / "plan.json"
    # Upload only the changed recipe, the three probe variants and the two aliases.
    run("mc", "--config-dir", str(args.mc_config), "mirror", "--overwrite", "--quiet",
        "--exclude", plan.name, str(directory), "experiment/snapshots")


def summarize(out, samples):
    summary = {}
    for region in REGIONS:
        summary[region] = {}
        for condition in ("cold", "after-aes"):
            group = [item for item in samples if (item["region"], item["condition"]) == (region, condition)]
            first = [item["latency_ns"][0] for item in group]
            repeat = [ns for item in group for ns in item["latency_ns"][1:]]
            summary[region][condition] = {
                "n": len(group), "first_median_ns": statistics.median(first),
                "first_min_ns": min(first), "first_max_ns": max(first),
                "repeat_median_ns": statistics.median(repeat),
                "verified_hits": sum(item["cached_before_probe"] for item in group),
            }
    (out / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    print(json.dumps(summary, indent=2))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("staged", "probe-source", "mc-config", "aes-proto", "probe-proto", "grpcurl", "out"):
        parser.add_argument(f"--{name}", type=Path, required=True)
    for name in ("worker", "endpoint", "worker-env"):
        parser.add_argument(f"--{name}", required=True)
    parser.add_argument("--worker-bundle", default="", help="Worker directory containing relay and image_map.json")
    parser.add_argument("--host-iface", default="", help="Worker network interface passed to vHive")
    parser.add_argument("--aes", choices=AES_LANGUAGES, default="go", help="AES implementation (default: go)")
    parser.add_argument("--aes-manifest", type=Path, help="Override the selected AES workload manifest")
    parser.add_argument("--probe-manifest", type=Path, default=WORKLOADS / "page_probe.yaml")
    parser.add_argument("--trials", type=int, default=3)
    args = parser.parse_args()
    if args.trials < 1:
        parser.error("--trials must be positive")
    env = Experiment(args)
    args.out.mkdir(parents=True)
    revision = env.aes_revision
    print(f"Running {env.aes_function}. Writing to {args.out}", flush=True)
    # Start calibration with the original recipe even after an earlier run
    # published a variant to the dedicated experiment bucket.
    run("mc", "--config-dir", str(args.mc_config), "cp", "--quiet",
        str(args.staged / revision / "recipe_file"), f"experiment/snapshots/{revision}/recipe_file")
    with env.services([revision]):
        calibrations = [env.calibrate(args.out / f"calibration-{i}") for i in (1, 2)]
    variants = args.out / "variants"
    controls(args.probe_source, args.staged, calibrations, variants, args.aes,
             eligible_output=args.out / "eligible-probes.txt")
    plan = json.loads((variants / "plan.json").read_text())
    upload(args, variants)
    print("Starting paired cache trials", flush=True)
    samples = []
    with env.services([revision, *(item["revision"] for item in plan.values())]):
        with (args.out / "samples.jsonl").open("w") as raw:
            for trial in range(1, args.trials + 1):
                for warm in (True, False) if trial % 2 else (False, True):
                    label = "after-aes" if warm else "cold"
                    print(f"Trial {trial} {label}", flush=True)
                    group = env.measure(args.out / f"{trial:02d}-{label}", plan, trial, warm)
                    for sample in group:
                        raw.write(json.dumps(sample) + "\n")
                    raw.flush()
                    samples.extend(group)
    summarize(args.out, samples)


if __name__ == "__main__":
    main()
