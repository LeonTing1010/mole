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
// startup budget. Two small, slow deliveries can size a smaller second
// trial before a flood masks capacity. Only a full trial can earn reuse.
func TestLaunchSlowTransferRetriesWithinBudget(t *testing.T) {
	var samples atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("bytes") == "1" {
			fmt.Fprint(w, "a")
			return
		}
		if r.URL.Query().Get("bytes") != "65536" {
			t.Error("large request on an unqualified bottleneck")
			http.Error(w, "large", 413)
			return
		}
		samples.Add(1)
		w.Write([]byte{0})
		w.(http.Flusher).Flush()
		time.Sleep(55 * time.Millisecond)
		w.Write(make([]byte, (64<<10)-1))
	}))
	defer srv.Close()
	s := BandwidthSchedule{OffDown: 150, PeakDown: 600}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	m := MeasureLaunch(ctx, srv.URL, "", 200)
	if samples.Load() != 2 || m.Delivery != 0 || m.Goodput != 0 || m.Loaded != 0 {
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
