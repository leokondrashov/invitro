package main

import (
	"math"
	"math/rand"
	"testing"
)

// randomSeries generates a random arrival/runtime/IAT series of the same
// shape the other simulator tests use.
func randomSeries(rng *rand.Rand, maxN int) (arrivals, runtimes, iats []float64) {
	n := 1 + rng.Intn(maxN)
	sum := 0.0
	for i := 0; i < n; i++ {
		gap := rng.Float64() * 5
		sum += gap
		arrivals = append(arrivals, sum)
		runtimes = append(runtimes, rng.Float64()*8)
		iats = append(iats, gap)
	}
	return arrivals, runtimes, iats
}

func samePolicyResult(t *testing.T, what string, got, want PolicyResult) {
	t.Helper()
	if math.Abs(got.BusyTime-want.BusyTime) > 1e-6 || math.Abs(got.IdleTime-want.IdleTime) > 1e-6 ||
		got.ColdStarts != want.ColdStarts || got.Promoted != want.Promoted {
		t.Fatalf("%s: got %+v, want %+v", what, got, want)
	}
}

// TestSimulatePolicyMatchesFilteredPolicy pins the generalized simulator to
// the already-validated simulateFilteredPolicy on the three cases that one
// documents: always-promote, never-promote, and WaveLink's own median-IAT
// filter. If these agree, every number the predictor sweep produces is on the
// same accounting footing as the existing Figure B(c) numbers.
func TestSimulatePolicyMatchesFilteredPolicy(t *testing.T) {
	rng := rand.New(rand.NewSource(11))

	for trial := 0; trial < 100; trial++ {
		arrivals, runtimes, iats := randomSeries(rng, 40)
		keepalive := float64(1 + rng.Intn(10))
		warmup := rng.Float64() * arrivals[len(arrivals)-1]

		samePolicyResult(t, "always",
			simulatePolicy(arrivals, runtimes, iats, keepalive, warmup, &constantPolicy{name: "always", v: true}),
			simulateFilteredPolicy(arrivals, runtimes, iats, keepalive, warmup, func(float64) bool { return true }))

		samePolicyResult(t, "never",
			simulatePolicy(arrivals, runtimes, iats, keepalive, warmup, &constantPolicy{name: "never", v: false}),
			simulateFilteredPolicy(arrivals, runtimes, iats, keepalive, warmup, func(float64) bool { return false }))

		samePolicyResult(t, "median filter",
			simulatePolicy(arrivals, runtimes, iats, keepalive, warmup, &medianIATPolicy{name: "median_iat", keepalive: keepalive, scale: 1}),
			simulateFilteredPolicy(arrivals, runtimes, iats, keepalive, warmup, func(medianIAT float64) bool { return medianIAT < keepalive }))
	}
}

// TestSimulatePolicyMatchesHybridPolicy pins the hitRatePolicy re-expression
// of the feedback filter to the original simulateHybridPolicy implementation.
func TestSimulatePolicyMatchesHybridPolicy(t *testing.T) {
	rng := rand.New(rand.NewSource(12))

	for trial := 0; trial < 100; trial++ {
		arrivals, runtimes, iats := randomSeries(rng, 40)
		keepalive := float64(1 + rng.Intn(10))
		warmup := rng.Float64() * arrivals[len(arrivals)-1]

		for _, k := range []float64{0, 0.5, 1, 2, 4} {
			samePolicyResult(t, "hitrate",
				simulatePolicy(arrivals, runtimes, iats, keepalive, warmup,
					&hitRatePolicy{name: "hitrate", keepalive: keepalive, params: defaultHybridFilterParams(k)}),
				simulateHybridPolicy(arrivals, runtimes, iats, keepalive, warmup, defaultHybridFilterParams(k)))
		}
	}
}

// TestReuseOracleCostsNoColdStarts verifies the claim that makes the reuse
// oracle a legitimate BOUND: declining to pool exactly those instances that
// the always-promote baseline never reuses leaves every reuse intact, so the
// oracle must reproduce the baseline's cold-start count exactly while its
// idle time equals the baseline's idle time MINUS the never-reused
// instances' idle (clippedInstanceTotals' IdleReused).
func TestReuseOracleCostsNoColdStarts(t *testing.T) {
	rng := rand.New(rand.NewSource(13))

	for trial := 0; trial < 200; trial++ {
		arrivals, runtimes, iats := randomSeries(rng, 60)
		keepalive := float64(1 + rng.Intn(10))

		baseline := clippedInstanceTotals(arrivals, runtimes, keepalive, 0)
		oracle := simulatePolicy(arrivals, runtimes, iats, keepalive, 0, newReuseOraclePolicy(arrivals, runtimes, keepalive))

		if oracle.ColdStarts != baseline.ColdStarts {
			t.Fatalf("trial %d: reuse oracle cold starts = %d, want %d (it must not cost a single extra cold start)",
				trial, oracle.ColdStarts, baseline.ColdStarts)
		}
		if math.Abs(oracle.IdleTime-baseline.IdleReused) > 1e-6 {
			t.Fatalf("trial %d: reuse oracle idle = %v, want %v (baseline idle of reused instances only)",
				trial, oracle.IdleTime, baseline.IdleReused)
		}
	}
}

// TestIdleDecompositionSumsToBaseline verifies the three-way idle split adds
// back up to the always-promote baseline's own idle accounting, and that the
// singleton part is exactly clippedInstanceTotals' IdleSingleton -- i.e. that
// "memory a perfect filter can save for free" is measured consistently with
// the rest of the tooling.
func TestIdleDecompositionSumsToBaseline(t *testing.T) {
	rng := rand.New(rand.NewSource(14))

	for trial := 0; trial < 200; trial++ {
		arrivals, runtimes, _ := randomSeries(rng, 60)
		keepalive := float64(1 + rng.Intn(10))
		warmup := 0.0
		if trial%2 == 1 {
			warmup = rng.Float64() * arrivals[len(arrivals)-1]
		}

		baseline := clippedInstanceTotals(arrivals, runtimes, keepalive, warmup)
		d := idleDecomposition(arrivals, runtimes, keepalive, warmup)

		if math.Abs(d.SingletonTrailing-baseline.IdleSingleton) > 1e-6 {
			t.Fatalf("trial %d: singleton idle = %v, want %v", trial, d.SingletonTrailing, baseline.IdleSingleton)
		}
		if got, want := d.ReusedTrailing+d.ReusedInterUse, baseline.IdleReused; math.Abs(got-want) > 1e-6 {
			t.Fatalf("trial %d: reused idle = %v (trailing %v + inter-use %v), want %v",
				trial, got, d.ReusedTrailing, d.ReusedInterUse, want)
		}
	}
}

// TestCausalPoliciesIgnoreRuntime guards the one field of invocationContext
// that a deployable predictor must not read: a real Load Balancer does not
// know how long an invocation will run when it decides whether to pool the
// instance. Every causal policy must therefore behave identically when the
// runtimes it is SHOWN are scrambled, while the oracles (legitimately) do not.
func TestCausalPoliciesIgnoreRuntime(t *testing.T) {
	rng := rand.New(rand.NewSource(15))
	arrivals, runtimes, iats := randomSeries(rng, 200)
	keepalive := 5.0

	causal := map[string]bool{}
	for _, p := range buildPolicies(arrivals, runtimes, keepalive) {
		switch p.(type) {
		case *reuseOraclePolicy, *nextGapOraclePolicy:
		default:
			causal[p.Name()] = true
		}
	}

	// Same arrivals and IATs, but every policy is fed a lied-about runtime
	// through invocationContext.RuntimeSec. The simulation itself still uses
	// the true runtimes, so only a policy that READS RuntimeSec can differ.
	real := map[string]PolicyResult{}
	for _, p := range buildPolicies(arrivals, runtimes, keepalive) {
		real[p.Name()] = simulatePolicy(arrivals, runtimes, iats, keepalive, 0, p)
	}
	lied := map[string]PolicyResult{}
	for _, p := range buildPolicies(arrivals, runtimes, keepalive) {
		lied[p.Name()] = simulatePolicy(arrivals, runtimes, iats, keepalive, 0, blindRuntime(p))
	}

	for name := range causal {
		if real[name] != lied[name] {
			t.Errorf("policy %q changed when RuntimeSec was scrambled (%+v vs %+v): it is not causally deployable",
				name, real[name], lied[name])
		}
	}
}

// blindRuntime wraps p so it sees RuntimeSec=0, preserving whatever else the
// simulator relies on -- notably a retentionPolicy's own retention schedule,
// which is a property of the MECHANISM rather than of what the policy reads,
// and must not be dropped by the wrapper (doing so silently compares a
// probation run against a non-probation one).
func blindRuntime(p promotionPolicy) promotionPolicy {
	blind := &runtimeBlindingPolicy{inner: p}
	if rp, ok := p.(retentionPolicy); ok {
		return &retentionBlindingPolicy{runtimeBlindingPolicy: blind, retention: rp}
	}
	return blind
}

// runtimeBlindingPolicy forwards to inner but zeroes RuntimeSec, so a policy
// that reads it observes something different from the truth.
type runtimeBlindingPolicy struct{ inner promotionPolicy }

// retentionBlindingPolicy is runtimeBlindingPolicy for a policy that also
// controls instance retention.
type retentionBlindingPolicy struct {
	*runtimeBlindingPolicy
	retention retentionPolicy
}

func (p *retentionBlindingPolicy) Retention(keepalive float64, proven bool) float64 {
	return p.retention.Retention(keepalive, proven)
}

func (p *runtimeBlindingPolicy) Name() string { return p.inner.Name() }
func (p *runtimeBlindingPolicy) Observe(ctx invocationContext) {
	ctx.RuntimeSec = 0
	p.inner.Observe(ctx)
}
func (p *runtimeBlindingPolicy) Promote(ctx invocationContext) bool {
	ctx.RuntimeSec = 0
	return p.inner.Promote(ctx)
}
func (p *runtimeBlindingPolicy) Resolve(reused bool) { p.inner.Resolve(reused) }
