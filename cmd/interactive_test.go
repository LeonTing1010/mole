package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

// Why: The switch must work on the installed engine, including its cache,
// and leave legacy, pinned and standby-only setups alone. (Safety / startup, P0)
func TestInteractiveStartup(t *testing.T) {
	hasEngine := testStartupHome(t)
	srv := testDualNode()
	srv.DownMbps = 150
	srv.UpMbps = 20
	srv.PeakDownMbps = 600
	srv.PeakUpMbps = 80
	if err := utils.WriteLeg(utils.LegAdaptive); err != nil {
		t.Fatal(err)
	}
	if err := utils.WriteCeilingSetting(utils.CeilingSetting{Down: 200, Tune: true}); err != nil {
		t.Fatal(err)
	}
	paths := startupPaths{hy2: nodeEndpoint{uri: srv.URI()}, reality: nodeEndpoint{uri: srv.StandbyURI()}}
	if paths.interactiveTag(srv.Schedule()) != "" {
		t.Fatal("must be opt in")
	}
	if err := runInteractive(nil, []string{"on"}); err != nil {
		t.Fatal(err)
	}
	paths.webTag = paths.interactiveTag(srv.Schedule())
	if paths.webTag == "" || paths.webTag == paths.interactiveTag(srv.Schedule()) {
		t.Fatal("must start with a fresh tag")
	}
	path := filepath.Join(utils.MoleDir(), "test.json")
	check := func(string) error { return nil }
	if hasEngine {
		check = core.PreflightEngine
		t.Log("using native sing-box check")
	}
	if err := saveStartupConfig(paths, path, check); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.SingboxConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	tags := map[string]bool{}
	for _, o := range cfg.Outbounds {
		tags[o.Tag] = true
	}
	for _, tag := range []string{paths.webTag, core.WebSelector, "proxy-bw-200-u26", "proxy-bw-200-u13", core.StartupTuneSelector} {
		if !tags[tag] {
			t.Fatal(tag)
		}
	}
	if err := utils.WriteCeiling(200); err != nil {
		t.Fatal(err)
	}
	if paths.interactiveTag(srv.Schedule()) != "" {
		t.Fatal("manual pin must win")
	}
	if err := runInteractive(nil, []string{"off"}); err != nil || utils.InteractiveEnabled() {
		t.Fatal("off", err)
	}
}

// Why: first traffic has to follow the measured member before the supervisor
// can issue a single API call. A numeric pin still gets the original ladder.
func TestFirstFlowLaunchConfig(t *testing.T) {
	for _, tc := range []struct {
		name, leg, main, web, probe string
		split, tcp                  bool
	}{
		{"fixed", utils.LegHy2, "proxy-bw-200", "", "proxy-bw-200", false, false},
		{"shared", utils.LegAdaptive, "proxy-bw-100-native", "proxy", "proxy-bw-100-native", false, false},
		{"independent", utils.LegAdaptive, "proxy-bw-100-native-web", "web-test", "proxy-bw-100-native-web", true, false},
		{"tcp", utils.LegAdaptive, core.RealityLegTag, "proxy", "proxy-bw-100-native", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := testStartupHome(t)
			srv := testDualNode()
			srv.DownMbps = 150
			srv.UpMbps = 20
			srv.PeakDownMbps = 600
			srv.PeakUpMbps = 400
			tune := tc.leg == utils.LegAdaptive
			if err := utils.WriteCeilingSetting(utils.CeilingSetting{Down: 200, Tune: tune}); err != nil {
				t.Fatal(err)
			}
			if err := utils.WriteLeg(tc.leg); err != nil {
				t.Fatal(err)
			}
			if err := utils.SetInteractive(true); err != nil {
				t.Fatal(err)
			}
			p := startupPaths{hy2: nodeEndpoint{uri: srv.URI()}, reality: nodeEndpoint{uri: srv.StandbyURI()}}
			if tune {
				p.webTag = "web-test"
				p.launch = &core.Launch{Limit: 200, Down: 100, HY2: !tc.tcp, Split: tc.split}
			}
			path := filepath.Join(utils.MoleDir(), "test.json")
			check := func(string) error { return nil }
			if engine {
				check = core.PreflightEngine
			}
			if err := saveStartupConfig(p, path, check); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var cfg config.SingboxConfig
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			by := map[string]config.OutboundConfig{}
			for _, o := range cfg.Outbounds {
				by[o.Tag] = o
			}
			if by["proxy"].Default != tc.main || by[core.WebSelector].Default != tc.web || by[core.Hy2ProbeSelectorTag].Default != tc.probe {
				t.Fatalf("unexpected launch: main %s web %s probe %s", by["proxy"].Default, by[core.WebSelector].Default, by[core.Hy2ProbeSelectorTag].Default)
			}
			if tune {
				if _, exists := by[core.StartupTuneSelector]; exists {
					t.Error("legacy background tuner still exposed")
				}
				for _, in := range cfg.Inbounds {
					if in.ListenPort == core.StartupTunePort {
						t.Error("unused tuning listener")
					}
				}
				for _, o := range cfg.Outbounds {
					if core.InteractiveUp(o.Tag) > 0 {
						t.Fatal("legacy upload competition still present")
					}
				}
				got := by[tc.probe]
				want := 100
				if tc.split {
					want -= core.WebDown
				}
				if got.DownMbps != want || got.UpMbps != 0 || got.TLS == nil || got.Password != srv.Password || core.BandwidthRungMbps(tc.probe) != 100 || core.SplitMember(tc.probe) != tc.split {
					t.Fatal("bad rate, identity or tag")
				}
				if by["proxy-bw-200"].UpMbps != 26 {
					t.Fatal("numeric pin mutated")
				}
				if tc.split && (by[tc.web].UpMbps != 0 || by[tc.web].DownMbps+got.DownMbps != 100) {
					t.Fatal("web budget")
				}
			}
		})
	}
}

// Why: native upload has no declared Mbps. Reporting "0" or the old
// proportional upload gives the wrong explanation after a normal start.
func TestInteractiveLiveNative(t *testing.T) {
	for _, tc := range []struct{ main, web, want, forbid string }{
		{core.NativeMember(200, true), "web-current", "web 20 Mbps", "/0"},
		{core.NativeMember(200, false), core.ProxySelectorTag, "shared HY2", "/26"},
		{core.NativeMember(200, true), core.ProxySelectorTag, "mismatch", "native"},
		{"proxy-bw-200-u26", "web-old", "200/26", "native"},
		{"proxy-bw-200-u26-shared", core.ProxySelectorTag, "shared HY2 200/26", "native"},
	} {
		got := interactiveLive(tc.main, tc.web)
		if !strings.Contains(got, tc.want) || strings.Contains(got, tc.forbid) {
			t.Fatal(tc, got)
		}
	}
}
