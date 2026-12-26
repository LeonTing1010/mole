package cmd

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
)

// Even perfect delivery at 17 Mbps needs over 31 s for 64 MiB. The bulk
// client times out at 20 s. A failed sweep must restore the previous gain.
func TestGainSweepBoundsSlowSamplesAndRollsBack(t *testing.T) {
	var gain, largest atomic.Int64
	gain.Store(18)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gain":
			if g := r.URL.Query().Get("g"); g != "" {
				n, _ := strconv.Atoi(g)
				gain.Store(int64(n))
			}
			fmt.Fprintf(w, "rate=17\ngain=%d\napplied=1\npeers=1\n", gain.Load())
		case "/bulk":
			n, _ := strconv.Atoi(r.URL.Query().Get("bytes"))
			largest.Store(int64(n))
			w.WriteHeader(503)
		default:
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	t.Setenv("HOME", t.TempDir())
	_, err := tuneGain(t.Context(), s.URL, &Server{}, false)
	if err == nil || gain.Load() != 18 {
		t.Errorf("gain after failed sweep = %d, err = %v", gain.Load(), err)
	}
	if n := largest.Load(); n != 17*125000*6/gainSweepStreams {
		t.Errorf("per-stream request = %d bytes, want 6 seconds shared across 8 streams", n)
	}
}

func TestGainVerificationPersistsOnlyOnSuccess(t *testing.T) {
	for _, mode := range []string{"success", "rate-change", "failed-verify", "save-error"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			srv := Server{Name: "fixture", IP: "192.0.2.4", BrutalGain: 18}
			if mode != "save-error" {
				if err := appendServer(srv); err != nil {
					t.Fatal(err)
				}
			}
			var gain, attempts atomic.Int64
			gain.Store(18)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/gain":
					if g := r.URL.Query().Get("g"); g != "" {
						n, _ := strconv.Atoi(g)
						gain.Store(int64(n))
						if n == 15 {
							attempts.Add(1)
						}
					}
					rate := 1
					if mode == "rate-change" && attempts.Load() > 0 {
						rate = 2
					}
					fmt.Fprintf(w, "rate=%d\ngain=%d\napplied=1\npeers=1\n", rate, gain.Load())
				case "/bulk":
					if gain.Load() != 15 || (mode == "failed-verify" && attempts.Load() > 1) {
						w.WriteHeader(503)
						return
					}
					n, _ := strconv.Atoi(r.URL.Query().Get("bytes"))
					if n != gainStreamBytes(1) {
						t.Errorf("unequal payload %d", n)
						return
					}
					w.Write(make([]byte, n))
				default:
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			result, err := tuneGain(t.Context(), server.URL, &srv, false)
			want := 18
			if mode == "success" {
				want = 15
				if err != nil || result.verified <= 0 {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			} else if err == nil {
				t.Fatal("unconfirmed sweep succeeded")
			}
			if gain.Load() != int64(want) {
				t.Errorf("live gain=%d want %d", gain.Load(), want)
			}
			if mode != "save-error" {
				saved, err := ActiveServer()
				if err != nil || saved.BrutalGain != want {
					t.Fatalf("saved=%+v err=%v", saved, err)
				}
			}
		})
	}
}

func TestGainComparisonKeepsAlternatingSamplesEqual(t *testing.T) {
	var calls []int
	result, err := compareGains(func(g int) (float64, error) {
		calls = append(calls, g)
		return map[int]float64{10: 96, 15: 100, 20: 50, 25: 25, 30: 60}[g], nil
	})
	if err != nil || result.best != 10 || fmt.Sprint(calls) != "[10 15 20 25 30 15 10 15 10 15 10]" {
		t.Fatalf("result=%+v calls=%v err=%v", result, calls, err)
	}
	if gainStreamBytes(10000) != 8<<20 {
		t.Error("fast-link cap changed")
	}
}
