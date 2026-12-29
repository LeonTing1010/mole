package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

func startupRateFixture(t *testing.T) (Server, startupPaths) {
	t.Helper()
	testStartupHome(t)
	s := testDualNode()
	s.Active, s.DownMbps, s.PeakDownMbps = true, 150, 600
	id, err := newServerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	s.TLSCertPEM, s.SNI = id.CertPEM, id.SNI
	for _, err := range []error{saveServers([]Server{s}), utils.WriteLeg(utils.LegAdaptive), utils.WriteCeilingSetting(utils.CeilingSetting{Down: 200, Tune: true}), utils.SetInteractive(true)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return s, startupPaths{hy2: nodeEndpoint{uri: s.URI()}, reality: nodeEndpoint{uri: s.StandbyURI()}, webTag: "web-test"}
}

// Why: a 200 Mbps calibration limit still booted at 20. A manual pin
// would also replace the native upload and could switch the live daemon.
func TestRequestedHY2Start(t *testing.T) {
	s, p := startupRateFixture(t)
	if err := runCeiling(nil, []string{"start", "200"}); err != nil {
		t.Fatal(err)
	}
	if utils.ReadCeilingSetting() != (utils.CeilingSetting{Down: 200, Tune: true}) {
		t.Fatal("changed live ceiling")
	}
	if err := utils.WriteStartupProfile(utils.StartupProfile{Key: "old", Down: 20, Measured: time.Now()}); err != nil {
		t.Fatal(err)
	}
	p.launch = p.prepareLaunch(t.Context(), s, "", p.launchLimit(s.Schedule()))
	if p.launch.Down != 200 || p.launch.RequestedDown != 200 || !p.launch.HY2 || p.launch.Split || p.launch.Proof.Key != "" || !p.launch.Measured.IsZero() {
		t.Fatal("manual rate replaced by calibration", p.launch)
	}
	verify := func() {
		t.Helper()
		data, err := os.ReadFile(utils.SingboxConfigPath())
		var cfg config.SingboxConfig
		if err != nil || json.Unmarshal(data, &cfg) != nil {
			t.Fatal("config unavailable")
		}
		seen := map[string]config.OutboundConfig{}
		for _, o := range cfg.Outbounds {
			seen[o.Tag] = o
		}
		tag := core.NativeMember(200, false)
		for _, sel := range []string{core.ProxySelectorTag, core.Hy2ProbeSelectorTag} {
			if seen[sel].Default != tag || !slices.Contains(seen[sel].Outbounds, tag) {
				t.Fatal("wrong first route", sel, seen[sel].Default)
			}
		}
		if seen[tag].DownMbps != 200 || seen[tag].UpMbps != 0 || seen[tag].TLS == nil || seen[tag].TLS.Insecure || len(seen[tag].TLS.Certificate) == 0 || seen[core.RealityLegTag].Type != "vless" || seen[core.NativeMember(20, false)].DownMbps != 20 || seen[core.WebSelector].Default != core.ProxySelectorTag || seen[core.StartupTuneSelector].Type != "" {
			t.Fatal("lost shared 200, native upload or recovery paths")
		}
	}
	if err := saveStartupConfig(p, utils.SingboxConfigPath(), func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	verify()
	if _, err := os.Stat(filepath.Join(utils.MoleDir(), "ceiling-start")); err != nil {
		t.Fatal(err)
	}
	if prev := utils.ReadStartupProfile(); prev.Down != 20 || prev.Key != "old" {
		t.Fatal("faked measurement")
	}
	// A changed policy or an unpinned replacement must not overwrite the config.
	s.TLSCertPEM = ""
	unpinned := p
	unpinned.hy2.uri = s.URI()
	if err := saveStartupConfig(unpinned, utils.SingboxConfigPath(), func(string) error { return nil }); err == nil {
		t.Fatal("accepted unpinned HY2")
	}
	if err := utils.WriteStartupRate(100); err != nil {
		t.Fatal(err)
	}
	if err := saveStartupConfig(p, utils.SingboxConfigPath(), func(string) error { return nil }); err == nil {
		t.Fatal("published a stale request")
	}
	verify()
}

func TestRequestedHY2StartControls(t *testing.T) {
	s, _ := startupRateFixture(t)
	if err := runCeiling(nil, []string{"start", "200"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"start", "300"}, {"start", "-1"}, {"start", "199"}, {"start"}, {"start", "auto"}, {"200", "auto"}} {
		if err := runCeiling(nil, args); err == nil {
			t.Fatal("invalid override", args)
		}
	}
	if utils.ReadStartupRate() != 200 || s.Schedule().RequestedStart(150) != 0 || (core.BandwidthSchedule{OffDown: 100}).RequestedStart(200) != 0 {
		t.Fatal("invalid request changed saved rate or survived a smaller ladder")
	}
	for _, arg := range []string{"tune", "150", "auto"} {
		if err := runCeiling(nil, []string{arg}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(utils.MoleDir(), "ceiling-start")); !os.IsNotExist(err) {
			t.Fatal("did not clear startup preference", arg)
		}
		if err := utils.WriteCeilingSetting(utils.CeilingSetting{Down: 200, Tune: true}); err != nil {
			t.Fatal(err)
		}
		if err := runCeiling(nil, []string{"start", "200"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, leg := range []string{utils.LegReality, utils.LegHy2} {
		if err := utils.WriteLeg(leg); err != nil {
			t.Fatal(err)
		}
		if err := runCeiling(nil, []string{"start", "200"}); err == nil {
			t.Fatal("accepted manual mode")
		}
	}
}

// Why: losing a network identifier or rebuilding on a new uplink should
// retire measurements. The operator's explicit rate remains valid.
func TestRequestedHY2Restart(t *testing.T) {
	s, p := startupRateFixture(t)
	if err := runCeiling(nil, []string{"start", "200"}); err != nil {
		t.Fatal(err)
	}
	prev := p.prepareLaunch(context.Background(), s, "", 200)
	for _, changed := range []bool{false, true} {
		next := restartLaunch(prev, 200, changed, true, "", "", func() *core.Launch { return p.prepareLaunch(t.Context(), s, "", 200) })
		if next.Down != 200 || !next.HY2 || next.Split || next.Proof.Key != "" {
			t.Fatal("lost request", next)
		}
	}
	prev.HY2 = false
	next := restartLaunch(prev, 200, false, true, "", "", func() *core.Launch { t.Fatal("re-elected after failover"); return nil })
	if next.HY2 || next.Down != 200 || next.RequestedDown != 200 {
		t.Fatal("lost recovery state", next)
	}
}
