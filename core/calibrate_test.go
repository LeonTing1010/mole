package core

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Why: a ceiling authorises a rate, but cannot establish a queue's capacity.
// Only repeated responses DURING the transfer can qualify a high rate.
func TestLaunchCalibration(t *testing.T) {
	sched := BandwidthSchedule{OffDown: 150, PeakDown: 600}
	fast := LaunchSample{Idle: 100 * time.Millisecond, Loaded: 115 * time.Millisecond, Delivery: 190}
	crowded := LaunchSample{Idle: 100 * time.Millisecond, Loaded: 550 * time.Millisecond, Delivery: 62}
	quiet := LaunchSample{Idle: 100 * time.Millisecond, Loaded: 119 * time.Millisecond, Delivery: 49}
	web := LaunchSample{Idle: 100 * time.Millisecond, Loaded: 191 * time.Millisecond, Delivery: 189, Web: 110 * time.Millisecond, WebWins: true}
	for _, tt := range []struct {
		name          string
		first, second LaunchSample
		want          int
		split, proven bool
		calls         int
	}{
		{"sustainable", fast, LaunchSample{}, 200, false, true, 1},
		{"queue", crowded, quiet, 50, false, true, 2},
		{"overshoot with fast ack", LaunchSample{Idle: fast.Idle, Loaded: fast.Loaded, Delivery: 60}, quiet, 50, false, true, 2},
		{"missing second probe", LaunchSample{Idle: fast.Idle, Delivery: 62}, quiet, 50, false, true, 2},
		{"no delivery", LaunchSample{}, LaunchSample{}, 20, false, false, 1},
		{"still congested", crowded, crowded, 20, false, false, 2},
		{"qualified web", web, LaunchSample{Idle: fast.Idle, Loaded: 165 * time.Millisecond, Delivery: 170, WebWins: true, Web: 108 * time.Millisecond}, 200, true, true, 2},
		{"cannot repeat web win", web, LaunchSample{Idle: fast.Idle, Loaded: 132 * time.Millisecond, Delivery: 175, Web: 140 * time.Millisecond}, 150, false, false, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			down, split, ok := CalibrateLaunch(sched, 200, true, func(rate int, split bool) LaunchSample {
				calls++
				if calls == 1 {
					if rate != 200 || split {
						t.Fatal(rate, split)
					}
					return tt.first
				}
				if calls > 2 || rate > 200 {
					t.Fatal("budget exceeded")
				}
				if tt.want == 50 && rate != 50 {
					t.Fatalf("unbounded retry at %d", rate)
				}
				return tt.second
			})
			if down != tt.want || split != tt.split || ok != tt.proven || calls != tt.calls {
				t.Fatalf("got %d split=%v proved=%v attempts=%d", down, split, ok, calls)
			}
		})
	}
}

// Why: warm handshakes and propagation are not bottleneck service time. Do
// not lose the second latency probe on a fast path, or trust a short file.
func TestLaunchSampleOnWarmPath(t *testing.T) {
	for _, broken := range []bool{false, true} {
		var received atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := 0
			fmt.Sscan(r.URL.Query().Get("bytes"), &n)
			if n == 1 {
				time.Sleep(10 * time.Millisecond)
				fmt.Fprint(w, "a")
				return
			}
			received.Add(int64(n))
			if n == 64<<10 {
				w.Write(make([]byte, n))
				return
			}
			time.Sleep(100 * time.Millisecond)
			w.Write([]byte{0})
			w.(http.Flusher).Flush()
			time.Sleep(80 * time.Millisecond)
			if !broken {
				w.Write(make([]byte, n-1))
			}
		}))
		sample := MeasureLaunch(context.Background(), srv.URL, "", 200)
		srv.Close()
		if received.Load() != 8<<20 {
			t.Fatalf("unexpected budget: %d", received.Load())
		}
		if broken && sample.Delivery != 0 {
			t.Fatal("short transfer was accepted")
		}
		if !broken && (sample.Loaded == 0 || sample.Delivery <= sample.Goodput || sample.Goodput <= 0) {
			t.Fatal(sample)
		}
	}
}

// Why: a large ceiling can take far longer to disprove than the entire
// startup budget. A shared bottleneck stays slow across all four streams.
// Only a full trial at the lower declaration can earn reuse.
func TestLaunchSlowTransferRetriesWithinBudget(t *testing.T) {
	var samples, parallel atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("bytes") == "1" {
			fmt.Fprint(w, "a")
			return
		}
		size, delay := 64<<10, 55*time.Millisecond
		switch r.URL.Query().Get("bytes") {
		case "65536":
			samples.Add(1)
		case "32768":
			parallel.Add(1)
			size, delay = size/2, 2*delay
		default:
			t.Error("large request on an unqualified bottleneck")
			http.Error(w, "large", 413)
			return
		}
		w.Write([]byte{0})
		w.(http.Flusher).Flush()
		time.Sleep(delay)
		w.Write(make([]byte, size-1))
	}))
	defer srv.Close()
	s := BandwidthSchedule{OffDown: 150, PeakDown: 600}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	m := MeasureLaunch(ctx, srv.URL, "", 200)
	if samples.Load() != 2 || parallel.Load() != 4 || m.Delivery != 0 || m.Goodput != 0 || m.Loaded != 0 {
		t.Fatal("wrong pilot count or small sample counted as a success", samples.Load(), m)
	}
	for _, complete := range []bool{false, true} {
		n := 0
		chosen, split, ok := CalibrateLaunch(s, 200, false, func(d int, _ bool) LaunchSample {
			n++
			if n == 1 {
				return m
			}
			if d > 8 || d < 5 {
				t.Fatalf("unexpected second rate %d", d)
			}
			if complete {
				return LaunchSample{Idle: time.Millisecond * 100, Loaded: time.Millisecond * 110, Delivery: float64(d), Goodput: float64(d) * .8}
			}
			return LaunchSample{}
		})
		if n != 2 || chosen > 8 || split || complete != ok {
			t.Fatalf("trials=%d down=%d split=%t proof=%t complete=%t", n, chosen, split, ok, complete)
		}
	}
}

// Why: a first burst may stall on a cold connection. A normal second
// delivery must let the full trial run inside the same 8 MiB cap. A short
// response never licenses either a downgrade or a reusable record.
func TestLaunchPilotConfirmation(t *testing.T) {
	for _, broken := range []bool{false, true} {
		var payload atomic.Int64
		var pilots atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := 0
			fmt.Sscan(r.URL.Query().Get("bytes"), &n)
			if n == 1 {
				fmt.Fprint(w, "a")
				return
			}
			payload.Add(int64(n))
			if n == 64<<10 {
				if pilots.Add(1) == 1 {
					w.Write([]byte{0})
					w.(http.Flusher).Flush()
					time.Sleep(50 * time.Millisecond)
					n--
				} else if broken {
					n--
				}
			} else {
				time.Sleep(30 * time.Millisecond)
			}
			w.Write(make([]byte, n))
		}))
		m := MeasureLaunch(context.Background(), srv.URL, "", 200)
		srv.Close()
		if pilots.Load() != 2 || m.retryLimit != 0 {
			t.Fatal("spurious downgrade", pilots.Load(), m)
		}
		if broken && (m.Delivery != 0 || payload.Load() != 128<<10) {
			t.Fatal("accepted a short pilot", m, payload.Load())
		}
		if !broken && (m.Delivery <= 0 || payload.Load() != 8<<20) {
			t.Fatal("wrong total payload", m, payload.Load())
		}
	}
}

// Why: a 55.25 Mbps delivery used to round down to 30 even though 50
// remains below 91% of it. A small integral rounding error must not cost
// a whole extra rung. We still have to qualify the closer candidate.
func TestLaunchDiscreteHeadroom(t *testing.T) {
	s := BandwidthSchedule{OffDown: 150, PeakDown: 600}
	for _, v := range []struct {
		rate float64
		want int
	}{{55.25, 50}, {55.85, 50}, {58.45, 50}, {51, 30}, {40, 30}, {1.1, 1}} {
		calls := 0
		from, _, ok := CalibrateLaunch(s, 200, false, func(d int, _ bool) LaunchSample {
			calls++
			if calls == 1 {
				return LaunchSample{Delivery: v.rate, Idle: 108 * time.Millisecond, Loaded: 357 * time.Millisecond}
			}
			if d != v.want {
				t.Errorf("after %.2f tried %d, want %d", v.rate, d, v.want)
			}
			return LaunchSample{Delivery: float64(d), Idle: 108 * time.Millisecond, Loaded: 109 * time.Millisecond}
		})
		if !ok || from != v.want || calls != 2 {
			t.Errorf("delivery=%.2f down=%d proof=%t calls=%d", v.rate, from, ok, calls)
		}
	}
}

// Why: one extra RTT near the end of a short full-rate transfer can make
// a healthy link look a rung slower. Confirm it once under the same load.
// A real queue or repeated miss never licenses the original high rate.
func TestLaunchHealthyTailRetry(t *testing.T) {
	s := BandwidthSchedule{OffDown: 150, PeakDown: 600}
	for _, tc := range []struct {
		name                string
		idle, loaded        int
		confirm             float64
		wantTrial, wantDown int
		proof               bool
	}{
		{"one RTT", 109, 109, 198, 200, 200, true},
		{"repeated low", 109, 109, 152, 200, 100, false},
		{"queue", 109, 220, 99, 100, 100, true},
		{"more than one RTT", 65, 67, 99, 100, 100, true},
		{"missing latency", 109, 0, 99, 100, 100, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			down, split, ok := CalibrateLaunch(s, 200, false, func(d int, _ bool) LaunchSample {
				calls++
				if calls == 1 {
					return LaunchSample{Delivery: 152.61, Goodput: 121.94, Idle: time.Duration(tc.idle) * time.Millisecond, Loaded: time.Duration(tc.loaded) * time.Millisecond}
				}
				if d != tc.wantTrial {
					t.Errorf("tried %d, want %d", d, tc.wantTrial)
				}
				return LaunchSample{Delivery: tc.confirm, Idle: 108 * time.Millisecond, Loaded: 109 * time.Millisecond}
			})
			if calls != 2 || down != tc.wantDown || split || ok != tc.proof {
				t.Fatalf("calls=%d down=%d split=%t proof=%t", calls, down, split, ok)
			}
		})
	}
}

// Why: with 106 ms RTT and a 600 Mbps ceiling the 8 MiB budget spans
// barely one RTT. Staggering the second short request by a fixed fraction
// of the transfer would make a valid loaded measurement impossible.
func TestLaunchProbeSpacingFitsBudget(t *testing.T) {
	const bytesPerStream = (8<<20 - 64<<10) / 4
	for _, tc := range []struct {
		rate int
		idle time.Duration
	}{{600, 106 * time.Millisecond}, {200, 250 * time.Millisecond}, {200, 106 * time.Millisecond}} {
		d := launchProbeStep(tc.idle, bytesPerStream, tc.rate)
		window := time.Duration(32*bytesPerStream) * time.Second / (time.Duration(tc.rate) * 1e6)
		if d < 0 || tc.idle+2*d > window || window > 2*tc.idle && d < tc.idle/4 {
			t.Errorf("rate=%d idle=%v spacing=%v window=%v", tc.rate, tc.idle, d, window)
		}
	}
	if (LaunchSample{Idle: 2 * time.Second}).responsive(900 * time.Millisecond) {
		t.Fatal("unhealthy idle accepted")
	}
}

// Why: two delayed 64 KiB responses at 200 Mbps used to be enough to
// try only 1 Mbps, which a fast link could then trivially certify. Confirm
// with a different workload and require every parallel response to finish.
func TestLaunchShortStallsDoNotCertifyOne(t *testing.T) {
	for _, broken := range []bool{false, true} {
		var payload atomic.Int64
		var pilots, parallel, bulk atomic.Int32
		barrier := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var n int
			fmt.Sscan(r.URL.Query().Get("bytes"), &n)
			if n == 1 {
				time.Sleep(8 * time.Millisecond)
				fmt.Fprint(w, "a")
				return
			}
			payload.Add(int64(n))
			w.Write([]byte{0})
			w.(http.Flusher).Flush()
			switch n {
			case 64 << 10:
				pilots.Add(1)
				time.Sleep(270 * time.Millisecond)
			case 32 << 10:
				id := parallel.Add(1)
				if id == 4 {
					close(barrier)
				}
				select {
				case <-barrier:
				case <-r.Context().Done():
					return
				}
				if broken && id == 1 {
					n--
				}
			default:
				bulk.Add(1)
				time.Sleep(75 * time.Millisecond)
			}
			w.Write(make([]byte, n-1))
		}))
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		trial := MeasureLaunch(ctx, srv.URL, "", 200)
		cancel()
		srv.Close()
		if pilots.Load() != 2 || parallel.Load() != 4 || trial.retryLimit != 0 {
			t.Fatalf("low pilots went unchallenged: pilots=%d parallel=%d sample=%+v", pilots.Load(), parallel.Load(), trial)
		}
		if broken {
			if trial.Delivery != 0 || bulk.Load() != 0 || payload.Load() != 256<<10 {
				t.Fatalf("partial transfer used: %+v bytes=%d", trial, payload.Load())
			}
		} else if trial.Delivery < 170 || trial.Loaded <= 0 || trial.Goodput <= 0 || bulk.Load() != 4 || payload.Load() != 8<<20 {
			t.Fatalf("full trial missing: %+v bytes=%d", trial, payload.Load())
		}
	}
}
