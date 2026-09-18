package main

import (
	"math"
	"testing"

	"github.com/vhive-serverless/loader/pkg/common"
)

func TestRunSlowdownAnalysisPolicies(t *testing.T) {
	const fast, slow = 0.15, 2.0

	// Function with three invocations, 0.1s execution each (short enough
	// that every instance finishes well before the next invocation, so
	// only the IAT gap -- not overlap/concurrency -- decides cold starts):
	//   i=0: t=0                -> always a cold start (first ever).
	//   i=1: t=100               -> gap=100s: cold start at keepalive=10,
	//                               warm at bigKeepalive=200.
	//   i=2: t=100.5             -> gap=0.5s: warm at both keepalives.
	function := functionWithInvocations(
		common.IATArray{0, 100_000_000, 500_000},
		[]common.RuntimeSpecification{{Runtime: 100}, {Runtime: 100}, {Runtime: 100}},
	)

	records := runSlowdownAnalysis([]*common.Function{function}, 10, 1, 10, 200, fast, slow, 0, 1)
	if len(records) != 1 {
		t.Fatalf("expected 1 function record, got %d", len(records))
	}
	r := records[0]

	// Per-invocation slowdowns (base=0.1s) are:
	//   i=0: cold at both K and R      -> default=(0.1+slow)/0.1, allFast=(0.1+fast)/0.1, mismatch=(0.1+fast)/0.1
	//   i=1: cold at K only            -> default=(0.1+slow)/0.1, allFast=(0.1+fast)/0.1, mismatch=(0.1+slow)/0.1
	//   i=2: warm at both              -> 1 for all three
	// The function's own P99 (nearest-rank over 3 sorted values, index
	// int(0.99*2)=1) is the prior-cited implementation's percentile of the
	// deterministic full set, computed here directly for each policy.
	const base = 0.1
	defaultSlowdowns := []float64{1, (base + slow) / base, (base + slow) / base}
	allFastSlowdowns := []float64{1, (base + fast) / base, (base + fast) / base}
	mismatchSlowdowns := []float64{1, (base + slow) / base, (base + fast) / base}
	for _, s := range [][]float64{defaultSlowdowns, allFastSlowdowns, mismatchSlowdowns} {
		sortFloat64s(s)
	}
	wantDefault := percentile(defaultSlowdowns, 99)
	wantAllFast := percentile(allFastSlowdowns, 99)
	wantMismatch := percentile(mismatchSlowdowns, 99)

	if math.Abs(r.Default-wantDefault) > 1e-9 {
		t.Errorf("Default = %v, want %v", r.Default, wantDefault)
	}
	if math.Abs(r.AllFast-wantAllFast) > 1e-9 {
		t.Errorf("AllFast = %v, want %v", r.AllFast, wantAllFast)
	}
	if math.Abs(r.Mismatch-wantMismatch) > 1e-9 {
		t.Errorf("Mismatch = %v, want %v", r.Mismatch, wantMismatch)
	}
}

func sortFloat64s(s []float64) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

func TestPercentile(t *testing.T) {
	sorted := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	if got := percentile(sorted, 0); got != 1 {
		t.Errorf("p0 = %v, want 1", got)
	}
	if got := percentile(sorted, 100); got != 10 {
		t.Errorf("p100 = %v, want 10", got)
	}
	if got := percentile(nil, 50); got != 0 {
		t.Errorf("empty percentile = %v, want 0", got)
	}
}

func TestRunSlowdownAnalysisAlwaysPromoteMatchesAllFastWhenNoMismatch(t *testing.T) {
	// When bigKeepalive == keepalive, mismatch collapses to allFast for
	// every invocation (coldStartR == coldStartK), so the two functions'
	// P99s must match exactly.
	function := functionWithInvocations(
		common.IATArray{0, 5_000_000, 50_000, 20_000_000},
		[]common.RuntimeSpecification{{Runtime: 50}, {Runtime: 50}, {Runtime: 50}, {Runtime: 50}},
	)
	records := runSlowdownAnalysis([]*common.Function{function}, 10, 1, 10, 10, 0.15, 2.0, 0, 1)
	if len(records) != 1 {
		t.Fatalf("expected 1 record, got %d", len(records))
	}
	if math.Abs(records[0].AllFast-records[0].Mismatch) > 1e-9 {
		t.Errorf("AllFast = %v, Mismatch = %v, want equal when bigKeepalive == keepalive", records[0].AllFast, records[0].Mismatch)
	}
}
