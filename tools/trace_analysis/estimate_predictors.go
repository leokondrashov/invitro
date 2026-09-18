package main

import (
	"strconv"
	"sync"

	"github.com/vhive-serverless/loader/pkg/common"
)

// predictorRecord is one function's outcome under EVERY policy in the
// predictors.go registry, evaluated in a single pass so that all of them see
// identical inputs (same generated IAT/runtime series, same keepalive, same
// warm-up window) and can be compared without any cross-run variance.
//
// PerPolicy is indexed in registry order (see policyNames): for policy p,
// Idle[p] is the idle instance-time it leaves behind and ColdStarts[p] the
// number of invocations that found no available Regular Instance under it.
// Those two numbers are the whole trade-off: idle time is the memory a
// system pays for instances that are alive but not working (§7.3.3), and
// cold starts are what that memory buys (§7.2).
type predictorRecord struct {
	FunctionNum      int
	Memory           int
	TotalInvocations int
	BusyTime         float64

	// Idle decomposition of the always-promote baseline: the ceiling on what
	// any filter (SingletonTrailing) and any predictive scale-down
	// (ReusedTrailing) could remove without costing a single extra cold
	// start, plus the part (ReusedInterUse) that cannot be removed at all
	// without one. See IdleDecomposition.
	Decomposition IdleDecomposition

	Idle       []float64
	ColdStarts []int
	Promoted   []int
}

func runPredictorAnalysis(functions []*common.Function, duration int, slowdown, keepalive, warmupSec float64, threads int) ([]string, []predictorRecord) {
	names := policyNames(keepalive)

	results := make([]predictorRecord, len(functions))
	present := make([]bool, len(functions))

	var wg sync.WaitGroup
	limiter := make(chan struct{}, threads)

	for i, function := range functions {
		wg.Add(1)
		limiter <- struct{}{}

		go func(i int, function *common.Function) {
			defer wg.Done()
			defer func() { <-limiter }()

			arrivals, runtimes := generateInvocationSeries(function, duration, slowdown)
			if len(arrivals) == 0 {
				return
			}
			iatSeconds := make([]float64, len(arrivals))
			for idx := range arrivals {
				if idx < len(function.Specification.IAT) {
					iatSeconds[idx] = function.Specification.IAT[idx] / 1e6
				}
			}

			var totalInvocations int
			for idx := range arrivals {
				if arrivals[idx] >= warmupSec {
					totalInvocations++
				}
			}

			rec := predictorRecord{
				FunctionNum:      i,
				Memory:           meanMemory(function),
				TotalInvocations: totalInvocations,
				Decomposition:    idleDecomposition(arrivals, runtimes, keepalive, warmupSec),
			}

			for _, policy := range buildPolicies(arrivals, runtimes, keepalive) {
				res := simulatePolicy(arrivals, runtimes, iatSeconds, keepalive, warmupSec, policy)
				rec.BusyTime = res.BusyTime // policy-invariant; every policy serves every invocation
				rec.Idle = append(rec.Idle, res.IdleTime)
				rec.ColdStarts = append(rec.ColdStarts, res.ColdStarts)
				rec.Promoted = append(rec.Promoted, res.Promoted)
			}

			present[i] = true
			results[i] = rec
		}(i, function)
	}
	wg.Wait()

	out := make([]predictorRecord, 0, len(results))
	for i, r := range results {
		if present[i] {
			out = append(out, r)
		}
	}
	return names, out
}

func writePredictorAnalysisCSV(outputFile string, names []string, records []predictorRecord) {
	header := []string{
		"functionNum", "memory", "totalInvocations", "busyTime",
		"idleSingletonTrailing", "idleReusedTrailing", "idleReusedInterUse",
	}
	for _, n := range names {
		header = append(header, "idle_"+n, "coldStarts_"+n, "promoted_"+n)
	}

	writeCSV(outputFile, header, len(records), func(i int) []string {
		r := records[i]
		row := []string{
			strconv.Itoa(r.FunctionNum),
			strconv.Itoa(r.Memory),
			strconv.Itoa(r.TotalInvocations),
			strconv.FormatFloat(r.BusyTime, 'f', -1, 64),
			strconv.FormatFloat(r.Decomposition.SingletonTrailing, 'f', -1, 64),
			strconv.FormatFloat(r.Decomposition.ReusedTrailing, 'f', -1, 64),
			strconv.FormatFloat(r.Decomposition.ReusedInterUse, 'f', -1, 64),
		}
		for p := range names {
			row = append(row,
				strconv.FormatFloat(r.Idle[p], 'f', -1, 64),
				strconv.Itoa(r.ColdStarts[p]),
				strconv.Itoa(r.Promoted[p]),
			)
		}
		return row
	})
}
