package main

import (
	"sort"
	"strconv"
	"sync"

	"github.com/vhive-serverless/loader/pkg/common"
)

// functionSlowdownRecord is one function's OWN 99th-percentile slowdown
// under each of three routing policies -- matching the paper's own metric
// (§6: "the geometric mean of per-function 99th percentile slowdowns"), not
// a single percentile pooled across all invocations of all functions. A
// pooled percentile is dominated by whichever functions have the most
// invocations and, since the cold-start rate is under 1% in both traces
// analyzed here, lands inside the "no cold start" majority for every
// function-independent policy; computing P99 per function first means a
// function that experiences even a modest fraction of cold starts among
// its own (possibly few) invocations shows up in its own tail, the way it
// would in a real per-function SLO.
//
//   - Default: no expedited track at all -- every cold start under the
//     operating keepalive pays the conventional (slow) creation delay.
//   - AllFast: WaveLink's actual policy -- every cold start under the
//     operating keepalive is routed to the expedited track and pays the
//     fast (Emergency Instance) creation delay, unconditionally.
//   - Mismatch: the policy this analysis exists to rule out -- only route
//     to the fast path invocations that ALSO fail to find an instance under
//     a much bigger reference keepalive; every other cold start under the
//     operating keepalive falls back to the slow conventional path.
type functionSlowdownRecord struct {
	FunctionNum int
	Default     float64
	AllFast     float64
	Mismatch    float64
}

// runSlowdownAnalysis simulates each function's instance pool at both the
// operating keepalive and a much bigger reference keepalive, and derives
// that function's own P99 slowdown (execution time plus creation delay,
// normalized to execution time alone) under each of the three policies
// above. keepalive and bigKeepalive both use simulateInstances, i.e. the
// same autoscaling decisions as generateInstanceTimeline.
//
// warmupSec excludes invocations arriving before that time from each
// function's P99 (the pool/cold-start simulations still run from t=0, so
// later decisions already reflect a warmed-up pool).
func runSlowdownAnalysis(functions []*common.Function, duration int, slowdownFactor float64, keepalive, bigKeepalive, fastDelaySec, slowDelaySec, warmupSec float64, threads int) []functionSlowdownRecord {
	results := make([]functionSlowdownRecord, len(functions))
	present := make([]bool, len(functions))

	var wg sync.WaitGroup
	limiter := make(chan struct{}, threads)

	for i, function := range functions {
		wg.Add(1)
		limiter <- struct{}{}

		go func(i int, function *common.Function) {
			defer wg.Done()
			defer func() { <-limiter }()

			arrivals, runtimes := generateInvocationSeries(function, duration, slowdownFactor)
			if len(arrivals) == 0 {
				return
			}

			_, coldStartK := simulateInstances(arrivals, runtimes, keepalive)
			_, coldStartR := simulateInstances(arrivals, runtimes, bigKeepalive)

			def := make([]float64, 0, len(arrivals))
			allFast := make([]float64, 0, len(arrivals))
			mismatch := make([]float64, 0, len(arrivals))

			for j := range arrivals {
				if arrivals[j] < warmupSec {
					continue
				}
				base := runtimes[j]
				if base <= 0 {
					continue
				}

				var defaultDelay, allFastDelay, mismatchDelay float64
				if coldStartK[j] {
					defaultDelay = slowDelaySec
					allFastDelay = fastDelaySec
					if coldStartR[j] {
						mismatchDelay = fastDelaySec
					} else {
						mismatchDelay = slowDelaySec
					}
				}

				def = append(def, (base+defaultDelay)/base)
				allFast = append(allFast, (base+allFastDelay)/base)
				mismatch = append(mismatch, (base+mismatchDelay)/base)
			}
			if len(def) == 0 {
				return
			}

			sort.Float64s(def)
			sort.Float64s(allFast)
			sort.Float64s(mismatch)

			present[i] = true
			results[i] = functionSlowdownRecord{
				FunctionNum: i,
				Default:     percentile(def, 99),
				AllFast:     percentile(allFast, 99),
				Mismatch:    percentile(mismatch, 99),
			}
		}(i, function)
	}
	wg.Wait()

	out := make([]functionSlowdownRecord, 0, len(results))
	for i, r := range results {
		if present[i] {
			out = append(out, r)
		}
	}
	return out
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(p / 100 * float64(len(sorted)-1))
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// writeSlowdownAnalysisCSV writes one row per function: its own P99
// slowdown under each of the three policies. Python computes the
// geometric mean across functions (the paper's summary statistic) and, if
// wanted, the cross-function distribution of per-function P99s.
func writeSlowdownAnalysisCSV(outputFile string, records []functionSlowdownRecord) {
	writeCSV(outputFile, []string{"functionNum", "default", "allFast", "mismatch"}, len(records), func(i int) []string {
		r := records[i]
		return []string{
			strconv.Itoa(r.FunctionNum),
			strconv.FormatFloat(r.Default, 'f', -1, 64),
			strconv.FormatFloat(r.AllFast, 'f', -1, 64),
			strconv.FormatFloat(r.Mismatch, 'f', -1, 64),
		}
	})
}
