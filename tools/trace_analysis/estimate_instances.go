package main

import (
	"encoding/csv"
	"os"
	"strconv"
	"sync"

	log "github.com/sirupsen/logrus"

	"github.com/vhive-serverless/loader/pkg/common"
)

// instanceRecord is one row of the instances output: the full lifecycle of a
// single simulated instance, plus the classification of the invocation that
// caused its cold start. Classification uses WaveLink's own §4.3 mechanism
// evaluated at the SAME keepalive this instance pool runs under -- the
// function's running median IAT at the moment of the cold start, compared
// to that one keepalive -- not some other reference retention period.
// Mixing keepalives here would be incoherent: in the real system, every
// invocation that finds no available Regular Instance is routed to the
// (fast) expedited track under the single keepalive Regular Instances
// actually use; there is no second, independent keepalive involved in that
// decision. This is what Figure A's reuse-count distribution (panel a),
// reuse-vs-keepalive sweep (panel b), and idle-memory waste decomposition
// (panel c) are computed from.
type instanceRecord struct {
	FunctionNum     int     `csv:"functionNum"`
	InstanceID      int     `csv:"instanceId"`
	CreationTime    float64 `csv:"creationTime"`
	TerminationTime float64 `csv:"terminationTime"`
	InvocationCount int     `csv:"invocationCount"`
	BusyTime        float64 `csv:"busyTime"`
	IdleTime        float64 `csv:"idleTime"`
	Memory          int     `csv:"memory"`
	Excessive       bool    `csv:"excessive"`
}

// coldStartInvocationRecord is one row per invocation that triggered a cold
// start under the requested (not reference) keepalive -- i.e. one that would
// be steered to the expedited track in WaveLink's design (§4.1). It carries
// the function's running median IAT at that moment (the §4.3 filter's own
// decision input) and the eventual fate of the instance this cold start
// created: how many invocations it went on to serve, and how much of its
// life it spent idle. Figure B panel (a) plots the median-IAT separation;
// panel (b) uses InvocationCount/IdleTime to cost false promotions (an
// instance the filter would keep alive but that is never reused --
// wasted memory) separately from false filters (an instance the filter
// would deny promotion but that turns out to be reused -- extra avoidable
// cold starts) rather than conflating the two into one unit.
type coldStartInvocationRecord struct {
	FunctionNum           int     `csv:"functionNum"`
	InvocationIndex       int     `csv:"invocationIndex"`
	ArrivalTime           float64 `csv:"arrivalTime"`
	RunningMedianIatSec   float64 `csv:"runningMedianIatSec"`
	RuntimeSec            float64 `csv:"runtimeSec"`
	Memory                int     `csv:"memory"`
	ReusedWithinKeepalive bool    `csv:"reusedWithinKeepalive"`
	InvocationCount       int     `csv:"invocationCount"`
	IdleTime              float64 `csv:"idleTime"`
}

// wasteRecord is one function's clipped busy/idle instance-time within the
// reporting window [warmupSec, +inf) -- see clippedInstanceTotals. Unlike
// instanceRecord (which excludes instances created before warmupSec
// entirely, appropriate for the classifier), this properly credits the
// in-window portion of instances that straddle the warm-up boundary, so it
// is what Figure A panel (c)'s waste decomposition is computed from.
type wasteRecord struct {
	FunctionNum   int     `csv:"functionNum"`
	BusyTime      float64 `csv:"busyTime"`
	IdleReused    float64 `csv:"idleReused"`
	IdleSingleton float64 `csv:"idleSingleton"`
	ColdStarts    int     `csv:"coldStarts"`
}

type instanceAnalysisResult struct {
	instances  []instanceRecord
	coldStarts []coldStartInvocationRecord
	waste      []wasteRecord
}

// runInstanceAnalysis simulates each function's instance pool once, at
// keepalive (the pool's actual retention period, e.g. WaveLink's chosen
// default of 60s). Every cold start's instance is classified there and then:
// excessive iff the function's running median IAT is >= keepalive at that
// moment (§4.3's own filter condition), sustainable otherwise.
//
// warmupSec excludes instances created, and invocations arriving, before
// that time from the returned results -- the simulation itself still runs
// from t=0 (so the running median and instance pool are warmed up by the
// time warmupSec is reached), only the OUTPUT is restricted to steady
// state.
func runInstanceAnalysis(functions []*common.Function, duration int, slowdown, keepalive, warmupSec float64, threads int) instanceAnalysisResult {
	results := make([]instanceAnalysisResult, len(functions))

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
			memory := meanMemory(function)

			instances, coldStart := simulateInstances(arrivals, runtimes, keepalive)
			clipped := clippedInstanceTotals(arrivals, runtimes, keepalive, warmupSec)

			// Running median IAT at every invocation, needed to classify
			// each cold start's own instance below (§4.3: excessive iff
			// median IAT >= this same keepalive).
			medians := make([]float64, len(arrivals))
			rm := &runningMedian{}
			for idx := range arrivals {
				iatSeconds := 0.0
				if idx < len(function.Specification.IAT) {
					iatSeconds = function.Specification.IAT[idx] / 1e6
				}
				rm.Add(iatSeconds)
				medians[idx] = rm.Median()
			}

			var res instanceAnalysisResult
			res.instances = make([]instanceRecord, 0, len(instances))
			for _, inst := range instances {
				if inst.CreationTime < warmupSec {
					continue
				}
				res.instances = append(res.instances, instanceRecord{
					FunctionNum:     i,
					InstanceID:      inst.ID,
					CreationTime:    inst.CreationTime,
					TerminationTime: inst.TerminationTime,
					InvocationCount: inst.InvocationCount,
					BusyTime:        inst.BusyTime,
					IdleTime:        inst.IdleTime,
					Memory:          memory,
					Excessive:       medians[inst.CreatingInvocation] >= keepalive,
				})
			}

			instIdx := 0 // index into `instances`, which is in the same chronological order as cold starts occur
			for idx := range arrivals {
				if !coldStart[idx] {
					continue
				}
				inst := instances[instIdx]
				instIdx++
				if arrivals[idx] < warmupSec {
					continue
				}
				res.coldStarts = append(res.coldStarts, coldStartInvocationRecord{
					FunctionNum:           i,
					InvocationIndex:       idx,
					ArrivalTime:           arrivals[idx],
					RunningMedianIatSec:   medians[idx],
					RuntimeSec:            runtimes[idx],
					Memory:                memory,
					ReusedWithinKeepalive: inst.InvocationCount > 1,
					InvocationCount:       inst.InvocationCount,
					IdleTime:              inst.IdleTime,
				})
			}

			res.waste = []wasteRecord{{
				FunctionNum:   i,
				BusyTime:      clipped.BusyTime,
				IdleReused:    clipped.IdleReused,
				IdleSingleton: clipped.IdleSingleton,
				ColdStarts:    clipped.ColdStarts,
			}}

			results[i] = res
		}(i, function)
	}
	wg.Wait()

	var merged instanceAnalysisResult
	for _, r := range results {
		merged.instances = append(merged.instances, r.instances...)
		merged.coldStarts = append(merged.coldStarts, r.coldStarts...)
		merged.waste = append(merged.waste, r.waste...)
	}
	return merged
}

func writeInstanceAnalysisCSVs(outputFile string, result instanceAnalysisResult) {
	writeCSV(outputFile, []string{
		"functionNum", "instanceId", "creationTime", "terminationTime",
		"invocationCount", "busyTime", "idleTime", "memory", "excessive",
	}, len(result.instances), func(i int) []string {
		r := result.instances[i]
		return []string{
			strconv.Itoa(r.FunctionNum),
			strconv.Itoa(r.InstanceID),
			strconv.FormatFloat(r.CreationTime, 'f', -1, 64),
			strconv.FormatFloat(r.TerminationTime, 'f', -1, 64),
			strconv.Itoa(r.InvocationCount),
			strconv.FormatFloat(r.BusyTime, 'f', -1, 64),
			strconv.FormatFloat(r.IdleTime, 'f', -1, 64),
			strconv.Itoa(r.Memory),
			strconv.FormatBool(r.Excessive),
		}
	})

	coldStartFile := outputFile + ".coldstarts.csv"
	writeCSV(coldStartFile, []string{
		"functionNum", "invocationIndex", "arrivalTime", "runningMedianIatSec",
		"runtimeSec", "memory", "reusedWithinKeepalive", "invocationCount", "idleTime",
	}, len(result.coldStarts), func(i int) []string {
		r := result.coldStarts[i]
		return []string{
			strconv.Itoa(r.FunctionNum),
			strconv.Itoa(r.InvocationIndex),
			strconv.FormatFloat(r.ArrivalTime, 'f', -1, 64),
			strconv.FormatFloat(r.RunningMedianIatSec, 'f', -1, 64),
			strconv.FormatFloat(r.RuntimeSec, 'f', -1, 64),
			strconv.Itoa(r.Memory),
			strconv.FormatBool(r.ReusedWithinKeepalive),
			strconv.Itoa(r.InvocationCount),
			strconv.FormatFloat(r.IdleTime, 'f', -1, 64),
		}
	})

	wasteFile := outputFile + ".waste.csv"
	writeCSV(wasteFile, []string{
		"functionNum", "busyTime", "idleReused", "idleSingleton", "coldStarts",
	}, len(result.waste), func(i int) []string {
		r := result.waste[i]
		return []string{
			strconv.Itoa(r.FunctionNum),
			strconv.FormatFloat(r.BusyTime, 'f', -1, 64),
			strconv.FormatFloat(r.IdleReused, 'f', -1, 64),
			strconv.FormatFloat(r.IdleSingleton, 'f', -1, 64),
			strconv.Itoa(r.ColdStarts),
		}
	})
}

// policyRecord is one function's aggregate outcome under WaveLink's §4.3
// IAT-median filtering policy (promote a cold start to a poolable Regular
// Instance iff the function's running median IAT is below keepalive),
// alongside the totals needed to also derive the always-promote,
// never-promote, and oracle baselines in post-processing: TotalInvocations
// and TotalBusyTime are invariant to policy (every invocation is served and
// takes the same time regardless of instance-pool policy), and
// AlwaysColdStarts/AlwaysIdleTime/OracleIdleTime characterize the existing
// simulateInstances baseline at the same keepalive.
type policyRecord struct {
	FunctionNum      int     `csv:"functionNum"`
	Memory           int     `csv:"memory"`
	TotalInvocations int     `csv:"totalInvocations"`
	TotalBusyTime    float64 `csv:"totalBusyTime"`
	AlwaysColdStarts int     `csv:"alwaysColdStarts"`
	AlwaysIdleTime   float64 `csv:"alwaysIdleTime"`
	OracleIdleTime   float64 `csv:"oracleIdleTime"`
	FilterColdStarts int     `csv:"filterColdStarts"`
	FilterPromoted   int     `csv:"filterPromoted"`
	FilterIdleTime   float64 `csv:"filterIdleTime"`
	// Hybrid* is simulateHybridPolicy at the same keepalive: WaveLink's own
	// median-IAT filter augmented with each function's own running,
	// causally-observed promote-hit-rate (see instance_sim.go). hybridK==0
	// makes this column identical to Filter*; hybridK is a CLI-controlled
	// sweep parameter (see -hybridK), not a per-record field, since one run
	// evaluates a single K for every function.
	HybridColdStarts int     `csv:"hybridColdStarts"`
	HybridPromoted   int     `csv:"hybridPromoted"`
	HybridIdleTime   float64 `csv:"hybridIdleTime"`
}

// runPolicyAnalysis compares, per function, the always-promote baseline
// (simulateInstances at keepalive), the oracle baseline (hindsight: only pool
// instances that a baseline run shows were actually reused), and the causal
// IAT-median filter (simulateFilteredPolicy, promoting iff the running
// median IAT is below keepalive), all at the same keepalive.
//
// warmupSec excludes a leading warm-up period from every returned total (see
// runInstanceAnalysis and simulateFilteredPolicy for the same convention).
func runPolicyAnalysis(functions []*common.Function, duration int, slowdown, keepalive, warmupSec, hybridK float64, threads int) []policyRecord {
	results := make([]policyRecord, len(functions))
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
			memory := meanMemory(function)
			iatSeconds := make([]float64, len(arrivals))
			for idx := range arrivals {
				if idx < len(function.Specification.IAT) {
					iatSeconds[idx] = function.Specification.IAT[idx] / 1e6
				}
			}

			// clippedInstanceTotals, not simulateInstances directly: the
			// always/oracle/never baselines are pure busy/idle accounting,
			// not classification, so an instance created during warm-up but
			// still alive afterwards must be credited for its in-window
			// portion rather than dropped outright (see its doc comment).
			clipped := clippedInstanceTotals(arrivals, runtimes, keepalive, warmupSec)

			var totalInvocations int
			for idx := range arrivals {
				if arrivals[idx] >= warmupSec {
					totalInvocations++
				}
			}

			filtered := simulateFilteredPolicy(arrivals, runtimes, iatSeconds, keepalive, warmupSec, func(medianIAT float64) bool {
				return medianIAT < keepalive
			})
			hybrid := simulateHybridPolicy(arrivals, runtimes, iatSeconds, keepalive, warmupSec, defaultHybridFilterParams(hybridK))

			present[i] = true
			results[i] = policyRecord{
				FunctionNum:      i,
				Memory:           memory,
				TotalInvocations: totalInvocations,
				TotalBusyTime:    clipped.BusyTime,
				AlwaysColdStarts: clipped.ColdStarts,
				AlwaysIdleTime:   clipped.IdleReused + clipped.IdleSingleton,
				OracleIdleTime:   clipped.IdleReused,
				FilterColdStarts: filtered.ColdStarts,
				FilterPromoted:   filtered.Promoted,
				FilterIdleTime:   filtered.IdleTime,
				HybridColdStarts: hybrid.ColdStarts,
				HybridPromoted:   hybrid.Promoted,
				HybridIdleTime:   hybrid.IdleTime,
			}
		}(i, function)
	}
	wg.Wait()

	out := make([]policyRecord, 0, len(results))
	for i, r := range results {
		if present[i] {
			out = append(out, r)
		}
	}
	return out
}

func writePolicyAnalysisCSV(outputFile string, records []policyRecord) {
	writeCSV(outputFile, []string{
		"functionNum", "memory", "totalInvocations", "totalBusyTime",
		"alwaysColdStarts", "alwaysIdleTime", "oracleIdleTime",
		"filterColdStarts", "filterPromoted", "filterIdleTime",
		"hybridColdStarts", "hybridPromoted", "hybridIdleTime",
	}, len(records), func(i int) []string {
		r := records[i]
		return []string{
			strconv.Itoa(r.FunctionNum),
			strconv.Itoa(r.Memory),
			strconv.Itoa(r.TotalInvocations),
			strconv.FormatFloat(r.TotalBusyTime, 'f', -1, 64),
			strconv.Itoa(r.AlwaysColdStarts),
			strconv.FormatFloat(r.AlwaysIdleTime, 'f', -1, 64),
			strconv.FormatFloat(r.OracleIdleTime, 'f', -1, 64),
			strconv.Itoa(r.FilterColdStarts),
			strconv.Itoa(r.FilterPromoted),
			strconv.FormatFloat(r.FilterIdleTime, 'f', -1, 64),
			strconv.Itoa(r.HybridColdStarts),
			strconv.Itoa(r.HybridPromoted),
			strconv.FormatFloat(r.HybridIdleTime, 'f', -1, 64),
		}
	})
}

func writeCSV(path string, header []string, n int, row func(i int) []string) {
	f, err := os.Create(path)
	if err != nil {
		log.Fatalf("unable to create %s: %v", path, err)
	}
	defer f.Close()

	w := csv.NewWriter(f)
	if err := w.Write(header); err != nil {
		log.Fatalf("unable to write header to %s: %v", path, err)
	}
	for i := 0; i < n; i++ {
		if err := w.Write(row(i)); err != nil {
			log.Fatalf("unable to write row to %s: %v", path, err)
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		log.Fatalf("unable to flush %s: %v", path, err)
	}
}
