package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Quality/what
func TestAdaptiveRungRequiresUsefulSavings(t *testing.T) {
	// Why: shortening the queue is worth a small speed trade, never a large one.
	for _, tc := range []struct {
		name   string
		mbps   float64
		loaded int
		want   bool
	}{
		{"lower queue", 18, 200, true}, {"too much speed lost", 17, 100, false},
		{"small latency gain", 19, 360, false}, {"faster", 23, 420, true},
		{"queue regression", 40, 530, false}, {"unresponsive", 80, 1100, false},
		{"slower overall", 22, 500, false}, {"no latency", 30, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if beatsRung(governorSample{tc.mbps, time.Duration(tc.loaded) * time.Millisecond}, governorSample{20, 400 * time.Millisecond}) != tc.want {
				t.Fatal(tc)
			}
		})
	}
}

// Safety/what-x-what
func TestAdaptiveRungProtectsForegroundAndHealth(t *testing.T) {
	// Why: only a verified idle comparison may change the live rung, and never the user's seed.
	for _, tc := range []string{"win", "busy", "transport busy", "one good pair", "manual", "pin same seed", "egress", "link", "emergency", "rejected", "ack", "cooldown", "cancel", "changed probe", "lost readback", "unhealthy", "back up"} {
		t.Run(tc, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			if err := utils.WriteLeg(utils.LegAdaptive); err != nil {
				t.Fatal(err)
			}
			if err := utils.WriteCeilingSetting(utils.CeilingSetting{Down: 80, Tune: true}); err != nil {
				t.Fatal(err)
			}
			s := &Supervisor{state: &utils.State{}, hasReality: true, verifyLegEgress: true, stopCh: make(chan struct{}), probeTimeMs: 500, schedule: BandwidthSchedule{OffDown: 150, OffUp: 100}}
			s.fallback.enter(time.Now())
			s.fallback.elected = tc != "emergency"
			var live, probe atomic.Value
			from, to := BandwidthRungTag(80), BandwidthRungTag(65)
			live.Store(from)
			probe.Store(BandwidthRungTag(100))
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/traffic" {
					n := 0
					if strings.HasSuffix(tc, "busy") {
						n = 200000
					}
					fmt.Fprintf(w, `{"up":0,"down":%d}{"up":0,"down":0}`, n)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/delay") {
					if tc == "egress" {
						http.Error(w, "offline", 503)
						return
					}
					fmt.Fprint(w, `{"delay":100}`)
					return
				}
				field := &live
				if r.URL.Path == "/proxies/"+StartupTuneSelector {
					field = &probe
				} else if r.URL.Path != "/proxies/"+ProxySelectorTag {
					http.NotFound(w, r)
					return
				}
				if r.Method == "GET" {
					json.NewEncoder(w).Encode(map[string]any{"now": field.Load()})
					return
				}
				var payload struct{ Name string }
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
					return
				}
				if field == &live && tc == "rejected" {
					http.Error(w, "no", 503)
					return
				}
				if field == &live && tc == "lost readback" {
					w.WriteHeader(204)
					return
				}
				field.Store(payload.Name)
				if field == &live && tc == "ack" && payload.Name == to {
					if err := utils.WriteCeiling(80); err != nil {
						t.Error(err)
					}
				}
				w.WriteHeader(204)
			}))
			defer api.Close()
			s.clash = NewClashClient(api.Listener.Addr().String())
			b := backgroundBudget{transport: adaptiveClock{time.Now(), 0, from}}
			if tc == "transport busy" {
				b.transport = adaptiveClock{}
			}
			if tc == "cooldown" {
				b.rungAt = time.Now().Add(-29 * time.Minute)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			sample := func(_ context.Context, port int) (governorSample, error) {
				calls++
				if live.Load() != from || port != StartupTunePort {
					t.Fatal("foreground moved during test or wrong probe route")
				}
				if calls == 2 {
					switch tc {
					case "manual":
						if err := utils.WriteLeg(utils.LegReality); err != nil {
							t.Fatal(err)
						}
					case "pin same seed":
						if err := utils.WriteCeiling(80); err != nil {
							t.Fatal(err)
						}
					case "link":
						s.invalidateLocalLink()
					case "cancel":
						cancel()
					case "changed probe":
						probe.Store(BandwidthRungTag(30))
					case "unhealthy":
						s.state.LinkBad = true
					}
				}
				if probe.Load() == to && (tc != "one good pair" || calls == 2) {
					return governorSample{19, 150 * time.Millisecond}, nil
				}
				return governorSample{20, 450 * time.Millisecond}, nil
			}
			_, changed := s.adaptiveTick(ctx, &b, from, sample)
			want := tc == "win" || tc == "back up"
			if changed != want || (want && (live.Load() != to || s.ladderTarget() != to || calls != 4)) || (!want && live.Load() != from) || utils.ReadCeiling() != 80 {
				t.Fatalf("changed=%t live=%s target=%s calls=%d", changed, live.Load(), s.ladderTarget(), calls)
			}
			if (strings.HasSuffix(tc, "busy") || tc == "emergency" || tc == "cooldown") && calls != 0 {
				t.Fatal("unexpected bulk download")
			}
			if tc == "win" {
				if s.probeGeneration.Load() == 0 || !s.electedHy2() {
					t.Fatal("new flows still measured on retired rung or election lost")
				}
				s.invalidateLocalLink()
				if s.ladderTarget() != from {
					t.Fatal("rung leaked to a different network")
				}
			}
			if tc == "back up" {
				b.rungAt = time.Now().Add(-31 * time.Minute)
				b.transport = adaptiveClock{time.Now(), 0, to}
				_, changed = s.adaptiveTick(ctx, &b, to, func(_ context.Context, _ int) (governorSample, error) {
					speed := 20.
					if probe.Load() == from {
						speed = 26
					}
					return governorSample{speed, 120 * time.Millisecond}, nil
				})
				if !changed || live.Load() != from || s.ladderTarget() != from {
					t.Fatal("could not recover to seed")
				}
			}
		})
	}
}
