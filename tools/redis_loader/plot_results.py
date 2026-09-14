#!/usr/bin/env python3
"""Plot a memtier_benchmark time series (produced by parse_results.py) as
throughput and tail latency over time.

Usage:
    plot_results.py timeseries.csv [--out plot.png]
"""
import argparse

import matplotlib.pyplot as plt
import pandas as pd


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("csv_path")
    ap.add_argument("--out", default=None, help="output image path (default: <csv_path>.png)")
    args = ap.parse_args()

    df = pd.read_csv(args.csv_path)
    out_path = args.out or (args.csv_path.rsplit(".", 1)[0] + ".png")

    fig, (ax_throughput, ax_latency) = plt.subplots(2, 1, sharex=True, figsize=(10, 6))

    ax_throughput.plot(df["t_seconds"], df["ops_per_sec"], marker="o", color="tab:blue")
    ax_throughput.set_ylabel("ops/sec")
    ax_throughput.set_title("Redis throughput and latency under constant-rate memtier load")
    ax_throughput.grid(True, alpha=0.3)

    for col, label in [("p50_ms", "p50"), ("p95_ms", "p95"), ("p99_ms", "p99")]:
        if col in df.columns:
            ax_latency.plot(df["t_seconds"], df[col], marker="o", label=label)
    ax_latency.set_ylabel("latency (ms)")
    ax_latency.set_xlabel("time (s)")
    ax_latency.legend()
    ax_latency.grid(True, alpha=0.3)

    fig.tight_layout()
    fig.savefig(out_path, dpi=150)
    print(f"wrote {out_path}")


if __name__ == "__main__":
    main()
