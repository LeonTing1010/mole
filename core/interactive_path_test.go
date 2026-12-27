package core

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/LeonTing1010/mole/utils"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Why: Neither a cached leg nor a late success may strand web requests
// on UDP during fallback, a link change or a user pin. (Safety / failover, P0)
func TestWebFollowsVerifiedHY2(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	set := utils.CeilingSetting{Down: 200, Tune: true}
	for _, err := range []error{utils.WriteCeilingSetting(set), utils.WriteLeg(utils.LegAdaptive), utils.SetInteractive(true)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	var main, web, probe atomic.Value
	probe.Store("proxy-bw-200-u13")
	main.Store("proxy-bw-200")
	web.Store(ProxySelectorTag)
	var failing, stuck, busy, slower atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/traffic" {
			n := 0
			if busy.Load() {
				n = 1200000
			}
			fmt.Fprintf(w, `{"up":%d,"down":0}{"up":%d,"down":0}`, n, n)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/delay") {
			if failing.Load() {
				http.Error(w, "failed", 503)
				return
			}
			ms := 150
			if strings.Contains(r.URL.Path, "web-test") {
				ms = 85
				if slower.Load() {
					ms = 640
				}
			}
			if busy.Load() && !strings.Contains(r.URL.Path, "web-test") {
				ms = 420
			}
			fmt.Fprintf(w, `{"delay":%d}`, ms)
			return
		}
		field := &main
		if r.URL.Path == "/proxies/interactive" {
			field = &web
		} else if r.URL.Path == "/proxies/"+StartupTuneSelector {
			field = &probe
		} else if r.URL.Path != "/proxies/proxy" {
			http.NotFound(w, r)
			return
		}
		if r.Method == "GET" {
			fmt.Fprintf(w, `{"now":%q}`, field.Load())
			return
		}
		var body struct{ Name string }
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid choice")
		}
		if field == &main && InteractiveUp(body.Name) == 0 && web.Load() != ProxySelectorTag {
			t.Error("web was not returned to main before handoff")
		}
		if field != &main || !stuck.Load() {
			field.Store(body.Name)
		}
		w.WriteHeader(204)
	}))
	defer api.Close()
	s := &Supervisor{clash: NewClashClient(api.Listener.Addr().String()), webTag: "web-test", schedule: BandwidthSchedule{OffDown: 150, OffUp: 20, PeakDown: 600, PeakUp: 80}, state: &utils.State{}, hasReality: true, verifyLegEgress: true}
	s.fallback.enter(time.Now())
	ctx := context.Background()
	now := time.Now()
	tick := func(expected string) {
		t.Helper()
		member := s.webTarget(ctx, now, set, 0, "proxy-bw-200")
		now = now.Add(time.Minute)
		if member != expected {
			t.Fatalf("target %s want %s", member, expected)
		}
		if err := s.setMain(ctx, member, main.Load() != member); err != nil {
			t.Fatal(err)
		}
		if s.ladderTarget() != member {
			t.Fatal("probes disagree with primary")
		}
	}
	tick("proxy-bw-200")
	s.fallback.elected = true
	stuck.Store(true)
	if s.setMain(ctx, "proxy-bw-200-u26", true) == nil || web.Load() != ProxySelectorTag {
		t.Fatal("false ack enabled web")
	}
	stuck.Store(false)
	slower.Store(true)
	tick("proxy-bw-200")
	busy.Store(true)
	tick("proxy-bw-200")
	tick("proxy-bw-200-u13-shared")
	if web.Load() != ProxySelectorTag {
		t.Fatal("slower web session occupied bandwidth")
	}
	busy.Store(false)
	main.Store("proxy-bw-200")
	s.linkGeneration.Add(1)
	slower.Store(false)
	tick("proxy-bw-200-u26")
	if web.Load() != "web-test" {
		t.Fatal(web.Load())
	}
	tick("proxy-bw-200-u26")
	busy.Store(true)
	tick("proxy-bw-200-u26")
	tick("proxy-bw-200-u13")
	if s.rateTag(set, 150) != "proxy-bw-150-u10" {
		t.Fatal("neighbor lost upload policy")
	}
	if !s.compareRungs(ctx, set, s.linkGeneration.Load(), 200, 150, func(context.Context, int) (governorSample, error) {
		if probe.Load() == "proxy-bw-150-u10" {
			return governorSample{19, time.Millisecond * 110}, nil
		}
		return governorSample{20, time.Millisecond * 400}, nil
	}) || main.Load() != "proxy-bw-150-u10" || web.Load() != "web-test" || s.ladderTarget() != main.Load() {
		t.Fatal("paired download change under the reduced upload policy failed")
	}
	if err := s.setMain(ctx, RealityLegTag, true); err != nil || web.Load() != ProxySelectorTag {
		t.Fatal("fallback", err)
	}
	s.linkGeneration.Add(1)
	if s.ladderTarget() != "proxy-bw-200" {
		t.Fatal("stale upload history")
	}
	main.Store("proxy-bw-200")
	tick("proxy-bw-200-u26")
	failing.Store(true)
	tick("proxy-bw-200")
	failing.Store(false)
	tick("proxy-bw-200-u26")
	if err := s.clash.SelectProxy(ProxySelectorTag, "proxy-bw-150"); err != nil || web.Load() != ProxySelectorTag {
		t.Fatal("manual selection", err)
	}
	if err := utils.SetInteractive(false); err != nil {
		t.Fatal(err)
	}
	tick("proxy-bw-200")
}

// Why: One lucky probe must not justify taking capacity from an active
// download. Missing and marginal samples never trigger a split. (Quality / delay, P1)
func TestWebRequiresBothWins(t *testing.T) {
	for _, tc := range []struct {
		main, web    int
		active, want bool
	}{
		{500, 401, false, false}, {100, 61, false, false}, {100, 60, false, true},
		{200, 0, false, false}, {200, 230, true, true}, {200, 241, true, false},
		{1500, 1100, true, false}, {0, 100, true, false},
	} {
		if got := betterWeb(tc.main, tc.web, tc.active); got != tc.want {
			t.Fatal(tc)
		}
	}
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/traffic":
			fmt.Fprint(w, `{"up":0,"down":8000000}{"up":0,"down":6000000}`)
		case "/proxies/web-test/delay":
			if calls.Add(1) == 1 {
				fmt.Fprint(w, `{"delay":70}`)
			} else {
				fmt.Fprint(w, `{"delay":180}`)
			}
		case "/proxies/proxy-bw-200/delay":
			fmt.Fprint(w, `{"delay":200}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	s := &Supervisor{clash: NewClashClient(api.Listener.Addr().String()), webTag: "web-test"}
	kind, ms, win := s.pathSample(context.Background(), "proxy-bw-200", false)
	if win || kind != unknownLoad || ms != 200 || calls.Load() != 2 {
		t.Fatal(win, kind, ms, calls.Load())
	}
}
