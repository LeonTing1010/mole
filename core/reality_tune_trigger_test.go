package core

import (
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
