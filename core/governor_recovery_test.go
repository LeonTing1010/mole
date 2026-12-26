package core

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"

	"sync/atomic"
	"testing"
	"time"
)

// Quality/what-x-what. Why: at 73 Mbps a healthy link can stay below the
// 95% climb threshold even with substantial available bandwidth.
func TestGovernorRecoveryTrial(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		trial                    governorSample
		candidateFails, wantKeep bool
	}{
		{"faster", governorSample{80, 110 * time.Millisecond}, false, true},
		{"latency regression", governorSample{80, 200 * time.Millisecond}, false, false},
		{"no meaningful gain", governorSample{68, 100 * time.Millisecond}, false, false},
		{"missing loaded latency", governorSample{80, 0}, false, false},
		{"lost candidate acknowledgement", governorSample{}, true, false},
		{"incomplete trial", governorSample{}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewRateGovernor(73, 3, 600)
			declared := 73
			trials := 0
			set := func(n int) bool {
				declared = n
				if n != 73 {
					trials++
				}
				return !(tc.candidateFails && n != 73)
			}
			measure := func() (governorSample, error) {
				if declared == 73 {
					return governorSample{65, 100 * time.Millisecond}, nil
				}
				if tc.trial.mbps == 0 {
					return governorSample{}, fmt.Errorf("interrupted")
				}
				return tc.trial, nil
			}
			g.sampleCycle(0, measure, set)
			if (declared > 73) != tc.wantKeep || g.Rate() != declared || trials == 0 {
				t.Fatalf("declared=%d desired=%d trials=%d", declared, g.Rate(), trials)
			}
		})
	}
}

// Quality/what. Even the minimum rate needs a payload deliverable before timeout.
func TestGovernorPayloadFitsSlowRungs(t *testing.T) {
	if governorStreamBytes(73) != 4<<20 || 4*governorStreamBytes(3) > 3*125000*4 {
		t.Fatal("probe budget does not fit its rate")
	}
}

// Quality/what-x-what. The short request must complete while bulk is in flight.
func TestGovernorMeasuresLatencyUnderLoad(t *testing.T) {
	for _, failFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("firstFailure=%v", failFirst), func(t *testing.T) {
			// Why: one lost response should not invalidate the other two.
			release := make(chan struct{})
			var finished, downloads, probes atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n, _ := strconv.Atoi(r.URL.Query().Get("bytes"))
				w.Header().Set("Content-Length", strconv.Itoa(n))
				if n == 1 {
					if failFirst && probes.Add(1) == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					io.WriteString(w, "x")
					return
				}
				downloads.Add(1)
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				io.WriteString(w, "abcd")
			}))
			defer s.Close()
			tr := bulkSpeedTransport(func(r *http.Request) (*http.Response, error) {
				resp, err := http.DefaultTransport.RoundTrip(r)
				if r.URL.Query().Get("bytes") == "1" && err == nil {
					resp.Body = &releaseOnClose{resp.Body, func() {
						if finished.Add(1) == 3 {
							close(release)
						}
					}}
				}
				return resp, err
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			got, err := measureGovernor(ctx, &http.Client{Transport: tr}, s.URL, 4)
			// Why: leave connections free for short requests.
			if downloads.Load() != 4 {
				t.Fatalf("bulk streams=%d, want 4", downloads.Load())
			}
			if err != nil || got.mbps <= 0 || got.loaded <= 0 {
				t.Fatalf("sample=%+v error=%v", got, err)
			}
		})
	}
}

type releaseOnClose struct {
	io.ReadCloser
	release func()
}

func (r *releaseOnClose) Close() error {
	r.release()
	return r.ReadCloser.Close()
}

// Quality/what-x-what. A keeper change must not turn a capped download into
// evidence of saturation at the governor's old rate.
func TestGovernorConfirmsBaselineBeforeMeasuring(t *testing.T) {
	g := NewRateGovernor(106, 3, 600)
	nodeRate := 125
	g.sampleCycle(0, func() (governorSample, error) {
		if nodeRate != 106 {
			t.Errorf("measured at %d Mbps, want baseline 106 Mbps", nodeRate)
		}
		return governorSample{101, 0}, nil
	}, func(rate int) bool {
		nodeRate = rate
		return true
	})
	if g.Rate() != 106 {
		t.Fatalf("one saturated baseline selected untested rate %d", g.Rate())
	}
}

// Quality/what. An unconfirmed baseline cannot produce a rate decision.
func TestGovernorSkipsUnconfirmedBaseline(t *testing.T) {
	g := NewRateGovernor(106, 3, 600)
	g.sampleCycle(0, func() (governorSample, error) {
		t.Error("measured without confirmed pacing")
		return governorSample{101, 100 * time.Millisecond}, nil
	}, func(int) bool { return false })
	if g.Rate() != 106 {
		t.Fatalf("unconfirmed baseline moved rate to %d", g.Rate())
	}
}

// Quality/what. Saturation earns the same reversible trial as other healthy
// readings. A higher rate that makes loaded requests slower must be rolled back.
func TestGovernorSaturationUsesRecoveryTrial(t *testing.T) {
	g := NewRateGovernor(106, 3, 600)
	nodeRate := 106
	tried := false
	g.sampleCycle(0, func() (governorSample, error) {
		if nodeRate == 106 {
			return governorSample{101, 100 * time.Millisecond}, nil
		}
		tried = true
		return governorSample{129, 200 * time.Millisecond}, nil
	}, func(rate int) bool {
		nodeRate = rate
		return true
	})
	if !tried || g.Rate() != 106 || nodeRate != 106 {
		t.Fatalf("trial=%v, target=%d, node=%d", tried, g.Rate(), nodeRate)
	}
}

func TestLoadedKeeperLatencyRejectsRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("loaded keeper probe followed a redirect")
		io.WriteString(w, "x")
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer source.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if delay := loadedKeeperLatency(ctx, source.Client(), source.URL); delay != 0 {
		t.Fatalf("redirect qualified as loaded latency: %v", delay)
	}
}

// Quality/what
func TestLoadedMedianNeedsTwoTimelyResponses(t *testing.T) {
	// Why: one fast response alone cannot establish that a higher rate is safe.
	for _, tc := range []struct{ a, b, c, want time.Duration }{
		{1, 0, 0, 0}, {0, 0, 0, 0}, {0, 10, 30, 30}, {12, 500, 11, 12}, {400, 12, 500, 400},
	} {
		if got := loadedMedian(tc.a, tc.b, tc.c); got != tc.want {
			t.Errorf("%+v got %v", tc, got)
		}
	}
}

// Quality/what. A tuning event has a fixed cost even with ample headroom.
func TestOneComparisonPerLinkChange(t *testing.T) {
	// Why: repeated upward trials can saturate the connection for a minute.
	g := NewRateGovernor(35, 3, 600)
	declared, samples := 35, 0
	g.sampleCycle(0, func() (governorSample, error) {
		samples++
		return governorSample{float64(declared) * 0.9, 100 * time.Millisecond}, nil
	}, func(r int) bool { declared = r; return true })
	if samples != 2 || declared <= 35 || g.Rate() != declared {
		t.Fatalf("samples=%d declared=%d rate=%d", samples, declared, g.Rate())
	}
}

// Quality/what. Why: the candidate is a probe, not a safe declaration on its own.
func TestOneComparisonBoundsRateByDelivery(t *testing.T) {
	g := NewRateGovernor(35, 3, 600)
	rate := 35
	g.sampleCycle(400, func() (governorSample, error) {
		if rate == 35 {
			return governorSample{32, 100 * time.Millisecond}, nil
		}
		return governorSample{80, 110 * time.Millisecond}, nil
	}, func(n int) bool { rate = n; return true })
	if rate != 100 || g.Rate() != 100 {
		t.Fatal(rate, g.Rate())
	}
}

// Safety/what-x-what. Why: losing the final acknowledgement must not cache a speculative rate.
func TestAdjustedRateNeedsConfirmation(t *testing.T) {
	g := NewRateGovernor(35, 3, 600)
	rate := 35
	complete := g.sampleCycle(400, func() (governorSample, error) {
		if rate == 35 {
			return governorSample{32, 100 * time.Millisecond}, nil
		}
		return governorSample{80, 110 * time.Millisecond}, nil
	}, func(n int) bool { rate = n; return n != 100 })
	if complete || rate != 35 || g.Rate() != 35 {
		t.Fatal(complete, rate, g.Rate())
	}
}

// The transmit PHY can be much lower than measured receive throughput.
func TestGovernorAsymmetricRadioStillTestsOneSmallStep(t *testing.T) {
	for _, low := range []int{8, 34, 47} {
		g := NewRateGovernor(23, 3, 600)
		declared, samples := 0, 0
		complete := g.sampleCycle(low, func() (governorSample, error) {
			samples++
			return governorSample{float64(declared) * 0.91, 100 * time.Millisecond}, nil
		}, func(n int) bool { declared = n; return true })
		if !complete || samples != 2 || declared != 32 || g.Rate() != 32 {
			t.Fatalf("tx=%d: samples=%d rate=%d confirmed=%d", low, samples, g.Rate(), declared)
		}
	}
}
