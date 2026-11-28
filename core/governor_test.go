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
	// One mild shortfall is not enough — jitter produces single bad samples.
	// 29 of 37 is 78%, below the 80% band; 30 (81%) now counts as healthy
	// Brutal under-delivery rather than a shortfall.
	if r, changed, _ = g.Observe(29); changed {
		t.Fatalf("single mild shortfall moved rate to %d, want no change", r)
	}
	if r, changed, _ = g.Observe(29); !changed || r != 31 {
		t.Fatalf("second mild shortfall: got %d changed=%v, want 31 true", r, changed)
	}
}

func TestRateGovernorHoldsInsideTheBand(t *testing.T) {
	g := NewRateGovernor(30, 3, 40)
	for _, sample := range []float64{27, 28.5, 27.2} {
		if r, changed, _ := g.Observe(sample); changed {
			t.Fatalf("sample %.1f inside the hold band moved rate to %d", sample, r)
		}
	}
	// Alternating samples must not accumulate a streak in either direction.
	g.Observe(23) // shortfall, misses=1
	if r, changed, _ := g.Observe(27); changed {
		t.Fatalf("alternating sample moved rate to %d, want no change", r)
	}
}

func TestRateGovernorRespectsBounds(t *testing.T) {
	g := NewRateGovernor(39, 3, 40)
	nodeRate := 39
	for range recoveryHoldSamples {
		g.sampleCycle(func() (governorSample, error) {
			throughput := 32.0
			if nodeRate == 40 {
				throughput = 36
			}
			return governorSample{throughput, 100 * time.Millisecond}, nil
		}, func(rate int) bool {
			nodeRate = rate
			return true
		})
	}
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

// Quality/what. Evidence from the old link cannot justify a rate change on
// the new link, and losing a sample must not leave the connection at peak.
func TestGovernorLinkResetKeepsRateAndClearsStreak(t *testing.T) {
	g := NewRateGovernor(106, 3, 600)
	g.Observe(78)
	g.Reset()
	if got := g.Rate(); got != 106 {
		t.Fatalf("link reset declared %d Mbps, want 106", got)
	}
	if got, changed, _ := g.Observe(78); changed {
		t.Fatalf("one shortfall on new link moved rate to %d", got)
	}
}
