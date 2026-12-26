package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

func TestAdaptiveBothPairsAndLatency(t *testing.T) {
	for _, tc := range []struct {
		name         string
		speed, delay int
		failed, want bool
	}{
		{"repeatable", 25, 200, false, true}, {"just 20 percent", 24, 100, false, false},
		{"lost more latency than saved", 25, 300, false, false}, {"slow despite gain", 200, 1001, false, false}, {"missing latency", 25, 0, false, false}, {"incomplete", 25, 100, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ports []int
			got := fasterLeg(1, 2, func(p int) (governorSample, error) {
				ports = append(ports, p)
				s := governorSample{20, 100 * time.Millisecond}
				if len(ports) == 2 {
					s.mbps = 30
				}
				if len(ports) == 3 {
					if tc.failed {
						return governorSample{}, errors.New("lost sample")
					}
					return governorSample{float64(tc.speed), time.Duration(tc.delay) * time.Millisecond}, nil
				}
				return s, nil
			})
			if got != tc.want || got && !slices.Equal(ports, []int{1, 2, 2, 1}) {
				t.Fatalf("got %v, ports %v", got, ports)
			}
		})
	}
	calls := 0
	if fasterLeg(1, 2, func(port int) (governorSample, error) { calls++; return governorSample{20, time.Second}, nil }) || calls != 2 {
		t.Fatal("failed first pair must end the comparison")
	}
}

func TestAdaptiveClockBoundsTraffic(t *testing.T) {
	now := time.Now()
	c := adaptiveClock{now, 2, "proxy-bw-80"}
	if c.due(now.Add(7*time.Minute), 3, "other") || c.due(now.Add(59*time.Minute), 2, c.rung) ||
		!c.due(now.Add(time.Hour), 2, c.rung) || !c.due(now.Add(8*time.Minute), 3, c.rung) || !c.due(now.Add(9*time.Minute), 2, "other") {
		t.Fatal("comparison budget")
	}
}

func TestAdaptiveSelectionAndInvalidation(t *testing.T) {
	for _, tc := range []string{"udp", "tcp", "seed", "seed failure", "manual", "egress", "ack", "link", "ceiling", "selector", "stop", "emergency", "cancel", "unhealthy", "retired mode", "rejected"} {
		t.Run(tc, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			if strings.HasPrefix(tc, "seed") {
				if err := utils.WriteLeg(utils.LegHy2); err != nil {
					t.Fatal(err)
				}
			}
			if err := utils.WriteLeg(utils.LegAdaptive); err != nil {
				t.Fatal(err)
			}
			if err := utils.WriteCeiling(80); err != nil {
				t.Fatal(err)
			}
			s := &Supervisor{hasReality: true, verifyLegEgress: true, state: &utils.State{}, stopCh: make(chan struct{}), schedule: BandwidthSchedule{OffDown: 150, OffUp: 100}}
			var proxy, probe atomic.Value
			from, to := RealityLegTag, BandwidthRungTag(80)
			if tc == "tcp" || tc == "emergency" {
				from, to = to, from
				s.fallback.enter(time.Now())
				s.fallback.elected = tc == "tcp"
			}
			proxy.Store(from)
			probe.Store(BandwidthRungTag(150))
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				field := &proxy
				if strings.HasSuffix(r.URL.Path, "/"+Hy2ProbeSelectorTag) {
					field = &probe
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
				if tc == "rejected" && field == &proxy {
					w.WriteHeader(503)
					return
				}
				field.Store(payload.Name)
				if tc == "ack" && field == &proxy && payload.Name == to {
					if err := utils.ClearLeg(); err != nil {
						t.Error(err)
					}
				}
				w.WriteHeader(204)
			}))
			defer api.Close()
			s.clash = NewClashClient(api.Listener.Addr().String())
			s.legProbeFn = func(port, timeout int) (time.Duration, error) {
				if tc == "egress" || tc == "seed failure" {
					return 0, errors.New("no HTTPS")
				}
				return 50 * time.Millisecond, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if strings.HasPrefix(tc, "seed") {
				s.seedAdaptive(ctx, s.probeGeneration.Load())
				if s.electedHy2() != (tc == "seed") || (proxy.Load() == to) != (tc == "seed") {
					t.Fatal("seed verification")
				}
				return
			}
			var clock adaptiveClock
			n := 0
			got := s.compareTransports(ctx, &clock, from, func(_ context.Context, port int) (governorSample, error) {
				n++
				if n == 2 {
					switch tc {
					case "manual":
						if err := utils.WriteLeg(utils.LegReality); err != nil {
							t.Fatal(err)
						}
					case "link":
						s.probeGeneration.Add(1)
					case "ceiling":
						if err := utils.WriteCeiling(50); err != nil {
							t.Fatal(err)
						}
					case "selector":
						probe.Store(BandwidthRungTag(50))
					case "stop":
						close(s.stopCh)
					case "cancel":
						cancel()
					case "unhealthy":
						s.state.KeepaliveFails = 1
					case "retired mode":
						if err := utils.ClearLeg(); err != nil {
							t.Fatal(err)
						}
					}
				}
				speed := 20.
				if (port == LegGatePort) == (to != RealityLegTag) {
					speed = 35
				}
				return governorSample{speed, 100 * time.Millisecond}, nil
			})
			want := tc == "udp" || tc == "tcp"
			if got != want || (want && proxy.Load() != to) || (!want && proxy.Load() != from) {
				t.Fatalf("switched=%t, selection=%v", got, proxy.Load())
			}
			if s.electedHy2() != (tc == "udp") {
				t.Fatal("incorrect speed selection state")
			}
			if tc == "emergency" && n != 0 {
				t.Fatal("comparison interrupted recovery")
			}
			if tc == "udp" {
				s.fallback.since = time.Now().Add(-2 * time.Hour)
				if pick, _ := s.schedulerPickLeg(to, "80"); pick != to {
					t.Fatal("automatic return overrode the downloaded result")
				}
				s.handoffToPrimary(s.probeGeneration.Load(), "health failed")
				if s.onFallback() || proxy.Load() != RealityLegTag {
					t.Fatal("health cannot override speed preference")
				}
			}
		})
	}
}

func TestAdaptiveDownloadSavingsCanCoverModerateQueueing(t *testing.T) {
	base := governorSample{11.22, 119 * time.Millisecond}
	candidate := governorSample{19.55, 240 * time.Millisecond}
	if !beatsLeg(candidate, base) {
		t.Fatal("large savings on the same payload should outweigh the small request delay")
	}
	if beatsLeg(governorSample{195.5, candidate.loaded}, governorSample{112.2, base.loaded}) {
		t.Fatal("fast transfers cannot mask the same queue delay")
	}
}
