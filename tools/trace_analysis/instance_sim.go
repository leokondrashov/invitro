package main

import (
	"container/heap"
	"math"
	"time"

	"github.com/vhive-serverless/loader/pkg/common"
)

// Instance is a single simulated function-instance's lifecycle record,
// produced by simulateInstances. It retains exactly the autoscaling
// semantics of generateInstanceTimeline/getColdStarts (single core per
// instance, cold start iff no idle instance is available, an idle
// instance is reclaimed T=keepalive seconds after it was last freed),
// but additionally tracks per-instance identity so reuse can be counted.
type Instance struct {
	ID                 int
	CreationTime       float64
	TerminationTime    float64
	InvocationCount    int
	BusyTime           float64
	IdleTime           float64
	CreatingInvocation int // index into the arrivals/runtimes series that caused this instance's cold start
}

type idleSlot struct {
	id        int
	idleSince float64
	expiry    float64
}

const instanceSimEps = 1e-9

// meanMemory returns a function's representative per-instance memory
// footprint: the mean memory value across all of its generated invocations.
// For Azure2019, each invocation independently samples its own memory
// quantile from the function's percentile distribution (see
// generateExecutionSpecs in pkg/generator/specification.go), so a single
// invocation's value (e.g. RuntimeSpecification[0]) is a noisy, effectively
// random stand-in for the function -- the mean is a stable, representative
// footprint, closer to how a real deployment provisions one memory size per
// function rather than per invocation. For Azure2021/IBM-format traces
// every invocation already carries the same constant value, so the mean
// equals it exactly.
func meanMemory(function *common.Function) int {
	spec := function.Specification.RuntimeSpecification
	if len(spec) == 0 {
		return 0
	}
	sum := 0
	for _, r := range spec {
		sum += r.Memory
	}
	return sum / len(spec)
}

// generateInvocationSeries flattens a function's IAT+runtime specification
// into raw (arrivalTime, runtime) pairs in seconds, using the exact same
// units and truncation rule as generateFunctionTimelineCompressed.
func generateInvocationSeries(function *common.Function, duration int, slowdown float64) (arrivals []float64, runtimes []float64) {
	IAT, runtimeSpecification := function.Specification.IAT, function.Specification.RuntimeSpecification
	arrivals = make([]float64, 0, len(IAT))
	runtimes = make([]float64, 0, len(IAT))

	sum := 0.0
	for iatIndex, iat := range IAT {
		if iatIndex >= len(runtimeSpecification) {
			break
		}

		sum += iat / float64(time.Second/time.Microsecond)
		if sum >= float64(duration*int(time.Minute/time.Second)) {
			break
		}

		runtime := float64(runtimeSpecification[iatIndex].Runtime) / float64(time.Second/time.Millisecond) * slowdown
		arrivals = append(arrivals, sum)
		runtimes = append(runtimes, runtime)
	}

	return arrivals, runtimes
}

// simulateInstances replays arrivals/runtimes against a per-function pool of
// concurrency-1 instances: an arriving invocation reuses the most recently
// freed idle instance that is already free (LIFO among currently-idle
// instances), or triggers a cold start (a brand new instance) if none is
// available; an idle instance is reclaimed keepalive seconds after it was
// freed, unless reused first. This is the mechanism described in the
// motivating simulator that generateInstanceTimeline/getColdStarts already
// implement in aggregate form (see instance_sim_test.go for an equivalence
// check against that aggregate model); here we retain per-instance identity.
//
// coldStart[i] reports whether arrivals[i] triggered the creation of a new
// instance ("excessive" traffic in the classifier from §3.1 when keepalive
// matches the reference keep-alive) rather than reusing one.
func simulateInstances(arrivals, runtimes []float64, keepalive float64) (instances []*Instance, coldStart []bool) {
	n := len(arrivals)
	coldStart = make([]bool, n)
	byID := make(map[int]*Instance)
	idle := make([]idleSlot, 0)
	nextID := 0

	for i := 0; i < n; i++ {
		t := arrivals[i]

		kept := idle[:0]
		for _, s := range idle {
			if s.expiry <= t+instanceSimEps {
				inst := byID[s.id]
				inst.TerminationTime = s.expiry
				inst.IdleTime += s.expiry - s.idleSince
			} else {
				kept = append(kept, s)
			}
		}
		idle = kept

		best := -1
		for idx, s := range idle {
			if s.idleSince <= t+instanceSimEps {
				if best == -1 || s.idleSince > idle[best].idleSince {
					best = idx
				}
			}
		}

		var id int
		if best != -1 {
			id = idle[best].id
			byID[id].IdleTime += t - idle[best].idleSince
			idle = append(idle[:best], idle[best+1:]...)
			coldStart[i] = false
		} else {
			id = nextID
			nextID++
			inst := &Instance{ID: id, CreationTime: t, CreatingInvocation: i}
			byID[id] = inst
			instances = append(instances, inst)
			coldStart[i] = true
		}

		inst := byID[id]
		inst.InvocationCount++
		inst.BusyTime += runtimes[i]
		end := t + runtimes[i]
		idle = append(idle, idleSlot{id: id, idleSince: end, expiry: end + keepalive})
	}

	for _, s := range idle {
		inst := byID[s.id]
		inst.TerminationTime = s.expiry
		inst.IdleTime += s.expiry - s.idleSince
	}

	return instances, coldStart
}

// ClippedTotals is the aggregate busy/idle instance-time actually elapsing
// within a reporting window [warmupSec, +inf), split by whether each
// instance is ever reused (>=2 invocations over its whole life, not just
// within the window).
type ClippedTotals struct {
	BusyTime      float64
	IdleReused    float64
	IdleSingleton float64
	ColdStarts    int
}

// clippedInstanceTotals is a pure accounting query -- unlike simulateInstances'
// per-instance Excessive classification (which legitimately excludes
// instances created before a warm-up cutoff, since the running median IAT
// needs history to be meaningful there), there is no such concern for total
// busy/idle instance-time: an instance created during warm-up that is still
// alive afterwards genuinely occupies memory during the reporting window
// and must be counted. So rather than dropping instances created before
// warmupSec outright (which would silently discard the in-window portion
// of exactly the long-lived, heavily-reused instances most likely to
// straddle the boundary, and bias the result toward idle/short-lived ones),
// this clips each instance's busy/idle contribution to the window,
// crediting only the portion at or after warmupSec, and keeps every
// instance that has any overlap with the window at all.
//
// coldStarts only counts arrivals at t>=warmupSec, matching how a cold
// start is itself an instantaneous event, not a time span to clip.
func clippedInstanceTotals(arrivals, runtimes []float64, keepalive, warmupSec float64) ClippedTotals {
	type instTotals struct {
		invocationCount int
		busy            float64
		idle            float64
	}

	n := len(arrivals)
	byID := make(map[int]*instTotals)
	idle := make([]idleSlot, 0)
	nextID := 0
	var res ClippedTotals

	clip := func(from, to float64) float64 {
		if to <= warmupSec {
			return 0
		}
		if from < warmupSec {
			from = warmupSec
		}
		return to - from
	}

	for i := 0; i < n; i++ {
		t := arrivals[i]

		kept := idle[:0]
		for _, s := range idle {
			if s.expiry <= t+instanceSimEps {
				byID[s.id].idle += clip(s.idleSince, s.expiry)
			} else {
				kept = append(kept, s)
			}
		}
		idle = kept

		best := -1
		for idx, s := range idle {
			if s.idleSince <= t+instanceSimEps {
				if best == -1 || s.idleSince > idle[best].idleSince {
					best = idx
				}
			}
		}

		var id int
		if best != -1 {
			id = idle[best].id
			byID[id].idle += clip(idle[best].idleSince, t)
			idle = append(idle[:best], idle[best+1:]...)
		} else {
			id = nextID
			nextID++
			byID[id] = &instTotals{}
			if t >= warmupSec {
				res.ColdStarts++
			}
		}

		inst := byID[id]
		inst.invocationCount++
		inst.busy += clip(t, t+runtimes[i])
		end := t + runtimes[i]
		idle = append(idle, idleSlot{id: id, idleSince: end, expiry: end + keepalive})
	}

	for _, s := range idle {
		byID[s.id].idle += clip(s.idleSince, s.expiry)
	}

	for _, inst := range byID {
		res.BusyTime += inst.busy
		if inst.invocationCount > 1 {
			res.IdleReused += inst.idle
		} else {
			res.IdleSingleton += inst.idle
		}
	}

	return res
}

// idleWindow is a pool slot's [idleSince, expiry) availability window, used
// by simulateFilteredPolicy where only aggregate busy/idle time is needed
// (not per-instance identity).
type idleWindow struct {
	idleSince, expiry float64
}

// PolicyResult summarizes a two-track policy simulation in aggregate:
// ColdStarts counts invocations that found no available Regular Instance;
// of those, Promoted counts how many became a poolable (reusable) Regular
// Instance rather than a disposable, single-use Emergency Instance.
type PolicyResult struct {
	BusyTime   float64
	IdleTime   float64
	ColdStarts int
	Promoted   int
}

// simulateFilteredPolicy implements WaveLink's §4.3 IAT-median filtering
// mechanism: reuse of an already-idle instance is unconditional (LIFO among
// currently-idle instances, exactly as in simulateInstances), but a cold
// start only becomes a poolable Regular Instance (reclaimed keepalive
// seconds after going idle, like any instance in simulateInstances) when
// promote(runningMedianIATSeconds) says so; otherwise it is treated as a
// disposable, single-use Emergency Instance that never joins the idle pool,
// so it contributes only its own execution time.
//
// promote(medianIAT)=true for every invocation reproduces simulateInstances'
// aggregate busy/idle totals exactly (the "always-promote" baseline);
// promote=false always reproduces the "never-promote" baseline (BusyTime
// only, ColdStarts==len(arrivals)).
//
// warmupSec excludes a leading warm-up period from the aggregated totals
// without affecting the simulation itself: the pool state (idle instances,
// the running median) is still built up from t=0, so decisions made just
// after warmupSec already reflect a warmed-up median IAT and pool -- only
// events (an invocation's busy time or cold-start count, an idle period's
// contribution) whose own defining timestamp falls before warmupSec are
// left out of the totals. An idle period is attributed by when it began
// (idleSince), so one that starts just before warmupSec and is reclaimed
// just after is excluded in full rather than split at the boundary.
func simulateFilteredPolicy(arrivals, runtimes, iatSeconds []float64, keepalive, warmupSec float64, promote func(medianIAT float64) bool) PolicyResult {
	var res PolicyResult
	idle := make([]idleWindow, 0)
	rm := &runningMedian{}

	for i := range arrivals {
		t := arrivals[i]
		rm.Add(iatSeconds[i])
		warm := t >= warmupSec

		kept := idle[:0]
		for _, s := range idle {
			if s.expiry <= t+instanceSimEps {
				if s.idleSince >= warmupSec {
					res.IdleTime += s.expiry - s.idleSince
				}
			} else {
				kept = append(kept, s)
			}
		}
		idle = kept

		best := -1
		for idx, s := range idle {
			if s.idleSince <= t+instanceSimEps {
				if best == -1 || s.idleSince > idle[best].idleSince {
					best = idx
				}
			}
		}

		reused := best != -1
		promoted := false
		if reused {
			s := idle[best]
			if s.idleSince >= warmupSec {
				res.IdleTime += t - s.idleSince
			}
			idle = append(idle[:best], idle[best+1:]...)
		} else {
			promoted = promote(rm.Median())
			if warm {
				res.ColdStarts++
				if promoted {
					res.Promoted++
				}
			}
		}

		if warm {
			res.BusyTime += runtimes[i]
		}
		if reused || promoted {
			end := t + runtimes[i]
			idle = append(idle, idleWindow{idleSince: end, expiry: end + keepalive})
		}
	}

	for _, s := range idle {
		if s.idleSince >= warmupSec {
			res.IdleTime += s.expiry - s.idleSince
		}
	}

	return res
}

// hybridFilterParams configures simulateHybridPolicy: a filter that starts
// from WaveLink's own median-IAT rule (§4.3) and additionally scales the
// effective keepalive threshold by each function's OWN running,
// Laplace-smoothed promote-hit-rate -- the fraction of ITS OWN promoted cold
// starts that have gone on to be reused at least once, learned online and
// causally (a real deployment could maintain this as a single hit/total
// counter pair per function, cheaper than the running-median-IAT structure
// §4.3 already requires). Functions with an above-(prior-)average hit rate
// become progressively easier to promote (a bigger effective keepalive);
// functions with a below-average one become progressively harder.
//
// K=0 makes the hybrid filter IDENTICAL to the plain median filter: scale()
// always returns 1 regardless of hit rate (math.Pow(x, 0) == 1), so the
// promote condition reduces to exactly medianIAT < keepalive. This lets K be
// swept starting from a value that is provably equivalent to the existing
// filter (see TestSimulateHybridPolicyZeroKMatchesFilteredPolicy), rather
// than comparing against a differently-shaped rule from the outset.
type hybridFilterParams struct {
	K                     float64 // sensitivity exponent; K=0 reproduces the plain median filter exactly
	MinScale, MaxScale    float64
	PriorHits, PriorTotal float64 // Laplace-smoothing prior; default rate = PriorHits/PriorTotal
}

// defaultHybridFilterParams returns hybridFilterParams with a 0.5
// default/prior hit rate (PriorHits=1, PriorTotal=2) and generous scale
// bounds, varying only K.
func defaultHybridFilterParams(k float64) hybridFilterParams {
	return hybridFilterParams{K: k, MinScale: 0.05, MaxScale: 20, PriorHits: 1, PriorTotal: 2}
}

// hybridIdleWindow is like idleWindow but additionally identifies which
// instance this idle stretch belongs to, so simulateHybridPolicy can resolve
// that instance's promote-hit-rate fate (reused vs never-reused) exactly
// once, at the earliest moment it is knowable -- not once per idle stretch of
// a multiply-reused instance.
type hybridIdleWindow struct {
	instanceID        int
	idleSince, expiry float64
}

// simulateHybridPolicy runs the SAME two-track pool simulation as
// simulateFilteredPolicy (idle reuse is unconditional; a cold start becomes a
// poolable Regular Instance iff promoted), but the promote decision
// additionally depends on the requesting function's own running hit-rate
// (see hybridFilterParams), resolved causally: an instance's fate is
// resolved as "reused" the first time it is reused (further reuses of the
// same instance do not recount), or as "never reused" if it is reclaimed
// unused -- whichever happens first -- exactly once per instance.
//
// warmupSec has the same meaning as in simulateFilteredPolicy: the pool
// state, running median, and hit-rate counters all still build up from t=0;
// only the reported totals are restricted to t>=warmupSec.
func simulateHybridPolicy(arrivals, runtimes, iatSeconds []float64, keepalive, warmupSec float64, p hybridFilterParams) PolicyResult {
	var res PolicyResult
	idle := make([]hybridIdleWindow, 0)
	resolved := make(map[int]bool)
	rm := &runningMedian{}
	nextID := 0
	var hits, total float64

	scale := func() float64 {
		hitRate := (hits + p.PriorHits) / (total + p.PriorTotal)
		s := math.Pow(hitRate/(p.PriorHits/p.PriorTotal), p.K)
		if s < p.MinScale {
			s = p.MinScale
		}
		if s > p.MaxScale {
			s = p.MaxScale
		}
		return s
	}

	resolve := func(instanceID int, wasReused bool) {
		if resolved[instanceID] {
			return
		}
		resolved[instanceID] = true
		total++
		if wasReused {
			hits++
		}
	}

	for i := range arrivals {
		t := arrivals[i]
		rm.Add(iatSeconds[i])
		warm := t >= warmupSec

		kept := idle[:0]
		for _, s := range idle {
			if s.expiry <= t+instanceSimEps {
				if s.idleSince >= warmupSec {
					res.IdleTime += s.expiry - s.idleSince
				}
				resolve(s.instanceID, false)
			} else {
				kept = append(kept, s)
			}
		}
		idle = kept

		best := -1
		for idx, s := range idle {
			if s.idleSince <= t+instanceSimEps {
				if best == -1 || s.idleSince > idle[best].idleSince {
					best = idx
				}
			}
		}

		reused := best != -1
		promoted := false
		var thisID int
		if reused {
			s := idle[best]
			if s.idleSince >= warmupSec {
				res.IdleTime += t - s.idleSince
			}
			resolve(s.instanceID, true)
			thisID = s.instanceID
			idle = append(idle[:best], idle[best+1:]...)
		} else {
			threshold := keepalive * scale()
			promoted = rm.Median() < threshold
			if warm {
				res.ColdStarts++
				if promoted {
					res.Promoted++
				}
			}
			if promoted {
				thisID = nextID
				nextID++
			}
		}

		if warm {
			res.BusyTime += runtimes[i]
		}
		if reused || promoted {
			end := t + runtimes[i]
			idle = append(idle, hybridIdleWindow{instanceID: thisID, idleSince: end, expiry: end + keepalive})
		}
	}

	for _, s := range idle {
		if s.idleSince >= warmupSec {
			res.IdleTime += s.expiry - s.idleSince
		}
	}

	return res
}

// runningMedian maintains the median of a float64 stream in O(log n) per
// insertion, using the standard two-heap technique.
type runningMedian struct {
	lo maxHeap
	hi minHeap
}

func (r *runningMedian) Add(v float64) {
	if r.lo.Len() == 0 || v <= r.lo[0] {
		heap.Push(&r.lo, v)
	} else {
		heap.Push(&r.hi, v)
	}

	if r.lo.Len() > r.hi.Len()+1 {
		heap.Push(&r.hi, heap.Pop(&r.lo))
	} else if r.hi.Len() > r.lo.Len() {
		heap.Push(&r.lo, heap.Pop(&r.hi))
	}
}

func (r *runningMedian) Median() float64 {
	if r.lo.Len() == 0 {
		return 0
	}
	if r.lo.Len() == r.hi.Len() {
		return (r.lo[0] + r.hi[0]) / 2
	}
	return r.lo[0]
}

type minHeap []float64

func (h minHeap) Len() int            { return len(h) }
func (h minHeap) Less(i, j int) bool  { return h[i] < h[j] }
func (h minHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *minHeap) Push(x interface{}) { *h = append(*h, x.(float64)) }
func (h *minHeap) Pop() interface{} {
	old := *h
	n := len(old)
	v := old[n-1]
	*h = old[:n-1]
	return v
}

type maxHeap []float64

func (h maxHeap) Len() int            { return len(h) }
func (h maxHeap) Less(i, j int) bool  { return h[i] > h[j] }
func (h maxHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *maxHeap) Push(x interface{}) { *h = append(*h, x.(float64)) }
func (h *maxHeap) Pop() interface{} {
	old := *h
	n := len(old)
	v := old[n-1]
	*h = old[:n-1]
	return v
}
