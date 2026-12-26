package utils

import "testing"

// Quality/what. Startup may reuse a rate only for the same node, verified
// network and configuration from the measurement.
func TestTunedRealityRateMatchesStartupIdentity(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := WriteTunedRealityRate("node-a", "network-a", 100, 125); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		node, network string
		seed, want    int
	}{
		{"node-a", "network-a", 100, 125},
		{"node-b", "network-a", 100, 0},
		{"node-a", "network-b", 100, 0},
		{"node-a", "", 100, 0},
		{"node-a", "network-a", 150, 0},
	} {
		if got := ReadTunedRealityRate(tc.node, tc.network, tc.seed); got != tc.want {
			t.Errorf("node=%q network=%q seed=%d: got %d, want %d", tc.node, tc.network, tc.seed, got, tc.want)
		}
	}
}

// Quality/what. Why: a saved rate without a matching radio can be stale at startup.
func TestTunedRealityRadioMatchesRate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := WriteTunedRealityLink("node", "net", 35, 102, 300); err != nil {
		t.Fatal(err)
	}
	if rate, phy := ReadTunedRealityLink("node", "net", 35); rate != 102 || phy != 300 {
		t.Fatal(rate, phy)
	}
	if rate, phy := ReadTunedRealityLink("node", "other", 35); rate != 0 || phy != 0 {
		t.Fatal(rate, phy)
	}
}

func TestProvisionalCutSeedsRestartWithoutSuppressingComparison(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := SaveRealityRate("node", "net", 35, 6, 100, true); err != nil {
		t.Fatal(err)
	}
	if rate := ReadTunedRealityRate("node", "net", 35); rate != 6 {
		t.Fatalf("lost safe starting rate: %d", rate)
	}
	if rate, _ := ReadTunedRealityLink("node", "net", 35); rate != 0 {
		t.Fatalf("unmeasured cut skipped recheck: %d", rate)
	}
}
