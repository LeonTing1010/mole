package core

import "testing"

// Quality/what. Stable networks must not trigger recurring bulk downloads.
func TestRealityTuneOnlyRunsOnStartupNetworkChangeOrRecovery(t *testing.T) {
	var trigger realityTuneTrigger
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
		if got := trigger.shouldSample(step.network, step.ready); got != step.want {
			t.Errorf("network=%q ready=%t: sample=%t, want %t", step.network, step.ready, got, step.want)
		}
	}
}
