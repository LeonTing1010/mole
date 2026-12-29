package core

import (
	"strings"
	"testing"
)

// Why: the previous reader depends on a slow full hardware report. Reuse the
// old key format for a known channel so valid TCP rate records still match.
// Never turn missing radio identity into a match for a wireless interface.
func TestStartupRadioSignature(t *testing.T) {
	tests := []struct {
		channel, band, width int
		want                 string
	}{
		{149, 2, 3, "Channel: 149 (5GHz, 80MHz)"}, {6, 1, 1, "Channel: 6 (2GHz, 20MHz)"}, {5, 3, 4, "Channel: 5 (6GHz, 160MHz)"},
		{0, 2, 3, ""}, {1, 0, 1, ""}, {149, 2, 77, ""},
	}
	for _, tc := range tests {
		if got := radioSignature(tc.channel, tc.band, tc.width); got != tc.want {
			t.Fatal(tc, got)
		}
	}
}

// Why: macOS can render an octet with just one digit. Do not cache the
// wrong gateway or an incomplete ARP result while association settles.
func TestStartupGatewayIdentity(t *testing.T) {
	const gw = "192.0.2.1"
	for _, tc := range []struct{ arp, want string }{
		{"? (192.0.2.1) at 2:1:aa:bb:c:0 on en0 ifscope [ethernet]", "02:01:aa:bb:0c:00"},
		{"? (192.0.2.1) at 02:01:aa:bb:0c:00 on en0 ifscope [ethernet]", "02:01:aa:bb:0c:00"},
		{"? (192.0.2.1) at 02:01:aa:bb:0c:00 on en1", ""},
		{"? (192.0.2.2) at 02:01:aa:bb:0c:00 on en0", ""},
		{"? (192.0.2.1) at (incomplete) on en0", ""},
		{"? (192.0.2.1) at 00:00:00:00:00:00 on en0", ""},
		{"? (192.0.2.1) at ff:ff:ff:ff:ff:ff on en0", ""},
	} {
		if got := gatewayMAC(tc.arp, gw, "en0"); got != tc.want {
			t.Fatalf("got %q for %q", got, tc.arp)
		}
	}
}

// Why: a correct default route can coexist with a missing ARP row. A stale
// DHCP service, even with the same RFC1918 address, must not qualify it.
func TestStartupResolvedRouter(t *testing.T) {
	const snapshot = `<dictionary> {
  ARPResolvedHardwareAddress : 02:00:11:22:33:44
  ARPResolvedIPAddress : 192.0.2.1
  InterfaceName : en0
  ConfirmedInterfaceName : en0
  Router : 192.0.2.1
}`
	if got := resolvedRouter(snapshot, "192.0.2.1", "en0"); got != "02:00:11:22:33:44" {
		t.Fatal(got)
	}
	for _, field := range []string{"Router", "ARPResolvedIPAddress", "InterfaceName", "ConfirmedInterfaceName", "ARPResolvedHardwareAddress"} {
		if got := resolvedRouter(strings.Replace(snapshot, "  "+field+" : ", "  "+field+" : stale", 1), "192.0.2.1", "en0"); got != "" {
			t.Fatalf("accepted stale %s", field)
		}
	}
}
