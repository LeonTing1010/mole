package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Why: an engine PID does not prove which leg the first connection takes.
// Require actual selection, a fresh production exit and a surviving operator
// intent before recording the choice or saving evidence.
func TestActivateLaunch(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		requested                         bool
		tcp, split, failH, failR, failWeb bool
		change                            string
		main, web                         string
	}{
		{name: "shared", main: NativeMember(100, false), web: ProxySelectorTag},
		{name: "requested", requested: true, main: NativeMember(100, false), web: ProxySelectorTag},
		{name: "requested HY2 unhealthy", requested: true, failH: true, main: RealityLegTag, web: ProxySelectorTag},
		{name: "changed startup rate", requested: true, change: "rate"},
		{name: "split", split: true, main: NativeMember(100, true), web: "web-test"},
		{name: "web unhealthy", split: true, failWeb: true, main: NativeMember(100, false), web: ProxySelectorTag},
		{name: "hy2 unhealthy", split: true, failH: true, main: RealityLegTag, web: ProxySelectorTag},
		{name: "tcp", tcp: true, main: RealityLegTag, web: ProxySelectorTag},
		{name: "tcp unhealthy", tcp: true, failR: true, main: NativeMember(100, false), web: ProxySelectorTag},
		{name: "no exit", failH: true, failR: true, main: NativeMember(100, false), web: ProxySelectorTag},
		{name: "new pin", change: "pin"},
		{name: "new link", change: "link"},
		{name: "late cancellation", change: "cancel"},
		{name: "stop during verification", change: "stop"},
		{name: "stale production selector", change: "selector"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			setting := utils.CeilingSetting{Down: 200, Tune: true}
			for _, err := range []error{utils.WriteCeilingSetting(setting), utils.WriteLeg(utils.LegAdaptive), utils.SetInteractive(true)} {
				if err != nil {
					t.Fatal(err)
				}
			}
			plan := &Launch{Limit: 200, Down: 100, HY2: !tc.tcp, Split: tc.split, Source: "measured"}
			if tc.requested {
				if err := utils.WriteStartupRate(100); err != nil {
					t.Fatal(err)
				}
				plan.RequestedDown, plan.Source = 100, "requested"
			} else if !tc.tcp {
				plan.Proof = utils.StartupProfile{Key: "origin", Down: 100, Split: tc.split}
			}
			chosen := NativeMember(100, tc.split)
			live := map[string]string{ProxySelectorTag: chosen, Hy2ProbeSelectorTag: chosen, WebSelector: ProxySelectorTag}
			if tc.split {
				live[WebSelector] = "web-test"
			}
			if tc.tcp {
				live[ProxySelectorTag] = RealityLegTag
			}
			if tc.change == "selector" {
				live[ProxySelectorTag] = "old"
			}
			var mu sync.Mutex
			requests := 0
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests++
				if r.URL.Path == "/version" {
					fmt.Fprint(w, "{}")
					return
				}
				if r.URL.Path == "/proxies/web-test/delay" {
					if tc.failWeb {
						http.Error(w, "offline", 503)
						return
					}
					fmt.Fprint(w, `{"delay":120}`)
					return
				}
				tag := strings.TrimPrefix(r.URL.Path, "/proxies/")
				if _, ok := live[tag]; !ok {
					t.Error("unexpected background request", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if r.Method == "GET" {
					fmt.Fprintf(w, `{"now":%q}`, live[tag])
					return
				}
				var body struct{ Name string }
				if json.NewDecoder(r.Body).Decode(&body) != nil {
					t.Error("bad selection")
				}
				if tag == ProxySelectorTag && live[WebSelector] != "proxy" {
					t.Error("orphaned split")
				}
				live[tag] = body.Name
				w.WriteHeader(http.StatusNoContent)
			}))
			defer api.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := NewSupervisor("", "fixture", SupervisorOpts{ClashAddr: api.Listener.Addr().String(), Schedule: BandwidthSchedule{OffDown: 150, OffUp: 20, PeakDown: 600}, HasRealityLeg: true, VerifyLegEgress: true, WebTag: "web-test", Launch: plan})
			probes := 0
			s.legProbeFn = func(port, timeout int) (time.Duration, error) {
				probes++
				// A slow remote exit must leave the local selector lock free.
				if !s.legDecisionMu.TryLock() {
					t.Error("external probe blocked selector commits")
				} else {
					s.legDecisionMu.Unlock()
				}
				switch tc.change {
				case "rate":
					if err := utils.WriteStartupRate(200); err != nil {
						t.Fatal(err)
					}
				case "pin":
					if err := utils.WriteLeg(utils.LegReality); err != nil {
						t.Fatal(err)
					}
				case "link":
					s.invalidateLocalLink()
				case "cancel":
					cancel()
				case "stop":
					close(s.stopCh)
				}
				if port == LegGatePort && tc.failH || port == BrutalKeeperPort && tc.failR {
					return 0, errors.New("no exit")
				}
				return 120 * time.Millisecond, nil
			}
			err := s.verifyLaunch(ctx, plan, 0)
			if err == nil && tc.name == "tcp unhealthy" {
				// An engine restart must preserve the dwell and TCP return test.
				since := s.fallback.since
				restart := *s.launch.Load()
				restart.Source = "restart"
				err = s.verifyLaunch(ctx, &restart, 0)
				if s.fallback.since != since || s.state.BandwidthProfile != "fallback-hy2/tuned" {
					t.Fatal("restart promoted or extended an emergency leg")
				}
			}
			mu.Lock()
			defer mu.Unlock()
			evidence := utils.ReadStartupProfile()
			if tc.change != "" {
				if err == nil || evidence.Key != "" || s.electedHy2() {
					t.Fatal("stale result committed", err, evidence.Key)
				}
				return
			}
			if err != nil || probes == 0 || live[ProxySelectorTag] != tc.main || live[WebSelector] != tc.web {
				t.Fatalf("gate err=%v probes=%d members=%v", err, probes, live)
			}
			if live[Hy2ProbeSelectorTag] != s.ladderTarget() {
				t.Fatalf("probe %s ladder %s", live[Hy2ProbeSelectorTag], s.ladderTarget())
			}
			if s.state.PathRechecking != (tc.failR && tc.failH) || s.state.BandwidthDownMbps != 100 || !s.state.AdaptiveLeg {
				t.Fatal("incorrect readiness")
			}
			if (evidence.Key != "") != (!tc.requested && !tc.tcp && !tc.failWeb && !tc.failH) {
				t.Fatal("unexpected reuse evidence", evidence.Key)
			}
			if tc.failR && !tc.failH && (!s.onFallback() || s.electedHy2()) {
				t.Fatal("emergency route lost its recovery")
			}
			if s.tunedDown(setting) != 100 || s.launchPlan(setting) == nil {
				t.Fatal("lost limit/selected separation")
			}
			before := requests
			if reserved, changed := s.adaptiveTick(ctx, &backgroundBudget{}, tc.main, func(context.Context, int) (governorSample, error) {
				t.Fatal("post-start benchmark")
				return governorSample{}, nil
			}); reserved || changed || requests != before {
				t.Fatal("background race scheduled")
			}
			if tc.name == "split" {
				if err := utils.SetInteractive(false); err != nil {
					t.Fatal(err)
				}
				if s.ladderTarget() != NativeMember(100, false) {
					t.Fatal("web pin ignored")
				}
			}
			if err := utils.WriteCeiling(150); err != nil {
				t.Fatal(err)
			}
			if s.ladderTarget() != BandwidthRungTag(150) || s.launchPlan(utils.ReadCeilingSetting()) != nil {
				t.Fatal("manual pin overridden")
			}
			s.linkGeneration.Add(1)
			if s.launchPlan(setting) != nil {
				t.Fatal("retired link reused")
			}
		})
	}
}

// Why: the old first scheduler tick re-ran the inherited election and
// rewrote the budget, even when the first production member was correct.
// Simulate an unavailable optional TCP module. No pre-warm, rate push,
// web competition or selector write may delay the healthy HY2 session.
func TestStableLaunchScheduler(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, err := range []error{utils.WriteLeg(utils.LegHy2), utils.WriteLeg(utils.LegAdaptive), utils.SetInteractive(true), utils.WriteCeilingSetting(utils.CeilingSetting{Down: 200, Tune: true})} {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := NativeMember(100, false)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("selector write on settled route", r.URL.Path)
		}
		switch r.URL.Path {
		case "/version":
			fmt.Fprint(w, "{}")
		case "/proxies/proxy":
			fmt.Fprintf(w, `{"now":%q}`, want)
		case "/proxies/interactive":
			fmt.Fprint(w, `{"now":"proxy"}`)
		default:
			t.Error("unexpected post-start request", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	s := NewSupervisor("", "test", SupervisorOpts{Schedule: BandwidthSchedule{OffDown: 150, OffUp: 20, PeakDown: 600}, HasRealityLeg: true, VerifyLegEgress: true, WebTag: "web-test", ClashAddr: api.Listener.Addr().String(), Launch: &Launch{HY2: true, Limit: 200, Down: 100, Source: "cached"}, PacingReady: make(chan struct{})})
	s.fallback.enter(time.Now())
	s.fallback.elected = true
	s.legProbeFn = func(int, int) (time.Duration, error) {
		t.Error("unexpected re-election")
		return 0, errors.New("re-election")
	}
	s.schedulerPoke = make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); s.runBandwidthScheduler(ctx) }()
	for range 2 {
		s.schedulerPoke <- struct{}{}
		select {
		case <-s.linkPoke:
		case <-ctx.Done():
			t.Error("blocked on standby")
		}
	}
	cancel()
	<-done
	snap := s.snapshot()
	if snap.BandwidthDownMbps != 100 || snap.BandwidthProfile != "adaptive-hy2/tuned" || !s.electedHy2() {
		t.Fatal("lost launch choice")
	}
}

// Why: when a dedicated web route fails, return its bandwidth once.
// Do not re-enter split on the next quiet minute or apply an answer that
// arrived after a link change.
func TestLaunchWebRetiresOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	setting := utils.CeilingSetting{Down: 200, Tune: true}
	for _, e := range []error{utils.WriteCeilingSetting(setting), utils.WriteLeg(utils.LegAdaptive), utils.SetInteractive(true)} {
		if e != nil {
			t.Fatal(e)
		}
	}
	var n atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/proxies/web-test/delay" {
			t.Error("unexpected bulk or comparison", r.URL.Path)
		}
		n.Add(1)
		http.Error(w, "web offline", 503)
	}))
	defer api.Close()
	plan := &Launch{Down: 200, Limit: 200, HY2: true, Split: true}
	s := NewSupervisor("", "test", SupervisorOpts{Schedule: BandwidthSchedule{OffDown: 150, PeakDown: 600}, HasRealityLeg: true, VerifyLegEgress: true, ClashAddr: api.Listener.Addr().String(), WebTag: "web-test", Launch: plan})
	s.fallback.enter(time.Now())
	s.fallback.elected = true
	for range 3 {
		s.checkLaunchWeb(context.Background())
		if s.rateTag(setting, 200) != NativeMember(200, false) {
			t.Fatal("kept broken secondary")
		}
	}
	if n.Load() != 1 || !plan.Split {
		t.Fatal("reopened secondary, or mutated immutable plan", n.Load())
	}
}

// Why: invalidation can arrive before the engine is rebuilt. Never fall
// through to the old idle comparisons or raise the rate to a bare limit
// in this gap, even when the interface retains its address.
func TestLaunchRetiredBetweenEngines(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	setting := utils.CeilingSetting{Down: 200, Tune: true}
	for _, e := range []error{utils.WriteCeilingSetting(setting), utils.WriteLeg(utils.LegAdaptive), utils.SetInteractive(true)} {
		if e != nil {
			t.Fatal(e)
		}
	}
	s := NewSupervisor("", "test", SupervisorOpts{Schedule: BandwidthSchedule{OffDown: 150, OffUp: 20, PeakDown: 600}, HasRealityLeg: true, VerifyLegEgress: true, WebTag: "web-test", Launch: &Launch{Limit: 200, Down: 100, HY2: true, Split: true}})
	s.fallback.enter(time.Now())
	s.fallback.elected = true
	s.invalidateLocalLink()
	if got := s.tunedDown(setting); got != 20 {
		t.Fatalf("retired path got %d", got)
	}
	if s.ladderTarget() != NativeMember(20, false) {
		t.Fatal(s.ladderTarget())
	}
	if !s.startupPolicy(setting) {
		t.Fatal("legacy downloads armed on retired link")
	}
	if !s.needsPathRestart("en0/192.0.2.2", "en0/192.0.2.2", "192.0.2.1") {
		t.Fatal("missed gateway-only switch")
	}
	if s.needsPathRestart("en0/192.0.2.2", "en0/192.0.2.2", "") {
		t.Fatal("restarted without a gateway")
	}
	if err := utils.WriteCeiling(150); err != nil {
		t.Fatal(err)
	}
	if s.ladderTarget() != BandwidthRungTag(150) {
		t.Fatal("retirement masked a pin")
	}
}

// Why: during service either leg may fail. A same-link engine crash must
// respect the live recovery state before any listener can accept traffic.
func TestRestartFollowsLiveLeg(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, err := range []error{utils.WriteLeg(utils.LegAdaptive), utils.WriteCeilingSetting(utils.CeilingSetting{Down: 200, Tune: true}), utils.SetInteractive(true)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, on := range []bool{true, false} {
		original := &Launch{Limit: 200, Down: 100, HY2: !on, Split: !on}
		stop := errors.New("stop before engine start")
		s := NewSupervisor("", "fixture", SupervisorOpts{
			Schedule: BandwidthSchedule{OffDown: 150, OffUp: 20, PeakDown: 600}, HasRealityLeg: true, VerifyLegEgress: true, Launch: original,
			Replan: func(_ context.Context, live *Launch, changed bool) (*Launch, error) {
				if changed || live == nil || live.HY2 != on || live.Split {
					t.Errorf("live HY2=%t, reused %+v", on, live)
				}
				return nil, stop
			},
		})
		if on {
			s.fallback.enter(time.Now())
		}
		if err := s.restartEngine(context.Background()); err != stop || original.HY2 == on || original.Split == on {
			t.Fatal("rewrote original plan or missed replan", err)
		}
	}
}

// Why: a bad local configuration or an engine that fails to start must not
// turn a single network change into one large download per retry.
func TestRestartBudgetAcrossFailedStarts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	original := &Launch{Limit: 200, Down: 100, HY2: true}
	stop := errors.New("local engine check rejected config")
	measures := 0
	s := NewSupervisor("", "fixture", SupervisorOpts{Launch: original,
		Replan: func(_ context.Context, live *Launch, changed bool) (*Launch, error) {
			if changed {
				measures++
				return &Launch{Limit: 200, Down: 50, HY2: true}, stop
			}
			if live == nil || live.Down != 50 {
				t.Fatal("lost the pending budget")
			}
			return live, stop
		},
	})
	for i := 1; i <= 2; i++ {
		s.linkGeneration.Add(1)
		for range 3 {
			if err := s.restartEngine(context.Background()); err != stop || s.launch.Load() != original {
				t.Fatal("unverified plan published", err)
			}
		}
		if measures != i {
			t.Fatalf("%d measurements for %d link changes", measures, i)
		}
	}
}
