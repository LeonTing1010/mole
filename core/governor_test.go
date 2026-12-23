package core

import (
	"testing"
	"time"
)

func TestRateGovernorCollapsesWhenDeclarationIsFarAbovePath(t *testing.T) {
	// The case that motivated the governor: 600 Mbps declared on a Wi-Fi link
	// that delivers ~30. It must converge in a few samples, never below the
	// measured rate.
	g := NewRateGovernor(600, 3, 600)

	r, changed, _ := g.Observe(5)
	if !changed || r != 150 {
		t.Fatalf("first sample: got %d changed=%v, want 150 true", r, changed)
	}
	r, changed, _ = g.Observe(25)
	if !changed || r != 37 {
		t.Fatalf("second sample: got %d changed=%v, want 37 true", r, changed)
	}
	// A transient shortfall on a new link shouldn't create a permanent cut.
	if r, changed, _ = g.Observe(29); changed || r != 37 {
		t.Fatalf("mild shortfall: got %d changed=%v, want 37 false", r, changed)
	}
}

func TestRateGovernorHoldsInsideTheBand(t *testing.T) {
	g := NewRateGovernor(30, 3, 40)
	for _, sample := range []float64{27, 28.5, 27.2} {
		if r, changed, _ := g.Observe(sample); changed {
			t.Fatalf("sample %.1f inside the hold band moved rate to %d", sample, r)
		}
	}

}

func TestRateGovernorRespectsBounds(t *testing.T) {
	g := NewRateGovernor(39, 3, 40)
	nodeRate := 39
	g.sampleCycle(0, func() (governorSample, error) {
		throughput := 32.0
		if nodeRate == 40 {
			throughput = 36
		}
		return governorSample{throughput, 100 * time.Millisecond}, nil
	}, func(rate int) bool {
		nodeRate = rate
		return true
	})
	if nodeRate != 40 || g.Rate() != 40 {
		t.Fatalf("trial did not stop at ceiling: target=%d node=%d", g.Rate(), nodeRate)
	}

	g = NewRateGovernor(3, 3, 600)
	if r, changed, _ := g.Observe(0.2); changed {
		t.Fatalf("drop below floor moved rate to %d, want no change", r)
	}
}

func TestRateGovernorIgnoresFailedProbes(t *testing.T) {
	g := NewRateGovernor(35, 3, 600)
	if r, changed, why := g.Observe(0); changed || why != "" || r != 35 {
		t.Fatalf("zero measurement: got %d changed=%v why=%q, want 35 false \"\"", r, changed, why)
	}
}

func TestRateGovernorStaysBoundedUnderJitter(t *testing.T) {
	// The samples observed on a real 2.4GHz link at a 35 Mbps declaration.
	g := NewRateGovernor(35, 3, 600)
	for _, sample := range []float64{26.5, 37.0, 35.8, 24.7, 36.6, 26.5, 37.0} {
		before := g.Rate()
		after, _, _ := g.Observe(sample)
		if after < 3 || after > 600 {
			t.Fatalf("rate escaped bounds: %d", after)
		}
		if before != after && (after > before*2 || after*2 < before) {
			t.Fatalf("jitter caused a jump from %d to %d", before, after)
		}
	}
}
