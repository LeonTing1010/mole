package core

import (
	"io"
	"testing"
	"time"
)

// Quality/what. Stable networks must not trigger recurring bulk downloads.
func TestRealityTuneOnlyRunsOnStartupNetworkChangeOrRecovery(t *testing.T) {
	var trigger realityTuneTrigger
	now := time.Unix(0, 0)
	for _, step := range []struct {
		network string
		ready   bool
		want    bool
	}{
		{"5 GHz", false, false},
		{"5 GHz", true, true},
		{"5 GHz", true, false},
		{"2.4 GHz", true, true},
		{"2.4 GHz", true, false},
		{"2.4 GHz", false, false},
		{"2.4 GHz", false, false},
		{"2.4 GHz", true, true},
		{"2.4 GHz", true, false},
	} {
		if got := trigger.shouldSample(step.network, step.ready, 0, now); got != step.want {
			t.Errorf("network=%q ready=%t: sample=%t, want %t", step.network, step.ready, got, step.want)
		}
	}
}

// Quality/what. The same AP on the same channel can renegotiate 324<->68 Mbps;
// the governor has to notice, or it declares the first verdict forever. Noise
// sized moves must stay quiet, and a sample must not chain into another.
func TestRealityTuneSamplesWhenTheRadioRenegotiates(t *testing.T) {
	var trigger realityTuneTrigger
	now := time.Unix(0, 0)
	if !trigger.shouldSample("lan", true, 68, now) {
		t.Fatal("first ready transition must sample")
	}
	for _, rate := range []int{70, 65, 90, 120} {
		now = now.Add(tuneRateMinGap)
		if trigger.shouldSample("lan", true, rate, now) {
			t.Fatalf("rate %d is within the noise band and must not sample", rate)
		}
	}
	now = now.Add(tuneRateMinGap)
	if !trigger.shouldSample("lan", true, 240, now) {
		t.Fatal("a 3x rise in the radio's own rate must sample")
	}
	now = now.Add(tuneRateMinGap)
	if !trigger.shouldSample("lan", true, 60, now) {
		t.Fatal("a 4x fall in the radio's own rate must sample")
	}
	now = now.Add(time.Minute)
	if trigger.shouldSample("lan", true, 400, now) {
		t.Fatal("a second sample inside the minimum gap must wait")
	}
}

// Quality/what-x-what
func TestRealityTuneRetriesIncompleteBaselineOnce(t *testing.T) {
	// Why: a failed sample on a better link must not strand the previous low rate.
	for _, failure := range []string{"unconfirmed", "bulk", "latency", "valid"} {
		t.Run(failure, func(t *testing.T) {
			var trigger realityTuneTrigger
			now := time.Unix(0, 0)
			g := NewRateGovernor(15, 3, 15)
			sample := func() (governorSample, error) {
				if failure == "bulk" {
					return governorSample{}, io.ErrUnexpectedEOF
				}
				if failure == "latency" {
					return governorSample{mbps: 14}, nil
				}
				return governorSample{14, 100 * time.Millisecond}, nil
			}
			for i, want := range []bool{true, false, failure != "valid", false, false} {
				at := now.Add(time.Duration(i) * tuneRateMinGap / 2)
				got := trigger.shouldSample("5GHz", true, 432, at)
				if got != want {
					t.Fatalf("tick %d: sample=%v want %v", i, got, want)
				}
				if got {
					trigger.recordComparison(g.sampleCycle(0, sample, func(int) bool { return failure != "unconfirmed" }))
				}
			}
			if !trigger.shouldSample("new", true, 432, now.Add(3*tuneRateMinGap)) {
				t.Fatal("network change ignored")
			}
		})
	}
}

// Quality/what-x-what
func TestCachedStartupSkipsOnlyMatchingLink(t *testing.T) {
	// Why: re-opening a known link should not saturate it. A changed link still needs testing.
	for _, tc := range []struct {
		network     string
		saved, live int
		want        bool
	}{
		{"lan", 300, 260, false}, {"lan", 300, 100, true}, {"lan", 100, 300, true}, {"", 300, 300, true}, {"lan", 0, 300, true}, {"lan", 0, 0, false},
	} {
		var trigger realityTuneTrigger
		now := time.Now()
		trigger.resume(tc.network, tc.saved)
		if got := trigger.shouldSample(tc.network, true, tc.live, now); got != tc.want {
			t.Errorf("%+v got %v", tc, got)
		}
		if !trigger.shouldSample("changed", true, tc.live, now) {
			t.Fatal("network change ignored")
		}
	}
}

// A collapse establishes that the old rate failed. The new lower declaration
// is still unmeasured and must not become a permanent startup cache hit.
func TestRealityCutGetsOneBoundedRecoveryCheck(t *testing.T) {
	for _, recovered := range []bool{true, false} {
		var trigger realityTuneTrigger
		now := time.Unix(0, 0)
		g := NewRateGovernor(10, 3, 600)
		rate := g.Rate()
		measure := func() (governorSample, error) {
			speed := 4.6
			if rate != 10 {
				speed = 1
				if recovered {
					speed = float64(rate) * 0.9
				}
			}
			return governorSample{speed, 120 * time.Millisecond}, nil
		}
		for i, want := range []bool{true, false, true, false, false} {
			at := now.Add(time.Duration(i) * tuneRateMinGap / 2)
			if got := trigger.shouldSample("lan", true, 100, at); got != want {
				t.Fatalf("recovered=%t tick=%d: sample=%v want %v", recovered, i, got, want)
			}
			if want {
				complete := g.sampleCycle(100, measure, func(r int) bool { rate = r; return true })
				trigger.recordComparison(complete)
				if i == 0 && (complete || g.Rate() != 6) {
					t.Fatalf("unverified cut cached or lost: complete=%t rate=%d", complete, g.Rate())
				}
			}
		}
		if (g.Rate() > 6) != recovered {
			t.Fatalf("recovered=%t, rate=%d", recovered, g.Rate())
		}
	}
}

func TestRealityRetryRefreshesRadioBeforeTryingHigherRate(t *testing.T) {
	now := time.Now()
	var trigger realityTuneTrigger
	trigger.shouldSample("lan", true, 100, now)
	trigger.recordComparison(false)
	last := now.Add(tuneRadioInterval)
	due := now.Add(tuneRateMinGap)
	if trigger.pollDue(last, due.Add(-time.Second)) || !trigger.pollDue(last, due) {
		t.Fatal("retry must acquire a fresh radio reading when the gap elapses")
	}
	if !trigger.shouldSample("lan", true, 20, due) || trigger.rate != 20 {
		t.Fatal("retry retained previous radio speed")
	}
	trigger.recordComparison(false)
	if trigger.pollDue(due, due.Add(time.Minute)) {
		t.Fatal("another retry was scheduled")
	}
}

func TestRealityTuneExcludesOverlappingMeasurements(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	lock, err := TryRealityTune()
	if err != nil {
		t.Fatal(err)
	}
	if other, err := TryRealityTune(); err == nil {
		other.Close()
		t.Error("two tuning operations can alter the same pacing rule")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	lock, err = TryRealityTune()
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
}
