"""Verify the same-snapshot control and summarize its first-read timings."""

import csv
import hashlib
import json
from pathlib import Path
import re
import statistics
import sys


def verify(directory, service):
    samples = [json.loads(line) for line in (directory / "samples.jsonl").read_text().splitlines()]
    if [sample["restore"] for sample in samples] != list(range(1, 7)):
        raise ValueError("expected six serial probe replies")

    log = (directory / "relay.log").read_text()
    revision = "cold-page-probe-0"
    source = re.findall(rf'Using (remote )?snapshot for rev {revision}"', log)
    if source != ["remote ", "", "", "", "", ""]:
        raise ValueError(f"expected a remote snapshot download followed by five local restores, saw {source}")
    vm_ids = re.findall(rf"created VM with ID (\S+) and IP \S+ for revision {re.escape(service)}-\d+", log)
    if len(vm_ids) != 6 or len(set(vm_ids)) != 6:
        raise ValueError(f"expected six distinct guest VMs, saw {vm_ids}")
    prefetch_counts = re.findall(r"Pre-inserting working set of (\d+) pages", log)
    if prefetch_counts != ["0"] * 6:
        raise ValueError(f"expected zero prefetched pages per restore, saw {prefetch_counts}")

    marker = b"vHive lazy restore probe"
    page = (marker * (4096 // len(marker) + 1))[:4096]
    key = hashlib.md5(hashlib.md5(page).digest() + revision.encode()).hexdigest()
    with (directory / "hit_rates.csv").open() as counters:
        row = next((row for row in csv.DictReader(counters) if row["ChunkHash"] == key), None)
    if row is None or int(row["Hits"]) != 5:
        raise ValueError(f"expected five hits for the measured page {key}, saw {row}")

    first_reads = [sample["latency_ns"][0] for sample in samples]
    cached = first_reads[1:]
    return {
        "first_reads_ns": first_reads,
        "cached_first_read_median_ns": statistics.median(cached),
        "cached_first_read_range_ns": [min(cached), max(cached)],
        "vm_ids": vm_ids,
        "probe_chunk_key": key,
        "probe_chunk_hits": int(row["Hits"]),
    }


if __name__ == "__main__":
    out = Path(sys.argv[1])
    summary = json.dumps(verify(out, sys.argv[2]), indent=2)
    (out / "summary.json").write_text(summary + "\n")
    print(summary)
