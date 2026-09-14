#!/usr/bin/env python3
"""Stitch per-window memtier_benchmark --json-out-file outputs into a single
CSV time series so throughput/latency can be plotted over the duration of a
constant-rate run (see run_memtier_benchmark.sh, which produces the inputs
this script consumes).

Usage:
    parse_results.py RESULTS_DIR [--relative-to EPOCH_SECONDS]

Writes the CSV to stdout: window,t_seconds,ops_per_sec,hits_per_sec,
misses_per_sec,avg_latency_ms,p50_ms,p90_ms,p95_ms,p99_ms,p999_ms
"""
import argparse
import csv
import glob
import json
import os
import re
import sys


def find_totals(node):
    """memtier's JSON nests the aggregate stats under a "Totals" key, but the
    exact nesting (single run vs. --run-count > 1, protocol variants) differs
    across memtier versions. Walk the tree and return the first "Totals"
    dict found, which is robust to those differences."""
    if isinstance(node, dict):
        if "Totals" in node and isinstance(node["Totals"], dict):
            return node["Totals"]
        for value in node.values():
            found = find_totals(value)
            if found is not None:
                return found
    elif isinstance(node, list):
        for item in node:
            found = find_totals(item)
            if found is not None:
                return found
    return None


def _pct_value(label):
    """"p50" / "p50.00" / "p99.90" -> 50.0 / 50.0 / 99.9, for numeric comparison."""
    return float(label.lstrip("pP"))


def percentile(totals, pct_label):
    # keys look like "p50.00", "p99.90", etc. -- compare numerically rather
    # than as strings since formatting (trailing zeros, decimal places)
    # varies across memtier versions.
    latencies = totals.get("Percentile Latencies") or totals.get("percentile latencies") or {}
    target = _pct_value(pct_label)
    for key, value in latencies.items():
        try:
            if abs(_pct_value(key) - target) < 1e-6:
                return value
        except ValueError:
            continue
    return None


def parse_window_file(path):
    with open(path) as f:
        data = json.load(f)

    totals = find_totals(data)
    if totals is None:
        print(f"warning: no Totals found in {path}, skipping", file=sys.stderr)
        return None

    return {
        "ops_per_sec": totals.get("Ops/sec", totals.get("ops/sec")),
        "hits_per_sec": totals.get("Hits/sec", totals.get("hits/sec")),
        "misses_per_sec": totals.get("Misses/sec", totals.get("misses/sec")),
        "avg_latency_ms": totals.get("Latency", totals.get("latency")),
        "p50_ms": percentile(totals, "p50"),
        "p90_ms": percentile(totals, "p90"),
        "p95_ms": percentile(totals, "p95"),
        "p99_ms": percentile(totals, "p99"),
        "p999_ms": percentile(totals, "p99.9"),
    }


WINDOW_FILE_RE = re.compile(r"window_(\d+)_(\d+)\.json$")


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("results_dir", help="directory containing window_*.json files")
    ap.add_argument("--relative-to", type=int, default=None,
                     help="epoch seconds to compute t_seconds relative to (default: first window's own timestamp)")
    args = ap.parse_args()

    files = sorted(glob.glob(os.path.join(args.results_dir, "window_*.json")))
    if not files:
        print(f"error: no window_*.json files found in {args.results_dir}", file=sys.stderr)
        sys.exit(1)

    rows = []
    t0 = args.relative_to
    for path in files:
        m = WINDOW_FILE_RE.search(os.path.basename(path))
        window_idx = int(m.group(1)) if m else len(rows) + 1
        window_ts = int(m.group(2)) if m else None

        stats = parse_window_file(path)
        if stats is None:
            continue

        if t0 is None and window_ts is not None:
            t0 = window_ts

        row = {
            "window": window_idx,
            "t_seconds": (window_ts - t0) if (window_ts is not None and t0 is not None) else "",
        }
        row.update(stats)
        rows.append(row)

    fieldnames = ["window", "t_seconds", "ops_per_sec", "hits_per_sec", "misses_per_sec",
                  "avg_latency_ms", "p50_ms", "p90_ms", "p95_ms", "p99_ms", "p999_ms"]
    writer = csv.DictWriter(sys.stdout, fieldnames=fieldnames)
    writer.writeheader()
    for row in rows:
        writer.writerow(row)


if __name__ == "__main__":
    main()
