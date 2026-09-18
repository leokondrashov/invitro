package main

import "math"

// This file generalizes the single hard-coded promotion rule of
// simulateFilteredPolicy (WaveLink's §4.3 median-IAT filter) into a pluggable
// predictor interface, so that alternative answers to the question the filter
// actually asks -- "is the Regular Instance this cold start is about to create
// going to be reused, or is it about to sit idle until the keep-alive
// reclaims it?" -- can be simulated under identical accounting and compared
// against each other, against the paper's own filter, and against oracles that
// bound what any predictor could achieve.

// invocationContext is everything a promotionPolicy may look at when
// invocation i of a function arrives. Every field except RuntimeSec is
// strictly causal (knowable at ArrivalSec by a load balancer that has seen
// only this function's past traffic), so a policy built from them could run
// in a real Load Balancer. RuntimeSec is the exception -- a real system does
// not know an invocation's duration until it finishes -- and is supplied only
// because the oracle policies in this file need it; a causal policy must not
// read it.
type invocationContext struct {
	Index      int
	ArrivalSec float64
	IATSec     float64 // gap since this function's previous invocation (0 for the first)
	RuntimeSec float64 // NOT causally available; oracles only
	InFlight   int     // this function's invocations already executing when this one arrives
	IdlePool   int     // this function's instances currently idle-but-retained
}

// promotionPolicy decides, at each cold start, whether the instance created
// to serve it becomes a poolable Regular Instance (kept for keepalive seconds
// after it goes idle, so later invocations can reuse it) or a disposable
// single-use Emergency Instance (contributing execution time only, never idle
// memory). This is exactly the decision §4.3's IAT filter makes.
type promotionPolicy interface {
	// Name identifies the policy in the output CSV.
	Name() string
	// Observe is called once per invocation, in arrival order, BEFORE
	// Promote is consulted for that same invocation -- so a policy sees each
	// invocation exactly once and may only accumulate state from the past.
	Observe(ctx invocationContext)
	// Promote is called only for invocations that found no available Regular
	// Instance, i.e. the ones that WaveLink routes to the expedited track and
	// that the filter must classify.
	Promote(ctx invocationContext) bool
	// Resolve reports the eventual fate of one previously promoted instance
	// -- reused at least once, or reclaimed without ever being reused -- at
	// the earliest moment that fate is knowable. Policies that do not learn
	// from feedback ignore it.
	Resolve(reused bool)
}

// policyIdleWindow is an idle stretch of one poolable instance, tagged with
// the instance's identity so a learning policy's Resolve can be called
// exactly once per instance (not once per idle stretch of a reused one).
type policyIdleWindow struct {
	instanceID        int
	idleSince, expiry float64
}

// retentionPolicy is an optional interface a promotionPolicy may also
// implement to control how long an instance is retained once it goes idle,
// instead of always using the pool-wide keep-alive. It exists so that
// mechanisms which act on retention rather than on the create/don't-create
// decision -- a shorter keep-alive for everyone (the knob §7.4 already
// sweeps), or a short probation only for instances that have not yet proved
// themselves -- can be measured on exactly the same footing as the filters.
type retentionPolicy interface {
	// Retention is the keep-alive to grant an instance that is going idle
	// now; proven reports whether it has already been reused at least once.
	Retention(keepalive float64, proven bool) float64
}

// simulatePolicy replays one function's arrivals against a pool governed by
// the supplied promotionPolicy. The mechanics are identical to
// simulateFilteredPolicy -- reuse of an already-idle Regular Instance is
// unconditional and LIFO, a promoted instance is reclaimed keepalive seconds
// after it goes idle, a non-promoted cold start contributes execution time
// only -- so results are directly comparable to the existing filter numbers.
//
// warmupSec follows the same convention as simulateFilteredPolicy: the pool,
// and every predictor's internal state, still build up from t=0; only events
// whose own timestamp falls at or after warmupSec enter the returned totals.
func simulatePolicy(arrivals, runtimes, iatSeconds []float64, keepalive, warmupSec float64, p promotionPolicy) PolicyResult {
	var res PolicyResult
	idle := make([]policyIdleWindow, 0)
	inFlight := make([]float64, 0) // end times of invocations still executing
	resolved := make(map[int]bool)
	proven := make(map[int]bool) // instances that have been reused at least once
	nextID := 0

	// A retentionPolicy may keep instances for other than the pool-wide
	// keepalive; every other policy uses keepalive throughout.
	rp, hasRetention := p.(retentionPolicy)
	retention := func(instanceID int) float64 {
		if !hasRetention {
			return keepalive
		}
		return rp.Retention(keepalive, proven[instanceID])
	}

	for i := range arrivals {
		t := arrivals[i]

		// Retire finished executions so InFlight reflects only invocations
		// still running at t.
		keptFlight := inFlight[:0]
		for _, end := range inFlight {
			if end > t+instanceSimEps {
				keptFlight = append(keptFlight, end)
			}
		}
		inFlight = keptFlight

		// Reclaim expired idle instances. An instance whose idle stretch
		// expires without being reused has its fate settled here.
		kept := idle[:0]
		for _, s := range idle {
			if s.expiry <= t+instanceSimEps {
				if s.idleSince >= warmupSec {
					res.IdleTime += s.expiry - s.idleSince
				}
				if !resolved[s.instanceID] {
					resolved[s.instanceID] = true
					p.Resolve(false)
				}
			} else {
				kept = append(kept, s)
			}
		}
		idle = kept

		ctx := invocationContext{
			Index:      i,
			ArrivalSec: t,
			IATSec:     iatSeconds[i],
			RuntimeSec: runtimes[i],
			InFlight:   len(inFlight),
			IdlePool:   len(idle),
		}
		p.Observe(ctx)

		best := -1
		for idx, s := range idle {
			if s.idleSince <= t+instanceSimEps {
				if best == -1 || s.idleSince > idle[best].idleSince {
					best = idx
				}
			}
		}

		warm := t >= warmupSec
		reused := best != -1
		promoted := false
		var thisID int
		if reused {
			s := idle[best]
			if s.idleSince >= warmupSec {
				res.IdleTime += t - s.idleSince
			}
			// First reuse settles this instance's fate favourably, and ends
			// its probation if it was on one.
			if !resolved[s.instanceID] {
				resolved[s.instanceID] = true
				p.Resolve(true)
			}
			proven[s.instanceID] = true
			thisID = s.instanceID
			idle = append(idle[:best], idle[best+1:]...)
		} else {
			promoted = p.Promote(ctx)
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
		end := t + runtimes[i]
		inFlight = append(inFlight, end)
		if reused || promoted {
			idle = append(idle, policyIdleWindow{instanceID: thisID, idleSince: end, expiry: end + retention(thisID)})
		}
	}

	for _, s := range idle {
		if s.idleSince >= warmupSec {
			res.IdleTime += s.expiry - s.idleSince
		}
	}

	return res
}

// IdleDecomposition splits the always-promote baseline's idle instance-time
// into the three parts that differ in whether -- and how -- a perfect
// predictor could remove them:
//
//   - SingletonTrailing: idle time of instances that are never reused at all.
//     Not creating these as Regular Instances removes this time with NO
//     effect on anything else (a never-reused instance is, by construction,
//     never the one a later invocation picks up), so this is exactly the
//     memory a perfect "don't create it" filter -- the mechanism of §4.3 --
//     can save at zero extra cold starts.
//   - ReusedTrailing: the final idle stretch of an instance that WAS reused,
//     i.e. the keep-alive window it burns after serving its last invocation.
//     A filter cannot remove this (the instance had to exist), but a perfect
//     predictive scale-DOWN -- terminating an instance the moment its last
//     invocation completes -- could, also at zero extra cold starts.
//   - ReusedInterUse: idle time between two invocations that the same
//     instance actually served. This is the irreducible cost of keeping an
//     instance warm for a reuse that genuinely happens; removing it always
//     costs an extra cold start.
type IdleDecomposition struct {
	SingletonTrailing float64
	ReusedTrailing    float64
	ReusedInterUse    float64
}

// idleDecomposition computes the split above, using the same warm-up clipping
// convention as clippedInstanceTotals so the three parts sum to that
// function's IdleSingleton+IdleReused.
func idleDecomposition(arrivals, runtimes []float64, keepalive, warmupSec float64) IdleDecomposition {
	type stretch struct {
		instanceID        int
		idleSince, expiry float64
		trailing          bool
	}

	// Per instance: how many invocations it served, plus each idle stretch it
	// opened, classified as trailing (ended by reclamation or still open at
	// the end of the trace) or inter-use (ended by an actual reuse).
	invocations := map[int]int{}
	stretches := make([]stretch, 0, len(arrivals))
	idle := make([]stretch, 0)
	nextID := 0

	clip := func(from, to float64) float64 {
		if to <= warmupSec {
			return 0
		}
		if from < warmupSec {
			from = warmupSec
		}
		return to - from
	}

	for i := range arrivals {
		t := arrivals[i]

		kept := idle[:0]
		for _, s := range idle {
			if s.expiry <= t+instanceSimEps {
				s.trailing = true // reclaimed unused: this was its last stretch
				stretches = append(stretches, s)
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
			s := idle[best]
			s.expiry = t // the stretch ends at the reuse, not at the expiry
			s.trailing = false
			stretches = append(stretches, s)
			id = s.instanceID
			idle = append(idle[:best], idle[best+1:]...)
		} else {
			id = nextID
			nextID++
		}

		invocations[id]++
		end := t + runtimes[i]
		idle = append(idle, stretch{instanceID: id, idleSince: end, expiry: end + keepalive})
	}
	for _, s := range idle {
		s.trailing = true
		stretches = append(stretches, s)
	}

	var res IdleDecomposition
	for _, s := range stretches {
		d := clip(s.idleSince, s.expiry)
		switch {
		case invocations[s.instanceID] <= 1:
			res.SingletonTrailing += d
		case s.trailing:
			res.ReusedTrailing += d
		default:
			res.ReusedInterUse += d
		}
	}
	return res
}

// ---------------------------------------------------------------------------
// Reference policies (not predictors: baselines and bounds)
// ---------------------------------------------------------------------------

// constantPolicy promotes every cold start (the always-promote baseline, i.e.
// a system with no filter at all) or none of them (the never-promote baseline,
// i.e. every instance is a single-use Emergency Instance).
type constantPolicy struct {
	name string
	v    bool
}

func (p *constantPolicy) Name() string                   { return p.name }
func (p *constantPolicy) Observe(invocationContext)      {}
func (p *constantPolicy) Promote(invocationContext) bool { return p.v }
func (p *constantPolicy) Resolve(bool)                   {}

// reuseOraclePolicy promotes a cold start iff the always-promote baseline
// shows that the instance created for that invocation goes on to be reused.
// Because a never-reused instance is never the instance any later invocation
// picks up, dropping exactly those leaves every reuse in place: this policy
// reproduces the baseline's cold-start count exactly while paying only the
// idle time of instances that earn it. It is therefore the bound on what ANY
// promotion filter can save without sacrificing performance.
type reuseOraclePolicy struct {
	wouldBeReused []bool
}

func (p *reuseOraclePolicy) Name() string              { return "oracle_reuse" }
func (p *reuseOraclePolicy) Observe(invocationContext) {}
func (p *reuseOraclePolicy) Resolve(bool)              {}
func (p *reuseOraclePolicy) Promote(ctx invocationContext) bool {
	if ctx.Index < len(p.wouldBeReused) {
		return p.wouldBeReused[ctx.Index]
	}
	return true
}

// newReuseOraclePolicy derives the per-invocation lookahead flags from an
// always-promote run at the same keepalive.
func newReuseOraclePolicy(arrivals, runtimes []float64, keepalive float64) *reuseOraclePolicy {
	instances, coldStart := simulateInstances(arrivals, runtimes, keepalive)
	flags := make([]bool, len(arrivals))
	instIdx := 0
	for i := range arrivals {
		if !coldStart[i] {
			continue
		}
		flags[i] = instances[instIdx].InvocationCount > 1
		instIdx++
	}
	return &reuseOraclePolicy{wouldBeReused: flags}
}

// nextGapOraclePolicy promotes iff this function's NEXT invocation arrives
// before the instance being created would expire. It is the perfect version
// of the question every IAT-based predictor in this file estimates ("will the
// next gap be shorter than the keep-alive?"), so the distance between it and
// oracle_reuse measures how much of the achievable saving is out of reach of
// next-gap reasoning alone (e.g. because the next invocation arrives while
// this instance is still busy and is served by a different one).
type nextGapOraclePolicy struct {
	arrivals, runtimes []float64
	keepalive          float64
}

func (p *nextGapOraclePolicy) Name() string              { return "oracle_next_gap" }
func (p *nextGapOraclePolicy) Observe(invocationContext) {}
func (p *nextGapOraclePolicy) Resolve(bool)              {}
func (p *nextGapOraclePolicy) Promote(ctx invocationContext) bool {
	next := ctx.Index + 1
	if next >= len(p.arrivals) {
		return false
	}
	return p.arrivals[next] <= ctx.ArrivalSec+ctx.RuntimeSec+p.keepalive+instanceSimEps
}

// ---------------------------------------------------------------------------
// Causal predictors
// ---------------------------------------------------------------------------

// medianIATPolicy is WaveLink's own §4.3 filter when Scale==1: promote iff the
// function's running median IAT is below the keep-alive. Scale != 1 retunes
// that single threshold (Scale<1 is stricter, Scale>1 more permissive) and is
// how this analysis distinguishes "a genuinely better signal" from "the same
// signal at a different operating point".
type medianIATPolicy struct {
	name      string
	keepalive float64
	scale     float64
	rm        runningMedian
}

func (p *medianIATPolicy) Name() string { return p.name }
func (p *medianIATPolicy) Observe(ctx invocationContext) {
	p.rm.Add(ctx.IATSec)
}
func (p *medianIATPolicy) Promote(invocationContext) bool {
	return p.rm.Median() < p.keepalive*p.scale
}
func (p *medianIATPolicy) Resolve(bool) {}

// lastIATPolicy promotes iff the single most recent gap was shorter than the
// keep-alive -- the cheapest possible estimator of the next gap, with no
// history at all. Under bursty traffic recency can beat a long-run median,
// which is exactly what this tests.
type lastIATPolicy struct {
	keepalive float64
	last      float64
	seen      bool
}

func (p *lastIATPolicy) Name() string { return "last_iat" }
func (p *lastIATPolicy) Observe(ctx invocationContext) {
	p.last = ctx.IATSec
	p.seen = true
}
func (p *lastIATPolicy) Promote(invocationContext) bool { return p.seen && p.last < p.keepalive }
func (p *lastIATPolicy) Resolve(bool)                   {}

// ewmaIATPolicy promotes iff an exponentially weighted moving average of the
// IAT is below the keep-alive: a tunable middle ground between last_iat
// (alpha=1, all recency) and the running median (all history, no recency).
type ewmaIATPolicy struct {
	name      string
	keepalive float64
	alpha     float64
	ewma      float64
	seen      bool
}

func (p *ewmaIATPolicy) Name() string { return p.name }
func (p *ewmaIATPolicy) Observe(ctx invocationContext) {
	if !p.seen {
		p.ewma = ctx.IATSec
		p.seen = true
		return
	}
	p.ewma = p.alpha*ctx.IATSec + (1-p.alpha)*p.ewma
}
func (p *ewmaIATPolicy) Promote(invocationContext) bool { return p.seen && p.ewma < p.keepalive }
func (p *ewmaIATPolicy) Resolve(bool)                   {}

// windowIATPolicy promotes iff at least Theta of this function's last Window
// inter-arrival gaps were shorter than the keep-alive. It generalizes the
// §4.3 filter along two axes at once: Theta is the filtering percentile
// (Theta=0.5 is the median rule), and Window bounds how far back the estimate
// looks, so a function that has just started arriving frequently is not held
// back by hours of old, sparse history.
type windowIATPolicy struct {
	name      string
	keepalive float64
	window    int
	theta     float64
	recent    []float64
}

func (p *windowIATPolicy) Name() string { return p.name }
func (p *windowIATPolicy) Observe(ctx invocationContext) {
	p.recent = append(p.recent, ctx.IATSec)
	if len(p.recent) > p.window {
		p.recent = p.recent[len(p.recent)-p.window:]
	}
}
func (p *windowIATPolicy) Promote(invocationContext) bool {
	if len(p.recent) == 0 {
		return false
	}
	below := 0
	for _, v := range p.recent {
		if v < p.keepalive {
			below++
		}
	}
	return float64(below)/float64(len(p.recent)) >= p.theta
}
func (p *windowIATPolicy) Resolve(bool) {}

// hitRatePolicy is the feedback-driven filter: it starts from the median-IAT
// rule and scales the effective keep-alive threshold by the function's own
// running, Laplace-smoothed promote-hit-rate (the share of its own promoted
// instances that were reused). K=0 reduces it exactly to the median rule.
// Identical in behaviour to simulateHybridPolicy, re-expressed as a policy.
type hitRatePolicy struct {
	name      string
	keepalive float64
	params    hybridFilterParams
	rm        runningMedian
	hits, tot float64
}

func (p *hitRatePolicy) Name() string { return p.name }
func (p *hitRatePolicy) Observe(ctx invocationContext) {
	p.rm.Add(ctx.IATSec)
}
func (p *hitRatePolicy) Promote(invocationContext) bool {
	hitRate := (p.hits + p.params.PriorHits) / (p.tot + p.params.PriorTotal)
	s := math.Pow(hitRate/(p.params.PriorHits/p.params.PriorTotal), p.params.K)
	if s < p.params.MinScale {
		s = p.params.MinScale
	}
	if s > p.params.MaxScale {
		s = p.params.MaxScale
	}
	return p.rm.Median() < p.keepalive*s
}
func (p *hitRatePolicy) Resolve(reused bool) {
	p.tot++
	if reused {
		p.hits++
	}
}

// concurrencyPolicy is not an IAT predictor at all: it promotes only up to the
// function's own typical concurrency, and serves everything above that with
// Emergency Instances. The intuition is §3.1's own dichotomy -- the base load
// a function always carries is sustainable and worth pooling, while the peak
// above it is the excessive burst that will not be there a minute later. It
// needs no timing history, only a running median of observed concurrency.
type concurrencyPolicy struct {
	name string
	rm   runningMedian
}

func (p *concurrencyPolicy) Name() string { return p.name }
func (p *concurrencyPolicy) Observe(ctx invocationContext) {
	p.rm.Add(float64(ctx.InFlight + 1))
}
func (p *concurrencyPolicy) Promote(ctx invocationContext) bool {
	typical := math.Max(1, math.Round(p.rm.Median()))
	return float64(ctx.InFlight+1) <= typical
}
func (p *concurrencyPolicy) Resolve(bool) {}

// burstConfirmPolicy withholds promotion until a burst proves itself: it
// promotes only when this function has produced at least MinCount cold starts
// (including the current one) within the last Window seconds. A lone spike
// after a quiet period therefore gets a disposable Emergency Instance, and
// only traffic that keeps coming earns a Regular Instance -- the
// "confirm the trend" idea from §3.2.2, applied to the filter rather than to
// the autoscaler.
type burstConfirmPolicy struct {
	name     string
	window   float64
	minCount int
	recent   []float64 // arrival times of recent cold starts
}

func (p *burstConfirmPolicy) Name() string              { return p.name }
func (p *burstConfirmPolicy) Observe(invocationContext) {}
func (p *burstConfirmPolicy) Resolve(bool)              {}
func (p *burstConfirmPolicy) Promote(ctx invocationContext) bool {
	cutoff := ctx.ArrivalSec - p.window
	kept := p.recent[:0]
	for _, t := range p.recent {
		if t >= cutoff {
			kept = append(kept, t)
		}
	}
	p.recent = append(kept, ctx.ArrivalSec)
	return len(p.recent) >= p.minCount
}

// probationPolicy pools EVERY cold start -- it makes no prediction at all --
// but grants a fresh instance only Divisor-th of the keep-alive until it has
// proved itself by being reused once, after which it is retained for the full
// keep-alive like any other Regular Instance. Where the §4.3 filter tries to
// guess in advance which instances are not worth creating, this simply makes
// guessing wrong cheap: a never-reused instance wastes keepalive/Divisor of
// idle memory instead of the whole keepalive, while any reuse that arrives
// within the probation window still lands warm.
//
// The cost is the reuses that would have arrived between the probation
// window and the full keep-alive: those become extra cold starts. Sweeping
// Divisor traces out that trade-off directly.
type probationPolicy struct {
	name      string
	keepalive float64
	divisor   float64
	inner     promotionPolicy // optional: a filter applied on top; nil promotes everything
}

func (p *probationPolicy) Name() string { return p.name }

// Retention grants a fresh instance only a fraction of the keep-alive, and
// the full keep-alive once it has been reused at least once.
func (p *probationPolicy) Retention(keepalive float64, proven bool) float64 {
	if proven {
		return keepalive
	}
	return keepalive / p.divisor
}
func (p *probationPolicy) Observe(ctx invocationContext) {
	if p.inner != nil {
		p.inner.Observe(ctx)
	}
}
func (p *probationPolicy) Promote(ctx invocationContext) bool {
	if p.inner != nil {
		return p.inner.Promote(ctx)
	}
	return true
}
func (p *probationPolicy) Resolve(reused bool) {
	if p.inner != nil {
		p.inner.Resolve(reused)
	}
}

// uniformKeepalivePolicy is the honest control for probationPolicy: it pools
// every cold start and shortens the keep-alive for EVERY instance by the same
// factor, proven or not. This is the knob §7.4's Figure 16(a) already sweeps,
// so comparing probation_N against uniform_N isolates whether "cheap until
// proven, then full" beats "cheap for everyone" -- rather than merely
// rediscovering that a shorter keep-alive uses less memory.
type uniformKeepalivePolicy struct {
	name    string
	divisor float64
}

func (p *uniformKeepalivePolicy) Name() string { return p.name }
func (p *uniformKeepalivePolicy) Retention(keepalive float64, _ bool) float64 {
	return keepalive / p.divisor
}
func (p *uniformKeepalivePolicy) Observe(invocationContext)      {}
func (p *uniformKeepalivePolicy) Promote(invocationContext) bool { return true }
func (p *uniformKeepalivePolicy) Resolve(bool)                   {}

// adaptiveProbationPolicy sizes each function's probation window from the
// same signal §4.3's filter uses -- the function's running median IAT -- but
// spends it on RETENTION rather than on admission: an unproven instance is
// held roughly as long as this function's typical gap (floored at
// keepalive/MinDivisor, capped at the pool-wide keepalive), and gets the full
// keepalive once it has been reused. A function whose median gap is far
// longer than the keep-alive is exactly the one whose fresh instances the
// filter would reject outright; here it instead keeps them for the floor
// only, which costs a fraction of the memory while still catching a reuse
// that arrives promptly.
type adaptiveProbationPolicy struct {
	name       string
	minDivisor float64
	rm         runningMedian
}

func (p *adaptiveProbationPolicy) Name() string { return p.name }
func (p *adaptiveProbationPolicy) Observe(ctx invocationContext) {
	p.rm.Add(ctx.IATSec)
}
func (p *adaptiveProbationPolicy) Promote(invocationContext) bool { return true }
func (p *adaptiveProbationPolicy) Resolve(bool)                   {}
func (p *adaptiveProbationPolicy) Retention(keepalive float64, proven bool) float64 {
	if proven {
		return keepalive
	}
	floor := keepalive / p.minDivisor
	switch m := p.rm.Median(); {
	case m < floor:
		return floor
	case m > keepalive:
		return keepalive
	default:
		return m
	}
}

// ---------------------------------------------------------------------------
// Registry
// ---------------------------------------------------------------------------

// buildPolicies instantiates one fresh set of policies for one function. The
// order is stable so the output CSV's columns are stable across runs.
func buildPolicies(arrivals, runtimes []float64, keepalive float64) []promotionPolicy {
	return []promotionPolicy{
		&constantPolicy{name: "always", v: true},
		&constantPolicy{name: "never", v: false},
		newReuseOraclePolicy(arrivals, runtimes, keepalive),
		&nextGapOraclePolicy{arrivals: arrivals, runtimes: runtimes, keepalive: keepalive},
		&medianIATPolicy{name: "median_iat", keepalive: keepalive, scale: 1},
		&medianIATPolicy{name: "median_iat_x0.5", keepalive: keepalive, scale: 0.5},
		&medianIATPolicy{name: "median_iat_x0.25", keepalive: keepalive, scale: 0.25},
		&medianIATPolicy{name: "median_iat_x2", keepalive: keepalive, scale: 2},
		&lastIATPolicy{keepalive: keepalive},
		&ewmaIATPolicy{name: "ewma_iat_a0.25", keepalive: keepalive, alpha: 0.25},
		&windowIATPolicy{name: "win8_frac0.5", keepalive: keepalive, window: 8, theta: 0.5},
		&windowIATPolicy{name: "win8_frac0.75", keepalive: keepalive, window: 8, theta: 0.75},
		&windowIATPolicy{name: "win32_frac0.5", keepalive: keepalive, window: 32, theta: 0.5},
		&hitRatePolicy{name: "hitrate_k1", keepalive: keepalive, params: defaultHybridFilterParams(1)},
		&concurrencyPolicy{name: "concurrency_median"},
		&burstConfirmPolicy{name: "burst_confirm2", window: keepalive, minCount: 2},
		&probationPolicy{name: "probation_4", keepalive: keepalive, divisor: 4},
		&probationPolicy{name: "probation_8", keepalive: keepalive, divisor: 8},
		&probationPolicy{name: "probation_16", keepalive: keepalive, divisor: 16},
		&probationPolicy{name: "probation_8_median", keepalive: keepalive, divisor: 8,
			inner: &medianIATPolicy{name: "median_iat", keepalive: keepalive, scale: 1}},
		&probationPolicy{name: "probation_2", keepalive: keepalive, divisor: 2},
		&probationPolicy{name: "probation_32", keepalive: keepalive, divisor: 32},
		&uniformKeepalivePolicy{name: "uniform_ka_1.5", divisor: 1.5},
		&uniformKeepalivePolicy{name: "uniform_ka_2", divisor: 2},
		&uniformKeepalivePolicy{name: "uniform_ka_4", divisor: 4},
		&uniformKeepalivePolicy{name: "uniform_ka_8", divisor: 8},
		&uniformKeepalivePolicy{name: "uniform_ka_16", divisor: 16},
		&adaptiveProbationPolicy{name: "adaptive_probation", minDivisor: 16},
	}
}

// policyNames returns the registry's names in output (column) order.
func policyNames(keepalive float64) []string {
	dummy := []float64{0}
	policies := buildPolicies(dummy, dummy, keepalive)
	names := make([]string, 0, len(policies))
	for _, p := range policies {
		names = append(names, p.Name())
	}
	return names
}
