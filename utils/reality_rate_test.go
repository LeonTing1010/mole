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
