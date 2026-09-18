package main

import (
	"fmt"
	"math"
	"math/rand"
	"slices"
	"testing"
)

// aggregateColdStartsAndInstanceSeconds reproduces the existing aggregate
// autoscaling model (generateInstanceTimeline + getColdStarts) directly from
// raw (arrival, runtime) pairs, bypassing IAT/RuntimeSpecification plumbing,
// so it can be compared against simulateInstances on identical inputs.
func aggregateColdStartsAndInstanceSeconds(arrivals, runtimes []float64, keepalive int) (coldStarts int, instanceSeconds float64) {
	timeline := make([]TimelineEntry, 0, 2*len(arrivals))
	for i := range arrivals {
		timeline = append(timeline, TimelineEntry{Timestamp: arrivals[i], Concurrency: 1})
		timeline = append(timeline, TimelineEntry{Timestamp: arrivals[i] + runtimes[i], Concurrency: -1})
	}
	slices.SortFunc(timeline, func(a, b TimelineEntry) int {
		if a.Timestamp < b.Timestamp {
			return -1
		} else if a.Timestamp > b.Timestamp {
			return 1
		}
		return a.Concurrency - b.Concurrency
	})
	concurrency := 0
	for i := range timeline {
		concurrency += timeline[i].Concurrency
		timeline[i].Concurrency = concurrency
	}

	instanceTimeline := generateInstanceTimeline(timeline, keepalive)

	writer := make(chan float64, len(instanceTimeline)+1)
	go func() {
		defer close(writer)
		getColdStarts(instanceTimeline, writer)
	}()
	for range writer {
		coldStarts++
	}

	for i := 1; i < len(instanceTimeline); i++ {
		instanceSeconds += float64(instanceTimeline[i-1].Concurrency) * (instanceTimeline[i].Timestamp - instanceTimeline[i-1].Timestamp)
	}

	return coldStarts, instanceSeconds
}

func perInstanceColdStartsAndInstanceSeconds(arrivals, runtimes []float64, keepalive float64) (coldStarts int, instanceSeconds float64) {
	instances, cs := simulateInstances(arrivals, runtimes, keepalive)
	for _, ok := range cs {
		if ok {
			coldStarts++
		}
	}
	for _, inst := range instances {
		instanceSeconds += inst.TerminationTime - inst.CreationTime
		// BusyTime and IdleTime must independently account for the
		// instance's entire lifetime, including every intermediate idle
		// period of a multiply-reused instance -- not just its lifetime span.
		if got, want := inst.BusyTime+inst.IdleTime, inst.TerminationTime-inst.CreationTime; math.Abs(got-want) > 1e-6 {
			panic(fmt.Sprintf("instance %+v: busy+idle=%v, want %v", inst, got, want))
		}
	}
	return coldStarts, instanceSeconds
}

// TestSimulateInstancesMatchesAggregateModel verifies that adding per-instance
// identity tracking does not change the autoscaling decisions (cold-start
// count, total instance-alive-time) already implemented by
// generateInstanceTimeline/getColdStarts.
func TestSimulateInstancesMatchesAggregateModel(t *testing.T) {
	rng := rand.New(rand.NewSource(1))

	for trial := 0; trial < 200; trial++ {
		n := 1 + rng.Intn(40)
		arrivals := make([]float64, n)
		runtimes := make([]float64, n)
		sum := 0.0
		for i := 0; i < n; i++ {
			sum += rng.Float64() * 5
			arrivals[i] = sum
			runtimes[i] = rng.Float64() * 8
		}
		keepaliveInt := 1 + rng.Intn(10)
		keepalive := float64(keepaliveInt)

		aggColdStarts, aggSeconds := aggregateColdStartsAndInstanceSeconds(arrivals, runtimes, keepaliveInt)
		instColdStarts, instSeconds := perInstanceColdStartsAndInstanceSeconds(arrivals, runtimes, keepalive)

		if aggColdStarts != instColdStarts {
			t.Fatalf("trial %d: cold starts differ: aggregate=%d per-instance=%d (arrivals=%v runtimes=%v keepalive=%v)",
				trial, aggColdStarts, instColdStarts, arrivals, runtimes, keepalive)
		}
		if math.Abs(aggSeconds-instSeconds) > 1e-6 {
			t.Fatalf("trial %d: instance-seconds differ: aggregate=%v per-instance=%v (arrivals=%v runtimes=%v keepalive=%v)",
				trial, aggSeconds, instSeconds, arrivals, runtimes, keepalive)
		}
	}
}

func TestSimulateInstancesReuseBasics(t *testing.T) {
	// Two invocations of the same function, second arrives well within
	// keepalive of the first finishing: must reuse (no cold start).
	arrivals := []float64{0, 5}
	runtimes := []float64{1, 1}
	instances, coldStart := simulateInstances(arrivals, runtimes, 10)
	if len(instances) != 1 {
		t.Fatalf("expected 1 instance, got %d", len(instances))
	}
	if coldStart[0] != true || coldStart[1] != false {
		t.Fatalf("expected [cold, warm], got %v", coldStart)
	}
	if instances[0].InvocationCount != 2 {
		t.Fatalf("expected instance reused twice, got %d", instances[0].InvocationCount)
	}

	// Second arrives after keepalive has elapsed: must cold start again.
	instances2, coldStart2 := simulateInstances(arrivals, runtimes, 2)
	if len(instances2) != 2 {
		t.Fatalf("expected 2 instances, got %d", len(instances2))
	}
	if coldStart2[0] != true || coldStart2[1] != true {
		t.Fatalf("expected [cold, cold], got %v", coldStart2)
	}
}

func TestSimulateInstancesDoesNotReuseWhileBusy(t *testing.T) {
	// Instance created at t=0 runs until t=10; a second invocation arrives
	// at t=1, well before the first finishes, so it must cold start even
	// though the first instance's eventual idle slot (created after it
	// finishes at t=10) would nominally still be "unexpired".
	arrivals := []float64{0, 1}
	runtimes := []float64{10, 1}
	instances, coldStart := simulateInstances(arrivals, runtimes, 100)
	if len(instances) != 2 {
		t.Fatalf("expected 2 instances (no premature reuse), got %d: %+v", len(instances), instances)
	}
	if coldStart[0] != true || coldStart[1] != true {
		t.Fatalf("expected both invocations to cold start, got %v", coldStart)
	}
}

func TestSimulateFilteredPolicyAlwaysPromoteMatchesBaseline(t *testing.T) {
	rng := rand.New(rand.NewSource(2))

	for trial := 0; trial < 50; trial++ {
		n := 1 + rng.Intn(40)
		arrivals := make([]float64, n)
		runtimes := make([]float64, n)
		iats := make([]float64, n)
		sum := 0.0
		for i := 0; i < n; i++ {
			gap := rng.Float64() * 5
			sum += gap
			arrivals[i] = sum
			runtimes[i] = rng.Float64() * 8
			iats[i] = gap
		}
		keepalive := float64(1 + rng.Intn(10))

		instances, coldStart := simulateInstances(arrivals, runtimes, keepalive)
		var wantBusy, wantIdle float64
		var wantColdStarts int
		for _, inst := range instances {
			wantBusy += inst.BusyTime
			wantIdle += inst.IdleTime
		}
		for _, ok := range coldStart {
			if ok {
				wantColdStarts++
			}
		}

		got := simulateFilteredPolicy(arrivals, runtimes, iats, keepalive, 0, func(float64) bool { return true })
		if math.Abs(got.BusyTime-wantBusy) > 1e-6 || math.Abs(got.IdleTime-wantIdle) > 1e-6 || got.ColdStarts != wantColdStarts || got.Promoted != wantColdStarts {
			t.Fatalf("trial %d: always-promote mismatch: got %+v, want busy=%v idle=%v coldStarts=%d",
				trial, got, wantBusy, wantIdle, wantColdStarts)
		}

		never := simulateFilteredPolicy(arrivals, runtimes, iats, keepalive, 0, func(float64) bool { return false })
		var totalRuntime float64
		for _, r := range runtimes {
			totalRuntime += r
		}
		if math.Abs(never.BusyTime-totalRuntime) > 1e-6 || never.IdleTime != 0 || never.ColdStarts != n || never.Promoted != 0 {
			t.Fatalf("trial %d: never-promote mismatch: got %+v, want busy=%v coldStarts=%d", trial, never, totalRuntime, n)
		}
	}
}

func TestClippedInstanceTotalsMatchesSimulateInstancesAtZeroWarmup(t *testing.T) {
	rng := rand.New(rand.NewSource(3))

	for trial := 0; trial < 100; trial++ {
		n := 1 + rng.Intn(40)
		arrivals := make([]float64, n)
		runtimes := make([]float64, n)
		sum := 0.0
		for i := 0; i < n; i++ {
			sum += rng.Float64() * 5
			arrivals[i] = sum
			runtimes[i] = rng.Float64() * 8
		}
		keepalive := float64(1 + rng.Intn(10))

		instances, coldStart := simulateInstances(arrivals, runtimes, keepalive)
		var wantBusy, wantIdleReused, wantIdleSingleton float64
		var wantColdStarts int
		for _, inst := range instances {
			wantBusy += inst.BusyTime
			if inst.InvocationCount > 1 {
				wantIdleReused += inst.IdleTime
			} else {
				wantIdleSingleton += inst.IdleTime
			}
		}
		for _, ok := range coldStart {
			if ok {
				wantColdStarts++
			}
		}

		got := clippedInstanceTotals(arrivals, runtimes, keepalive, 0)
		if math.Abs(got.BusyTime-wantBusy) > 1e-6 || math.Abs(got.IdleReused-wantIdleReused) > 1e-6 ||
			math.Abs(got.IdleSingleton-wantIdleSingleton) > 1e-6 || got.ColdStarts != wantColdStarts {
			t.Fatalf("trial %d: got %+v, want busy=%v idleReused=%v idleSingleton=%v coldStarts=%d",
				trial, got, wantBusy, wantIdleReused, wantIdleSingleton, wantColdStarts)
		}
	}
}

func TestClippedInstanceTotalsClipsAtBoundary(t *testing.T) {
	// Single instance, reused once, keepalive=100 so it idles the whole
	// time between: created at t=0 (busy 0-1), idle 1-10, reused at t=10
	// (busy 10-11), then idles forever after (reclaimed at t=111).
	arrivals := []float64{0, 10}
	runtimes := []float64{1, 1}

	// warmup=5 falls inside the first idle period [1,10): only the
	// portion from 5 to 10 (5 seconds) should count, not the full 9.
	got := clippedInstanceTotals(arrivals, runtimes, 100, 5)
	wantIdle := (10 - 5.0) + 100 // clipped first idle gap + full trailing idle-until-reclaim
	if math.Abs(got.IdleReused-wantIdle) > 1e-9 {
		t.Errorf("IdleReused = %v, want %v (clipped at the warmup boundary)", got.IdleReused, wantIdle)
	}
	if got.BusyTime != 1 {
		// Only the invocation at t=10 (busy 10-11) is at/after warmup=5;
		// the one at t=0 is excluded entirely (it doesn't straddle 5).
		t.Errorf("BusyTime = %v, want 1", got.BusyTime)
	}
	if got.ColdStarts != 0 {
		t.Errorf("ColdStarts = %v, want 0 (the only cold start was at t=0, before warmup)", got.ColdStarts)
	}

	// warmup=0.5 falls inside the first BUSY period [0,1): true clipping
	// credits the 0.5s of that invocation occurring at/after warmup.
	got2 := clippedInstanceTotals(arrivals, runtimes, 100, 0.5)
	if math.Abs(got2.BusyTime-1.5) > 1e-9 {
		t.Errorf("BusyTime = %v, want 1.5 (0.5s clipped from the first invocation + all of the second)", got2.BusyTime)
	}
}

func TestSimulateFilteredPolicyWarmup(t *testing.T) {
	// Four invocations of the same function, always-promote, keepalive=100
	// (comfortably longer than every gap, so every invocation after the
	// first reuses the same instance -- no cold starts, no idle
	// reclamation, only one idle period ever opens, at the very end).
	arrivals := []float64{0, 10, 20, 30}
	runtimes := []float64{1, 1, 1, 1}
	iats := []float64{0, 10, 10, 10}
	always := func(float64) bool { return true }

	// warmup beyond every arrival: nothing at all should be counted,
	// even though the (single) cold start and all busy time occur before
	// warmupSec -- the pool state still advances, but every event is
	// excluded from the totals.
	beyond := simulateFilteredPolicy(arrivals, runtimes, iats, 100, 1000, always)
	if beyond.BusyTime != 0 || beyond.ColdStarts != 0 || beyond.Promoted != 0 || beyond.IdleTime != 0 {
		t.Fatalf("warmup beyond all arrivals: got %+v, want all-zero", beyond)
	}

	// warmup=0 must exactly match the no-warmup baseline already verified
	// in TestSimulateFilteredPolicyAlwaysPromoteMatchesBaseline.
	noWarmup := simulateFilteredPolicy(arrivals, runtimes, iats, 100, 0, always)
	if noWarmup.BusyTime != 4 || noWarmup.ColdStarts != 1 || noWarmup.Promoted != 1 {
		t.Fatalf("warmup=0: got %+v, want busy=4 coldStarts=1 promoted=1", noWarmup)
	}

	// warmup=15: excludes the cold start at t=0 (BusyTime/ColdStarts only
	// count arrivals at t>=15, i.e. the invocations at t=20 and t=30) but
	// the pool state (the instance created at t=0) still carries over, so
	// those two later invocations are still warm reuses, not new cold
	// starts.
	partial := simulateFilteredPolicy(arrivals, runtimes, iats, 100, 15, always)
	if partial.BusyTime != 2 {
		t.Errorf("warmup=15: BusyTime = %v, want 2 (only t=20,30 counted)", partial.BusyTime)
	}
	if partial.ColdStarts != 0 {
		t.Errorf("warmup=15: ColdStarts = %v, want 0 (the only cold start was at t=0, before warmup)", partial.ColdStarts)
	}
}

// TestSimulateHybridPolicyZeroKMatchesFilteredPolicy verifies that the
// hybrid filter's K=0 case is not merely "close to" but IDENTICAL to
// WaveLink's plain median-IAT filter, on the same random inputs already used
// to exercise simulateFilteredPolicy.
func TestSimulateHybridPolicyZeroKMatchesFilteredPolicy(t *testing.T) {
	rng := rand.New(rand.NewSource(4))

	for trial := 0; trial < 50; trial++ {
		n := 1 + rng.Intn(40)
		arrivals := make([]float64, n)
		runtimes := make([]float64, n)
		iats := make([]float64, n)
		sum := 0.0
		for i := 0; i < n; i++ {
			gap := rng.Float64() * 5
			sum += gap
			arrivals[i] = sum
			runtimes[i] = rng.Float64() * 8
			iats[i] = gap
		}
		keepalive := float64(1 + rng.Intn(10))
		warmup := rng.Float64() * sum

		want := simulateFilteredPolicy(arrivals, runtimes, iats, keepalive, warmup, func(medianIAT float64) bool {
			return medianIAT < keepalive
		})
		got := simulateHybridPolicy(arrivals, runtimes, iats, keepalive, warmup, defaultHybridFilterParams(0))

		if math.Abs(got.BusyTime-want.BusyTime) > 1e-6 || math.Abs(got.IdleTime-want.IdleTime) > 1e-6 ||
			got.ColdStarts != want.ColdStarts || got.Promoted != want.Promoted {
			t.Fatalf("trial %d: K=0 hybrid mismatch: got %+v, want %+v (arrivals=%v runtimes=%v keepalive=%v warmup=%v)",
				trial, got, want, arrivals, runtimes, keepalive, warmup)
		}
	}
}

// TestSimulateHybridPolicyRewardsHighReuseFunctions checks the basic shape of
// the K>0 behavior: a function whose promoted instances are ALWAYS reused
// should end up promoted at least as often (never less) as the plain median
// filter once its hit-rate has warmed up, since its effective keepalive
// threshold can only grow (scale() >= 1 once hitRate exceeds the 0.5 prior).
func TestSimulateHybridPolicyRewardsHighReuseFunctions(t *testing.T) {
	// A bursty function: long gaps (justifying promotion only rarely under
	// the plain filter) but whenever a Regular Instance IS created, it
	// always gets reused shortly after -- so its true hit rate is high.
	// Repeat a (cold start far in the future, quick reuse) pattern.
	var arrivals, runtimes, iats []float64
	t0 := 0.0
	for i := 0; i < 30; i++ {
		gap := 200.0 // far longer than keepalive -> looks "excessive" by median IAT alone
		t0 += gap
		arrivals = append(arrivals, t0)
		runtimes = append(runtimes, 1)
		iats = append(iats, gap)

		t0 += 5 // quick reuse, well within keepalive
		arrivals = append(arrivals, t0)
		runtimes = append(runtimes, 1)
		iats = append(iats, 5)
	}
	keepalive := 60.0

	plain := simulateHybridPolicy(arrivals, runtimes, iats, keepalive, 0, defaultHybridFilterParams(0))
	boosted := simulateHybridPolicy(arrivals, runtimes, iats, keepalive, 0, defaultHybridFilterParams(4))

	if boosted.Promoted < plain.Promoted {
		t.Errorf("K=4 promoted fewer cold starts (%d) than K=0 (%d) for a function whose promotions are always reused; expected K>0 to promote at least as often once hit-rate warms up",
			boosted.Promoted, plain.Promoted)
	}
}

func TestRunningMedian(t *testing.T) {
	tests := []struct {
		values []float64
		want   []float64
	}{
		{[]float64{5}, []float64{5}},
		{[]float64{5, 1}, []float64{5, 3}},
		{[]float64{5, 1, 3}, []float64{5, 3, 3}},
		{[]float64{1, 2, 3, 4, 5}, []float64{1, 1.5, 2, 2.5, 3}},
		{[]float64{5, 4, 3, 2, 1}, []float64{5, 4.5, 4, 3.5, 3}},
	}
	for _, test := range tests {
		rm := &runningMedian{}
		for i, v := range test.values {
			rm.Add(v)
			if got := rm.Median(); math.Abs(got-test.want[i]) > 1e-9 {
				t.Errorf("values=%v after adding %v: median=%v, want %v", test.values, v, got, test.want[i])
			}
		}
	}
}
