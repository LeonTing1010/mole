package core

import "testing"

// Why: Two independent connections must share the declared budget. (Safety / bandwidth, P0)
func TestInteractiveBudget(t *testing.T) {
	for _, tc := range []struct{ down, up, wantDown, wantUp, limited int }{
		{200, 26, 180, 23, 10}, {150, 20, 130, 17, 7}, {80, 10, 60, 7, 2},
		{50, 20, 0, 0, 0}, {80, 9, 0, 0, 0},
	} {
		for _, low := range []bool{false, true} {
			rate := InteractiveRate(tc.down, tc.up, low)
			want := tc.wantUp
			if low {
				want = tc.limited
			}
			if rate.Down != tc.wantDown || rate.Up != want {
				t.Fatalf("%+v low=%v -> %+v", tc, low, rate)
			}
			if want == 0 {
				if rate.Tag != "" {
					t.Fatal(rate)
				}
				continue
			}
			if BandwidthRungMbps(rate.Tag) != tc.down || InteractiveUp(rate.Tag) != want+WebUp || rate.Down+WebDown > tc.down || rate.Up+WebUp > tc.up {
				t.Fatalf("invalid split %+v", rate)
			}
		}
	}
	for _, bad := range []string{"proxy-bw-200-u", "proxy-bw-200-u0", "proxy-bw-0-u12", "proxy-bw-200-u12-more", "other-u25", "proxy-bw-200-u-5"} {
		if BandwidthRungMbps(bad) != 0 || InteractiveUp(bad) != 0 {
			t.Errorf("accepted %q", bad)
		}
	}
	if BandwidthRungMbps("proxy-bw-200") != 200 || InteractiveUp("proxy-bw-200") != 0 {
		t.Fatal("changed plain member")
	}
}
