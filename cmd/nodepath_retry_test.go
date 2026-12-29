package cmd

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Why: the slower family can take the entire session when just the first
// preferred UDP reply goes missing. A retry must fit in the existing round.
func TestStartupPreferredHY2FirstRound(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name, mode    string
		first, second time.Duration
		refused       bool
		ipv6          bool
		count         int32
		elapsed       time.Duration
	}{
		{"healthy", utils.LegAdaptive, 110 * ms, 0, false, false, 1, 110 * ms},
		{"first reply missing", utils.LegAdaptive, 0, 110 * ms, false, false, 2, 360 * ms},
		{"late first still wins", utils.LegAdaptive, 300 * ms, 0, false, false, 2, 300 * ms},
		{"both silent use IPv6", utils.LegAdaptive, 0, 0, false, true, 2, 800 * ms},
		{"refused use IPv6", utils.LegAdaptive, 15 * ms, 0, true, true, 1, 210 * ms},
		{"manual pin unchanged", utils.LegHy2, 0, 110 * ms, false, true, 1, 800 * ms},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			if err := utils.WriteLeg(tc.mode); err != nil {
				t.Fatal(err)
			}
			srv := testDualNode()
			synctest.Test(t, func(t *testing.T) {
				var sent, active atomic.Int32
				start := time.Now()
				paths, err := selectStartupPaths(t.Context(), srv, func(ctx context.Context, leg, addr string, limit time.Duration) (time.Duration, utils.ProbeVerdict, error) {
					active.Add(1)
					defer active.Add(-1)
					host, _, _ := net.SplitHostPort(addr)
					if leg == "reality" {
						return ms, utils.ProbeAlive, nil
					}
					d := 210 * ms
					if host == srv.IP {
						n := sent.Add(1)
						d = tc.first
						if n == 2 {
							d = tc.second
						}
						if time.Since(start)+limit > 800*ms {
							t.Errorf("attempt exceeds first round (%v + %v)", time.Since(start), limit)
						}
					}
					timeout := d == 0 || d > limit
					if timeout {
						d = limit
					}
					select {
					case <-ctx.Done():
						return 0, utils.ProbeError, ctx.Err()
					case <-time.After(d):
					}
					if timeout {
						return 0, utils.ProbeSilent, nil
					}
					if tc.refused && host == srv.IP {
						return 0, utils.ProbeRefused, nil
					}
					return d, utils.ProbeAlive, nil
				})
				want := srv.IP
				if tc.ipv6 {
					want = srv.IPv6
				}
				got, _, _ := net.SplitHostPort(paths.hy2.addr)
				if err != nil || got != want || sent.Load() != tc.count || active.Load() != 0 || time.Since(start) != tc.elapsed {
					t.Fatalf("selected %s, sent %d, pending %d, elapsed %v, err %v", got, sent.Load(), active.Load(), time.Since(start), err)
				}
			})
		})
	}
}

// A real UDP read must be interrupted when a reply arrives on the second
// socket. The alternate endpoints are ready from the start.
func TestStartupPreferredHY2Loopback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := utils.WriteLeg(utils.LegAdaptive); err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	defer func() { udp.Close(); <-done }()
	go func() {
		defer close(done)
		var buf [2048]byte
		if _, _, err := udp.ReadFrom(buf[:]); err != nil {
			return
		}
		if _, peer, err := udp.ReadFrom(buf[:]); err == nil {
			_, _ = udp.WriteTo([]byte("second reply"), peer)
		}
	}()
	srv := testDualNode()
	srv.Port = uint16(udp.LocalAddr().(*net.UDPAddr).Port)
	paths, err := selectStartupPaths(t.Context(), srv, func(ctx context.Context, leg, addr string, limit time.Duration) (time.Duration, utils.ProbeVerdict, error) {
		if leg == "hy2" && addr == udp.LocalAddr().String() {
			return srv.probeEndpoint(ctx, leg, addr, limit)
		}
		return time.Millisecond, utils.ProbeAlive, nil
	})
	if err != nil || paths.hy2.addr != udp.LocalAddr().String() {
		t.Fatalf("preferred endpoint lost after one dropped reply: %s, err %v", paths.hy2.addr, err)
	}
}

func TestStartupPreferredHY2Canceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		var finished atomic.Int32
		ok := preferredHY2Reachable(ctx, 800*time.Millisecond, func(ctx context.Context, _ time.Duration) bool {
			<-ctx.Done()
			finished.Add(1)
			return true // a late result must be discarded
		})
		if ok || finished.Load() != 2 {
			t.Fatalf("canceled selection returned %t with %d attempts finished", ok, finished.Load())
		}
	})
}

// An unavailable HY2 path must not multiply the number of attempts on
// single-stack nodes, on the secondary address, or in later rounds.
func TestStartupPreferredHY2RetryScope(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := utils.WriteLeg(utils.LegAdaptive); err != nil {
		t.Fatal(err)
	}
	for _, dual := range []bool{false, true} {
		srv := testDualNode()
		want4, want6 := int32(len(probeRoundTimeouts)), int32(0)
		if dual {
			want6 = want4
			want4++
		} else {
			srv.IPv6 = ""
		}
		synctest.Test(t, func(t *testing.T) {
			var v4, v6 atomic.Int32
			paths, err := selectStartupPaths(t.Context(), srv, func(ctx context.Context, leg, addr string, limit time.Duration) (time.Duration, utils.ProbeVerdict, error) {
				if leg == "reality" {
					return time.Millisecond, utils.ProbeAlive, nil
				}
				if host, _, _ := net.SplitHostPort(addr); host == srv.IP {
					v4.Add(1)
				} else {
					v6.Add(1)
				}
				select {
				case <-time.After(limit):
				case <-ctx.Done():
				}
				return 0, utils.ProbeSilent, nil
			})
			if err != nil || paths.reality.addr == "" || v4.Load() != want4 || v6.Load() != want6 {
				t.Fatalf("dual=%v, attempts=(%d,%d), TCP=%s, err=%v", dual, v4.Load(), v6.Load(), paths.reality.addr, err)
			}
		})
	}
}
