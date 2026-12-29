package utils

import (
	"net"
	"testing"
)

// Why: on a laptop with working Wi-Fi and Ethernet, measuring en0 and
// caching it against a wired default gateway transfers evidence between
// unrelated paths. Only physical, already-qualified interfaces are eligible.
func TestRoutedPhysicalInterface(t *testing.T) {
	en0, en7 := &net.Interface{Name: "en0"}, &net.Interface{Name: "en7"}
	for _, tc := range []struct {
		available []*net.Interface
		router    string
		want      *net.Interface
		lookups   int
	}{
		{[]*net.Interface{en0, en7}, "en7", en7, 1},
		{[]*net.Interface{en7, en0}, "en0", en0, 1},
		{[]*net.Interface{en7, en0}, "utun9", en0, 1},
		{[]*net.Interface{en7}, "", en7, 0},
	} {
		n := 0
		got := routedPhysical(tc.available, func() string { n++; return tc.router })
		if got != tc.want || n != tc.lookups {
			t.Fatal(tc, got, n)
		}
	}
}
