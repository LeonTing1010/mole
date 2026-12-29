package core

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Why: an HTTP 200 alone could be an unrelated route, proxy portal or wrong
// address family. Reject ambiguous records, including multiple ip fields.
func TestMasqueExitIdentity(t *testing.T) {
	for _, x := range []struct {
		body, addr string
		ok         bool
	}{
		{"ip=192.0.2.2\n", "192.0.2.2", true},
		{"a=b\nip=2001:0db8::1\n", "2001:db8::1", true},
		{"ip=192.0.2.2\n", "192.0.2.3", false},
		{"ip=::ffff:192.0.2.2\n", "192.0.2.2", false},
		{"ip=192.0.2.2\nip=192.0.2.3\n", "192.0.2.2", false},
		{"otherip=192.0.2.2\n", "192.0.2.2", false},
	} {
		if matchMasqueExit([]byte(x.body), netip.MustParseAddr(x.addr)) != x.ok {
			t.Error(x)
		}
	}
}

// Why: a small echo may fit even when the minimum IPv6 packet is dropped.
// The complete, unique 1280-byte inner packet has to survive in both directions.
func TestMasqueFullPacket(t *testing.T) {
	for _, size := range []int{1252, 1232} {
		for _, valid := range []bool{true, false} {
			sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan int, 1)
			go func() {
				buf := make([]byte, 1500)
				n, from, _ := sock.ReadFromUDP(buf)
				if n > 0 {
					if !valid {
						buf[n-1] ^= 1
					}
					sock.WriteToUDP(buf[:n], from)
				}
				done <- n
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			got := masqueEcho(ctx, sock.LocalAddr().(*net.UDPAddr).Port, size)
			cancel()
			sock.Close()
			if n := <-done; n != size || (got > 0) != valid {
				t.Errorf("size %d got %v valid %v", n, got, valid)
			}
		}
	}
}

// Why: successful throughput or one working family cannot qualify a relay.
// A pin or link change between PUT and GET must also undo that write.
func TestMasqueSelection(t *testing.T) {
	for _, primary := range []bool{false, true} {
		selector, fallback := MasqueSelector, ProxySelectorTag
		if primary {
			selector, fallback = ProxySelectorTag, RealityLegTag
		}
		for _, scenario := range []string{"good", "missing", "changed", "ambiguous", "refused", "stale"} {
			t.Run(selector+"/"+scenario, func(t *testing.T) {
				var selected atomic.Value
				selected.Store(fallback)
				var moved atomic.Bool
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/proxies/"+selector {
						t.Error(r.URL.Path)
					}
					if r.Method == "PUT" {
						var b struct{ Name string }
						if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
							t.Error(err)
						}
						if scenario != "refused" {
							selected.Store(b.Name)
						}
						if b.Name == MasqueEndpoint {
							if scenario == "changed" {
								moved.Store(true)
							}
							if scenario == "ambiguous" {
								w.WriteHeader(500)
								return
							}
						}
						w.WriteHeader(204)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"now": selected.Load()})
				}))
				defer srv.Close()
				s := &Supervisor{clash: NewClashClient(srv.Listener.Addr().String()), state: &utils.State{}}
				if primary {
					s.primaryExit = netip.MustParseAddr("192.0.2.1")
				}
				proof := MasqueProof{IPv4: 1, IPv6: 1, UDP4: 1, UDP6: 1}
				if scenario == "missing" {
					proof.UDP6 = 0
				}
				if err := s.confirmMasque(t.Context(), proof, func() bool { return scenario != "stale" && !moved.Load() }); err != nil {
					t.Fatal(err)
				}
				if scenario != "good" && selected.Load() != fallback {
					t.Fatal("wrong rollback", selected.Load())
				}
				if (selected.Load() == MasqueEndpoint) != (scenario == "good") || (s.state.MasqueStatus == "active") != (scenario == "good") {
					t.Fatal(selected.Load(), s.state.MasqueStatus)
				}
			})
		}
	}
}

// Why: the gateway can change while keeping the same Wi-Fi address, even
// without ceiling tune. Neither that change nor a manual pin can reuse proof.
func TestMasqueLinkOnlyChanges(t *testing.T) {
	s := &Supervisor{masque: &MasquePlan{}}
	const path = "en0/192.0.2.3"
	if s.needsPathRestart(path, path, "192.0.2.1") {
		t.Fatal("spurious restart")
	}
	s.linkGeneration.Add(1)
	if !s.needsPathRestart(path, path, "192.0.2.2") {
		t.Fatal("stale approval after gateway-only change")
	}
	s.rebuilding.Store(true)
	if s.needsPathRestart(path, path, "192.0.2.2") {
		t.Fatal("overlapping restart")
	}
}

// Why: a local beta startup error (e.g. unsupported TUN stack) must not
// strand the primary. A canceled boot must never spawn a second process.
func TestMasqueEngineFailureUsesStandardOnce(t *testing.T) {
	for _, scenario := range []string{"fallback", "cancel", "invalid", "both"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fallback := &Launch{Source: "standard-recovery"}
			s := &Supervisor{state: &utils.State{}, masque: &MasquePlan{Recovery: func() (*Launch, ReplanFunc, error) {
				if scenario == "invalid" {
					return nil, nil, errors.New("invalid stable config")
				}
				return fallback, func(context.Context, *Launch, bool) (*Launch, error) { return fallback, nil }, nil
			}}}
			s.launch.Store(&Launch{Source: "beta"})
			var starts []bool
			err := s.startFirstEngine(ctx, func(_ string, ip bool) error {
				starts = append(starts, ip)
				if scenario == "cancel" {
					cancel()
				}
				if ip || scenario == "both" {
					return errors.New("start failed")
				}
				return nil
			})
			if (err == nil) != (scenario == "fallback") {
				t.Fatal(err)
			}
			want := 1
			if scenario == "fallback" || scenario == "both" {
				want = 2
			}
			if len(starts) != want || !starts[0] || want == 2 && starts[1] {
				t.Fatal("unexpected retries", starts)
			}
			if scenario == "fallback" && (s.masque != nil || s.launch.Load() != fallback || s.replan == nil) {
				t.Fatal("reused beta after recovery")
			}
		})
	}
}

// Why: the four endpoint tests bypass the application selector and DNS.
// A failed real request must be retried on the verified fallback. Never
// publish a success from the previous uplink or a failed rollback.
func TestMasquePrimaryDelivery(t *testing.T) {
	for _, scenario := range []string{"healthy", "dns", "both", "refused", "stale", "pinned", "stable"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			if err := utils.WriteLeg(utils.LegAdaptive); err != nil {
				t.Fatal(err)
			}
			var member atomic.Value
			member.Store(MasqueEndpoint)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/proxies/"+ProxySelectorTag {
					t.Error(r.URL.Path)
				}
				if r.Method == "PUT" {
					var b struct{ Name string }
					if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.Name != RealityLegTag {
						t.Error("unexpected fallback", b.Name)
					}
					if scenario != "refused" {
						member.Store(b.Name)
					}
					w.WriteHeader(204)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"now": member.Load()})
			}))
			defer api.Close()
			s := NewSupervisor("", "fixture", SupervisorOpts{Masque: &MasquePlan{}, PrimaryExit: netip.MustParseAddr("192.0.2.1"), PrimaryBegan: time.Now().Add(-time.Second), ClashAddr: api.Listener.Addr().String()})
			s.recordMasque("active")
			if scenario == "stable" {
				s.masque = nil
				s.recordMasque("standard-engine")
			}
			if scenario != "stable" && !s.masqueEnabled() {
				t.Fatal("required HY2 scheduler")
			}
			calls := 0
			err := s.checkPrimary(t.Context(), func() bool { return scenario != "stale" || calls == 0 }, func() time.Duration {
				calls++
				if calls > 2 {
					t.Fatal("unbounded exit verification")
				}
				if calls == 1 && scenario == "pinned" {
					if e := utils.WriteLeg(utils.LegReality); e != nil {
						t.Fatal(e)
					}
				}
				if scenario == "both" || calls == 1 && (scenario == "dns" || scenario == "refused") {
					return 0
				}
				return 20 * time.Millisecond
			})
			st := s.snapshot()
			if !st.MasquePrimary {
				t.Fatal("lost startup mode")
			}
			if err == nil && (st.StartupElapsedMs < 1000 || st.PathRechecking || st.LastProbeVerdict != utils.ProbeAlive) {
				t.Fatal("missing startup proof")
			}
			if err != nil && st.StartupElapsedMs != 0 {
				t.Fatal("failed path has a startup time")
			}
			switch scenario {
			case "healthy":
				if err != nil || st.StartupMember != MasqueEndpoint || calls != 1 {
					t.Fatal("healthy path rejected", err)
				}
			case "dns", "pinned":
				if err != nil || st.StartupMember != RealityLegTag || calls != 2 || member.Load() != RealityLegTag || st.MasqueStatus != "fallback" {
					t.Fatal("unproved fallback", err)
				}
			case "stable":
				if err != nil || st.StartupMember != RealityLegTag || calls != 1 || st.MasqueStatus != "standard-engine" {
					t.Fatal("unproved stable recovery", err)
				}
			default:
				if err == nil || st.StartupMember != "" || !st.LastKeepaliveAt.IsZero() {
					t.Fatal("published failed or obsolete route")
				}
			}
		})
	}
}

// Why: one lost request should not retire a working main route. Repeated
// HTTPS failures must count even when the tunnel's UDP echo is healthy.
func TestMasquePrimaryHealth(t *testing.T) {
	st := &utils.State{MasquePrimary: true, MasqueStatus: "active", ConsecutiveFails: 1}
	if primaryDeliveryFailed(st) {
		t.Fatal("single miss")
	}
	st.ConsecutiveFails++
	if !primaryDeliveryFailed(st) {
		t.Fatal("missed application failure")
	}
	st.LinkBad = true
	if primaryDeliveryFailed(st) {
		t.Fatal("convicted transport on bad local link")
	}
	st.LinkBad = false
	st.ConsecutiveFails = 0
	st.KeepaliveFails = utils.KeepaliveFailThreshold
	if !primaryDeliveryFailed(st) {
		t.Fatal("missed stuck path")
	}
	st.MasquePrimary = false
	if primaryDeliveryFailed(st) {
		t.Fatal("changed optional relay policy")
	}
}
