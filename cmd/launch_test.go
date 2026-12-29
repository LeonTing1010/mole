package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

// Why: a regional rate or a prior incarnation of a node must not become a
// credential for starting on a congested path. Warm starts cost no bulk.
func TestLaunchReuse(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := core.BandwidthSchedule{OffDown: 150, PeakDown: 600}
	paths := startupPaths{hy2: nodeEndpoint{uri: "first-identity"}, reality: nodeEndpoint{uri: "second-identity"}, webTag: "web-a"}
	key := paths.launchKey("inst", "private-network", 200)
	paths.webTag = "web-b"
	if key == "" || paths.launchKey("inst", "private-network", 200) != key ||
		paths.launchKey("inst", "", 200) != "" || paths.launchKey("inst2", "private-network", 200) == key ||
		paths.launchKey("inst", "different-network", 200) == key || paths.launchKey("inst", "private-network", 150) == key {
		t.Fatal("unsafe cache scope")
	}
	paths.hy2.uri = "new-endpoint"
	if paths.launchKey("inst", "private-network", 200) == key {
		t.Fatal("endpoint changed")
	}
	paths.hy2.uri = "first-identity"
	paths.webTag = ""
	if paths.launchKey("inst", "private-network", 200) == key {
		t.Fatal("interactive changed")
	}
	now := time.Now()
	r := utils.StartupProfile{Key: key, Measured: now.Add(-time.Minute), Down: 100, Idle: 100 * time.Millisecond, Loaded: 113 * time.Millisecond, Delivery: 93, Goodput: 80, Split: false}
	if err := utils.WriteStartupProfile(r); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(utils.MoleDir(), "startup-path.json")
	data, err := os.ReadFile(file)
	if err != nil || strings.Contains(string(data), "identity") || strings.Contains(string(data), "private-network") {
		t.Fatal("stored raw identity")
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("profile permissions")
	}
	got := utils.ReadStartupProfile()
	if got.Key != key || !got.Measured.Equal(r.Measured) || got.Down != r.Down {
		t.Fatal("lost measurement")
	}
	for _, tc := range []struct {
		name string
		edit func(*utils.StartupProfile)
		idle time.Duration
		hit  bool
	}{
		{"fresh", func(*utils.StartupProfile) {}, 110 * time.Millisecond, true},
		{"no RTT", func(*utils.StartupProfile) {}, 0, false},
		{"changed RTT", func(*utils.StartupProfile) {}, 170 * time.Millisecond, false},
		{"wrong link", func(p *utils.StartupProfile) { p.Key = "other" }, 100 * time.Millisecond, false},
		{"stale", func(p *utils.StartupProfile) { p.Measured = now.Add(-time.Hour) }, 100 * time.Millisecond, false},
		{"future", func(p *utils.StartupProfile) { p.Measured = now.Add(time.Minute) }, 100 * time.Millisecond, false},
		{"no evidence", func(p *utils.StartupProfile) { p.Loaded = 0 }, 100 * time.Millisecond, false},
		{"beyond limit", func(p *utils.StartupProfile) { p.Down = 300 }, 100 * time.Millisecond, false},
		{"unknown rung", func(p *utils.StartupProfile) { p.Down = 98 }, 100 * time.Millisecond, false},
		{"web without paired evidence", func(p *utils.StartupProfile) { p.Split = true }, 100 * time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := got
			tc.edit(&x)
			calls := 0
			p := pickLaunch(context.Background(), s, 200, true, key, x, func(down int, split bool) time.Duration {
				if down != 100 || split {
					t.Fatal("wrong warm path")
				}
				return tc.idle
			}, func(down int, split bool) core.LaunchSample {
				calls++
				return core.LaunchSample{Idle: 95 * time.Millisecond, Loaded: 120 * time.Millisecond, Delivery: 185, Goodput: 151}
			})
			if !p.HY2 || p.Split || p.Limit != 200 {
				t.Fatal(p)
			}
			if tc.hit && (p.Down != 100 || calls != 0 || p.Source != "cached" || p.Proof.Key != "") {
				t.Fatalf("expected unchanged cache, got %+v", p)
			}
			if !tc.hit && (p.Down != 200 || calls != 1 || p.Source != "measured" || p.Proof.Key != key) {
				t.Fatalf("expected new evidence, got %+v", p)
			}
		})
	}
}

// Why: never write a profile from timeouts, concurrent sweeps or a broken
// keeper. Without a reusable path key, a measurement is for this launch only.
func TestLaunchNoCache(t *testing.T) {
	s := core.BandwidthSchedule{OffDown: 150, PeakDown: 600}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	noWarm := func(int, bool) time.Duration { t.Fatal("unexpected access"); return 0 }
	for _, tc := range []struct {
		ctx         context.Context
		key         string
		sample      core.LaunchSample
		down, calls int
	}{
		{ctx, "path", core.LaunchSample{}, 20, 0},
		{context.Background(), "path", core.LaunchSample{}, 20, 1},
		{context.Background(), "", core.LaunchSample{Idle: 100 * time.Millisecond, Loaded: 135 * time.Millisecond, Delivery: 193, Goodput: 160}, 200, 1},
	} {
		n := 0
		p := pickLaunch(tc.ctx, s, 200, true, tc.key, utils.StartupProfile{}, noWarm, func(int, bool) core.LaunchSample { n++; return tc.sample })
		if p.Down != tc.down || p.Proof.Key != "" || n != tc.calls {
			t.Fatal(p, n)
		}
	}
}

// Why: probes must not borrow the live selector, open a proxy or create a
// production TCP mux session before pacing is installed.
func TestLaunchSidecar(t *testing.T) {
	if !testStartupHome(t) {
		t.Skip("sing-box unavailable")
	}
	if _, err := utils.DefaultPhysicalInterface(); err != nil {
		t.Skip("no physical interface")
	}
	srv := testDualNode()
	srv.DownMbps = 150
	srv.PeakDownMbps = 600
	identity, err := newServerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	paths := startupPaths{hy2: nodeEndpoint{uri: srv.URI()}, reality: nodeEndpoint{uri: srv.StandbyURI()}, webTag: "web-launch"}
	if p, err := newLaunchProbe(context.Background(), srv, paths, 200); err == nil {
		p.Close()
		t.Fatal("accepted unpinned HY2")
	}
	srv.TLSCertPEM, srv.SNI = identity.CertPEM, identity.SNI
	paths.hy2.uri = srv.URI()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	p, err := newLaunchProbe(ctx, srv, paths, 200)
	if err != nil {
		t.Fatal(err)
	}
	dir, pid := p.dir, p.cmd.Process.Pid
	defer func() {
		p.Close()
		if _, err := os.Stat(dir); !os.IsNotExist(err) || utils.IsAlive(pid) {
			t.Error("probe leaked process or staging files")
		}
	}()
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.SingboxConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	seen := map[string]config.OutboundConfig{}
	for _, out := range cfg.Outbounds {
		if out.Multiplex != nil || out.Type == "selector" || out.Type == "direct" || out.TLS == nil || out.TLS.Insecure || out.Server != "127.0.0.1" {
			t.Fatal("unqualified sidecar outbound", out.Tag)
		}
		if out.Type == "hysteria2" && (out.UpMbps != 0 || len(out.TLS.Certificate) == 0 || out.DownMbps > 200) {
			t.Fatal("unbounded trial")
		}
		seen[out.Tag] = out
	}
	for _, in := range cfg.Inbounds {
		if in.Type != "direct" || in.Listen != "127.0.0.1" || in.ListenPort <= 0 || in.OverrideAddress == "" || in.OverridePort == 0 {
			t.Fatal("probe not pinned", in.Tag)
		}
	}
	if seen[core.NativeMember(200, false)].DownMbps != 200 || seen[core.NativeMember(200, true)].DownMbps != 180 || seen[paths.webTag].DownMbps != 20 || seen[core.RealityRateLegTag].Type != "vless" {
		t.Fatal("missing candidate or non-mux TCP")
	}
	for _, tag := range []string{core.NativeMember(200, false), core.RealityRateLegTag} {
		if len(p.paths[tag]) != 1 || len(p.paths[tag][0].egress) != len(core.LegEgressTargets()) || p.paths[tag][0].tuningPort <= 0 {
			t.Fatal("incomplete gate", tag)
		}
	}
}

// Why: reachability of an unauthenticated UDP port cannot prove delivery.
// A dark backup must not hold up a healthy main path. A clearly slower HY2
// exit should not win on the strength of a saved user preference.
func TestLaunchTransport(t *testing.T) {
	for _, tc := range []struct {
		name string
		h, r int
		want bool
	}{
		{"healthy main", 340, 380, true}, {"dead backup", 300, 0, true}, {"sole TCP", 0, 350, false},
		{"TCP much faster", 850, 350, false}, {"neither", 0, 0, false}, {"slow sole exit", 1300, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := preferLaunchHY2(time.Duration(tc.h)*time.Millisecond, time.Duration(tc.r)*time.Millisecond)
			if got != tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestLaunchEligibility(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := testDualNode()
	srv.DownMbps, srv.PeakDownMbps = 150, 600
	paths := startupPaths{hy2: nodeEndpoint{uri: srv.URI()}, reality: nodeEndpoint{uri: srv.StandbyURI()}}
	for _, tc := range []struct {
		leg         string
		tune        bool
		limit, want int
	}{
		{utils.LegAdaptive, true, 200, 200}, {utils.LegAdaptive, true, 230, 0}, {utils.LegAdaptive, false, 200, 0},
		{utils.LegHy2, true, 200, 0}, {utils.LegReality, true, 200, 0},
	} {
		if err := utils.WriteLeg(tc.leg); err != nil {
			t.Fatal(err)
		}
		if err := utils.WriteCeilingSetting(utils.CeilingSetting{Down: tc.limit, Tune: tc.tune}); err != nil {
			t.Fatal(err)
		}
		if got := paths.launchLimit(srv.Schedule()); got != tc.want {
			t.Fatal(tc, got)
		}
	}
}

// Why: on restart an old cached selector no longer supplies a lucky match
// for a manual pin. The generated file itself must contain the right leg.
func TestStartupPinAcrossRestart(t *testing.T) {
	testStartupHome(t)
	srv := testDualNode()
	srv.DownMbps, srv.PeakDownMbps = 150, 600
	srv.PeakStartHour, srv.PeakEndHour = 0, 0
	p := startupPaths{hy2: nodeEndpoint{uri: srv.URI()}, reality: nodeEndpoint{uri: srv.StandbyURI()}}
	target := filepath.Join(utils.MoleDir(), "next.json")
	if err := utils.WriteLeg(utils.LegHy2); err != nil {
		t.Fatal(err)
	}
	if err := saveStartupConfig(p, target, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var cfg config.SingboxConfig
	data, err := os.ReadFile(target)
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		t.Fatal("config")
	}
	for _, o := range cfg.Outbounds {
		if o.Tag == core.ProxySelectorTag && o.Default != srv.Schedule().Member(time.Now()) {
			t.Fatalf("default %q, want manual HY2 on clock profile", o.Default)
		}
	}
}

// Why: a late measurement cannot supersede a new pin. A crash on the
// same link also must not turn a one-time benchmark into a restart loop.
func TestRestartLaunchChoice(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base := &core.Launch{Limit: 200, Down: 100, HY2: true, Split: true, Source: "measured", Proof: utils.StartupProfile{Key: "old"}}
	for _, tc := range []struct {
		name                 string
		limit                int
		changed, interactive bool
		network              string
		wantCalls            int
	}{
		{"same link", 200, false, true, "key", 0}, {"same path web disabled", 200, false, false, "key", 0},
		{"manual", 0, true, false, "other", 0}, {"new network", 200, false, true, "other", 1},
		{"new generation", 200, true, true, "key", 1}, {"different limit", 150, false, true, "key", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			p := restartLaunch(base, tc.limit, tc.changed, tc.interactive, "key", tc.network, func() *core.Launch { n++; return &core.Launch{Limit: tc.limit, Source: "new"} })
			if n != tc.wantCalls || !base.Split {
				t.Fatal(n, base)
			}
			if tc.limit == 0 {
				if p != nil {
					t.Fatal("manual override lost")
				}
				return
			}
			if p == nil || p.Limit != tc.limit || p.Proof.Key != "" {
				t.Fatal(p)
			}
			if n == 0 && (p.Down != 100 || p.Split != tc.interactive || !p.HY2) {
				t.Fatal(p)
			}
		})
	}
}

// Why: the CLI must not announce readiness while the first production exit
// is unverified, even when a state file and daemon PID already exist.
func TestDaemonReadinessWaitsForPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	st := &utils.State{PID: os.Getpid(), PathRechecking: true}
	if err := utils.WriteState(st); err != nil {
		t.Fatal(err)
	}
	if err := waitForDaemonReady(st.PID, 0); err == nil {
		t.Fatal("unverified path counted as ready")
	}
	st.RecordKeepaliveSuccess(100)
	if err := utils.WriteState(st); err != nil {
		t.Fatal(err)
	}
	if err := waitForDaemonReady(st.PID, 0); err != nil {
		t.Fatal(err)
	}
}

// Why: the same daemon can straddle hours of sleep. An engine crash
// cannot turn a stale high rate into a new lease or use an unknown gateway.
func TestRestartLaunchExpires(t *testing.T) {
	for _, tc := range []struct {
		key string
		age time.Duration
	}{
		{"", -time.Minute}, {"key", -2 * time.Hour}, {"key", time.Hour},
	} {
		p := &core.Launch{Limit: 200, Down: 200, HY2: true, Split: true, Measured: time.Now().Add(tc.age)}
		n := 0
		got := restartLaunch(p, 200, false, true, tc.key, tc.key, func() *core.Launch {
			n++
			return &core.Launch{Limit: 200, Down: 50, HY2: true}
		})
		if got.Down == 200 || got.Split || n > 1 || tc.key == "" && n != 0 {
			t.Fatalf("invalid lease renewed: %+v calls=%d", got, n)
		}
	}
}

// Why: a stop request during the temporary engines' lifetime must reach their
// contexts and unwind PID ownership. Only the isolated test child signals itself.
func TestDaemonSignalDuringPreflight(t *testing.T) {
	const flag = "MOLE_TEST_PREFLIGHT_STOP"
	if os.Getenv(flag) == "" {
		t.Setenv("HOME", t.TempDir())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDaemonSignalDuringPreflight$")
		cmd.Env = append(os.Environ(), flag+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("preflight interrupted without cleanup: %v %s", err, out)
		}
		if _, err := os.Stat(utils.PIDPath()); !os.IsNotExist(err) {
			t.Fatal("PID survived cancellation")
		}
		return
	}
	err := runDaemon(func(ctx context.Context, _ time.Time) error {
		if pid, e := utils.ReadPID(); e != nil || pid != os.Getpid() {
			t.Fatal("test daemon never owned its PID")
		}
		if e := syscall.Kill(os.Getpid(), syscall.SIGTERM); e != nil {
			return e
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(3 * time.Second):
			t.Fatal("startup context remained live")
			return nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Why: no fixed upload budget is subtracted from either native session.
// A low historical upload ratio must not suppress paired web calibration.
func TestLaunchWebIndependentOfLegacyUpload(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, err := range []error{utils.WriteLeg(utils.LegAdaptive), utils.SetInteractive(true), utils.WriteCeilingSetting(utils.CeilingSetting{Down: 100, Tune: true})} {
		if err != nil {
			t.Fatal(err)
		}
	}
	p := startupPaths{hy2: nodeEndpoint{uri: "hy2"}, reality: nodeEndpoint{uri: "tcp"}}
	s := core.BandwidthSchedule{OffDown: 150, OffUp: 3, PeakDown: 600}
	if p.interactiveTag(s) == "" {
		t.Fatal("legacy ratio disabled native web trial")
	}
	if err := utils.WriteCeilingSetting(utils.CeilingSetting{Down: 65, Tune: true}); err != nil {
		t.Fatal(err)
	}
	if p.interactiveTag(s) != "" {
		t.Fatal("insufficient download headroom")
	}
}

// Why: an unchanged RTT cannot validate a low rate selected under the old
// two-small-request policy. Neither engine may consume its saved result.
func TestLaunchIgnoresSerialPilotEvidence(t *testing.T) {
	for _, hybrid := range []bool{false, true} {
		paths := startupPaths{hy2: nodeEndpoint{uri: "hy2"}, reality: nodeEndpoint{uri: "reality"}}
		version := "native-up-v1"
		if hybrid {
			version += "/" + core.MasqueRelease
			paths.masque = &masqueProfile{}
		}
		legacy, _ := json.Marshal([]any{version, "instance", "network", "hy2", "reality", 200, false})
		prev := utils.StartupProfile{Key: fmt.Sprintf("%x", sha256.Sum256(legacy)), Measured: time.Now().Add(-time.Minute), Down: 1, Idle: 375 * time.Millisecond, Loaded: 156 * time.Millisecond, Delivery: 1.03, Goodput: .83}
		key := paths.launchKey("instance", "network", 200)
		plan := pickLaunch(context.Background(), core.BandwidthSchedule{OffDown: 150, PeakDown: 600}, 200, false, key, prev, func(int, bool) time.Duration { t.Fatal("old low measurement reused"); return prev.Idle }, func(d int, web bool) core.LaunchSample {
			if d != 200 || web {
				t.Fatal("did not try the user ceiling")
			}
			return core.LaunchSample{Idle: 106 * time.Millisecond, Loaded: 110 * time.Millisecond, Delivery: 198, Goodput: 145}
		})
		if plan.Down != 200 || plan.Source != "measured" || key == "" || plan.Proof.Key != key {
			t.Fatal(plan)
		}
	}
}

// Why: two complete downloads can both miss their declared rates while
// still demonstrating much more than the unmeasured default. Such evidence
// may guide this launch but cannot prove a rate that was never tried.
func TestLaunchTwoHealthyMisses(t *testing.T) {
	s := core.BandwidthSchedule{OffDown: 150, PeakDown: 600}
	for _, tc := range []struct {
		name                      string
		firstLoaded, secondLoaded int
		speed, delivery           float64
		want                      int
	}{
		{"two healthy misses", 118, 111, 59.41, 68.79, 50},
		{"real bottleneck", 118, 111, 9.4, 10, 8},
		{"first queued", 350, 111, 59.41, 68.79, 20},
		{"second queued", 118, 400, 59.41, 68.79, 20},
		{"missing loaded", 118, 0, 59.41, 68.79, 20},
		{"missing download", 118, 111, 0, 0, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			plan := pickLaunch(context.Background(), s, 200, true, "fresh", utils.StartupProfile{}, nil, func(d int, split bool) core.LaunchSample {
				calls++
				if split || calls > 2 || d != []int{200, 100}[calls-1] {
					t.Fatalf("unexpected attempt %d rate=%d", calls, d)
				}
				if calls == 1 {
					return core.LaunchSample{Idle: 110 * time.Millisecond, Loaded: time.Duration(tc.firstLoaded) * time.Millisecond, Delivery: 137.24, Goodput: 111.36}
				}
				return core.LaunchSample{Idle: 141 * time.Millisecond, Loaded: time.Duration(tc.secondLoaded) * time.Millisecond, Delivery: tc.delivery, Goodput: tc.speed}
			})
			if calls != 2 || plan.Down != tc.want || plan.Split || plan.Proof.Key != "" || !plan.Measured.IsZero() || plan.Source == "measured" {
				t.Fatalf("unexpected unproved plan: %+v", plan)
			}
		})
	}
}
