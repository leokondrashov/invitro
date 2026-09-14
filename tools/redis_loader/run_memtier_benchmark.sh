#!/usr/bin/env bash
#
# MIT License
#
# Copyright (c) 2023 EASL and the vHive community
#
# Permission is hereby granted, free of charge, to any person obtaining a copy
# of this software and associated documentation files (the "Software"), to deal
# in the Software without restriction, including without limitation the rights
# to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
# copies of the Software, and to permit persons to whom the Software is
# furnished to do so, subject to the following conditions:
#
# The above copyright notice and this permission notice shall be included in all
# copies or substantial portions of the Software.
#
# THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
# IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
# FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
# AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
# LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
# OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
# SOFTWARE.
#
#
# Runs memtier_benchmark against a Redis instance at a constant aggregate
# request rate.
#
# MODE=continuous (default): a single, uninterrupted memtier_benchmark
# process runs for the whole TEST_DURATION -- one set of connections, no
# restarts, so there are no gaps in the offered load. This mode does NOT
# produce a client-side time series (memtier only reports one aggregate
# summary per process); use the redis-exporter/Prometheus metrics set up by
# k8s/deploy.sh (e.g. redis_latency_percentiles_usec) to see latency over
# time instead.
#
# MODE=windowed: splits TEST_DURATION into consecutive fixed-length windows,
# each a *separate* memtier_benchmark process with its own --json-out-file,
# stitched into a timeseries.csv by parse_results.py. Useful if you have no
# Prometheus to read from, but be aware each window restart (new
# connections, stats flush, process exit/spawn) costs ~1-2s of dead time
# where no load is offered, so the actual window cadence will run a bit
# longer than WINDOW and drift over the run -- it is not gap-free.
#
# All parameters are read from the environment (with defaults below) so that
# this script can be used both locally and as the `command` of the memtier
# container in k8s/memtier-job.yaml.

set -euo pipefail

REDIS_HOST="${REDIS_HOST:-localhost}"
REDIS_PORT="${REDIS_PORT:-6379}"
REDIS_PASSWORD="${REDIS_PASSWORD:-}"

THREADS="${THREADS:-4}"
CLIENTS_PER_THREAD="${CLIENTS_PER_THREAD:-25}"

# Target *aggregate* ops/sec across all threads*clients. 0 = unlimited.
# memtier's --rate-limit flag is per-client, so this script divides
# TOTAL_RATE by (THREADS * CLIENTS_PER_THREAD) to keep the aggregate rate
# constant regardless of the client fan-out.
TOTAL_RATE="${TOTAL_RATE:-2000}"

RATIO="${RATIO:-1:10}"
DATA_SIZE="${DATA_SIZE:-32}"
KEY_PATTERN="${KEY_PATTERN:-R:R}"
KEY_MINIMUM="${KEY_MINIMUM:-1}"
KEY_MAXIMUM="${KEY_MAXIMUM:-1000000}"

# Pipeline depth per connection. At 1 (default), a connection is fully
# synchronous: it cannot send request N+1 until it gets the response to
# request N, so if Redis slows down, that connection just stalls -- the
# stall time is invisible in the reported latency (coordinated omission),
# and the achieved rate quietly drops below --rate-limit. Raise this if you
# want connections to keep sending on schedule independent of how fast
# prior requests are being answered; note it changes what "latency" means
# (a pipelined request's latency includes queueing behind the others sent
# just before it), so don't compare PIPELINE=1 and PIPELINE>1 runs directly.
PIPELINE="${PIPELINE:-1}"

MODE="${MODE:-continuous}" # continuous (default, no gaps) or windowed

# Total wall-clock benchmark duration in seconds. WINDOW (also seconds) is
# only used in MODE=windowed, as the length of each measurement window;
# TEST_DURATION should be a multiple of WINDOW there.
TEST_DURATION="${TEST_DURATION:-300}"
WINDOW="${WINDOW:-10}"

OUT_DIR="${OUT_DIR:-./results/$(date +%Y%m%d_%H%M%S)}"

MEMTIER_BIN="${MEMTIER_BIN:-memtier_benchmark}"

if ! command -v "$MEMTIER_BIN" >/dev/null 2>&1; then
	echo "error: '$MEMTIER_BIN' not found on PATH. Install memtier_benchmark or run" \
		"this via k8s/memtier-job.yaml which uses the redislabs/memtier_benchmark image." >&2
	exit 1
fi

case "$MODE" in
	continuous|windowed) ;;
	*) echo "error: MODE must be 'continuous' or 'windowed', got '$MODE'" >&2; exit 1 ;;
esac

if [[ "$MODE" == windowed ]] && (( TEST_DURATION % WINDOW != 0 )); then
	echo "warning: TEST_DURATION ($TEST_DURATION) is not a multiple of WINDOW ($WINDOW)," \
		"the last window will be shorter than $WINDOW seconds." >&2
fi

TOTAL_CLIENTS=$(( THREADS * CLIENTS_PER_THREAD ))
if [[ "$TOTAL_RATE" -gt 0 ]]; then
	RATE_LIMIT_PER_CLIENT=$(( (TOTAL_RATE + TOTAL_CLIENTS - 1) / TOTAL_CLIENTS )) # ceil
	[[ "$RATE_LIMIT_PER_CLIENT" -lt 1 ]] && RATE_LIMIT_PER_CLIENT=1
else
	RATE_LIMIT_PER_CLIENT=0
fi

mkdir -p "$OUT_DIR"

echo "=== memtier constant-rate benchmark (MODE=${MODE}) ==="
echo "target:            ${REDIS_HOST}:${REDIS_PORT}"
echo "threads x clients:  ${THREADS} x ${CLIENTS_PER_THREAD} = ${TOTAL_CLIENTS} clients"
echo "target agg. rate:   ${TOTAL_RATE} ops/sec (${RATE_LIMIT_PER_CLIENT}/client, 0 = unlimited)"
if [[ "$MODE" == continuous ]]; then
	echo "duration:           ${TEST_DURATION}s, single uninterrupted run"
else
	echo "duration/window:    ${TEST_DURATION}s / ${WINDOW}s windows (gaps expected between windows, see script header)"
fi
echo "pipeline:           ${PIPELINE}"
echo "output dir:         ${OUT_DIR}"
echo "========================================"

AUTH_ARGS=()
if [[ -n "$REDIS_PASSWORD" ]]; then
	AUTH_ARGS=(-a "$REDIS_PASSWORD")
fi

RATE_ARGS=()
if [[ "$RATE_LIMIT_PER_CLIENT" -gt 0 ]]; then
	RATE_ARGS=(--rate-limit="$RATE_LIMIT_PER_CLIENT")
fi

# Args shared between continuous and windowed runs; --test-time and
# --json-out-file are appended per-invocation below.
COMMON_ARGS=(
	-s "$REDIS_HOST" -p "$REDIS_PORT" -P redis
	"${AUTH_ARGS[@]}"
	--threads="$THREADS" --clients="$CLIENTS_PER_THREAD"
	--ratio="$RATIO"
	--data-size="$DATA_SIZE"
	--key-pattern="$KEY_PATTERN"
	--key-minimum="$KEY_MINIMUM" --key-maximum="$KEY_MAXIMUM"
	--pipeline="$PIPELINE"
	--print-percentiles=50,90,95,99,99.9
	--hide-histogram
	"${RATE_ARGS[@]}"
)

start_ts=$(date +%s)

if [[ "$MODE" == continuous ]]; then
	json_out="${OUT_DIR}/window_0001_${start_ts}.json"
	echo "[run] t+0s, running for ${TEST_DURATION}s -> ${json_out}"

	"$MEMTIER_BIN" \
		"${COMMON_ARGS[@]}" \
		--test-time="$TEST_DURATION" \
		--json-out-file="$json_out" \
		>"${OUT_DIR}/window_0001_${start_ts}.log" 2>&1 || {
		echo "warning: memtier_benchmark exited non-zero, see ${OUT_DIR}/window_0001_${start_ts}.log" >&2
	}
else
	n_windows=$(( (TEST_DURATION + WINDOW - 1) / WINDOW ))

	for (( i = 1; i <= n_windows; i++ )); do
		remaining=$(( TEST_DURATION - (i - 1) * WINDOW ))
		window_len=$(( remaining < WINDOW ? remaining : WINDOW ))
		(( window_len <= 0 )) && break

		window_ts=$(date +%s)
		json_out="${OUT_DIR}/window_$(printf '%04d' "$i")_${window_ts}.json"

		echo "[window ${i}/${n_windows}] t+$(( window_ts - start_ts ))s, running for ${window_len}s -> ${json_out}"

		"$MEMTIER_BIN" \
			"${COMMON_ARGS[@]}" \
			--test-time="$window_len" \
			--json-out-file="$json_out" \
			>"${OUT_DIR}/window_$(printf '%04d' "$i")_${window_ts}.log" 2>&1 || {
			echo "warning: memtier_benchmark exited non-zero for window ${i}, see ${OUT_DIR}/window_$(printf '%04d' "$i")_${window_ts}.log" >&2
		}
	done
fi

echo "=== benchmark complete, parsing results ==="
if command -v python3 >/dev/null 2>&1; then
	python3 "$(dirname "$0")/parse_results.py" "$OUT_DIR" --relative-to "$start_ts" \
		| tee "${OUT_DIR}/timeseries.csv"
	if [[ "$MODE" == continuous ]]; then
		echo "results (single aggregate summary, not a time series -- see Prometheus for latency over time) written to ${OUT_DIR}/timeseries.csv"
	else
		echo "results written to ${OUT_DIR}/timeseries.csv"
	fi
else
	# The redislabs/memtier_benchmark image doesn't ship python3. Leave the
	# raw window_*.json/.log files in OUT_DIR for parse_results.py to be run
	# against later (e.g. after `kubectl cp`-ing OUT_DIR out of the pod).
	echo "warning: python3 not found, skipping CSV generation." \
		"Raw per-window JSON is in ${OUT_DIR}; run parse_results.py against it separately." >&2
fi
