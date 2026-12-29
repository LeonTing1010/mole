package core

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Goodput includes request time. Delivery starts at the first response byte,
// and is used only to bound a second trial, never to claim a speedup.
type LaunchSample struct {
	Idle, Loaded, Web time.Duration
	Delivery, Goodput float64
	WebWins           bool
	retryLimit        int // small probes can only narrow the next trial
}

func (s BandwidthSchedule) atMost(bound int) int {
	best := 0
	for _, r := range s.Rungs() {
		if r <= bound {
			best = r
		}
	}
	return best
}

func (s BandwidthSchedule) SafeStart(limit int) int {
	return s.atMost(min(limit, DefaultDownMbps))
}

func (m LaunchSample) responsive(wait time.Duration) bool {
	return m.Idle > 0 && wait > 0 && wait <= time.Duration(utils.DialSlowMs)*time.Millisecond && wait <= m.Idle+max(50*time.Millisecond, m.Idle/2)
}

// CalibrateLaunch tries one fixed envelope, then at most one correction.
// A split needs simultaneous wins under the original AND reserved budgets.
// A path that cannot deliver its declaration gets a lower trial with headroom.
func CalibrateLaunch(s BandwidthSchedule, limit int, interactive bool, trial func(int, bool) LaunchSample) (int, bool, bool) {
	safe := s.SafeStart(limit)
	x := trial(limit, false)
	if x.Idle <= 0 || (x.Delivery <= 0 && x.retryLimit <= 0) {
		return safe, false, false
	}
	adequate := x.Delivery >= .85*float64(limit)
	if adequate && x.responsive(x.Loaded) {
		return limit, false, true
	}
	lower := s.atMost(min(limit-1, int(.9*x.Delivery)))
	if x.Delivery <= 0 {
		lower = s.atMost(min(limit-1, safe, x.retryLimit))
	}
	if interactive && limit >= 4*WebDown && adequate && x.WebWins && x.responsive(x.Web) {
		y := trial(limit, true)
		if y.WebWins && y.responsive(y.Web) && y.Delivery >= .85*float64(limit-WebDown) {
			return limit, true, true
		}
		return max(lower, 1), false, false
	}
	if lower > 0 {
		y := trial(lower, false)
		if y.responsive(y.Loaded) && y.Delivery >= .85*float64(lower) {
			return lower, false, true
		}
		safe = min(safe, lower)
	}
	return safe, false, false
}

// An oversized Brutal burst can hide even a usable 10 Mbps link behind
// losses and ordered stream stalls. Replace the initial handshake request
// with a small delivery check charged against the same byte budget. A slow
// result needs confirmation on a warm connection before skipping the burst.
const launchPilotBytes = 64 << 10

func launchPilot(ctx context.Context, c *http.Client, url string) float64 {
	var first time.Time
	trace := &httptrace.ClientTrace{GotFirstResponseByte: func() { first = time.Now() }}
	_, err := bulkConcurrent(httptrace.WithClientTrace(ctx, trace), c, url, 1, launchPilotBytes)
	elapsed := time.Since(first)
	if err != nil || ctx.Err() != nil || first.IsZero() || elapsed <= 0 {
		return 0
	}
	return float64(launchPilotBytes*8) / 1e6 / elapsed.Seconds()
}

// MeasureLaunch uses fixed, authenticated node forwarders only. Keep the
// total at 8 MiB or half a second of the declaration, whichever is smaller.
// All timed requests use fresh local TCP connections on warm QUIC sessions.
func MeasureLaunch(ctx context.Context, url, web string, rate int) LaunchSample {
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 4 * time.Second}
	defer c.CloseIdleConnections()
	var m LaunchSample
	if rate <= 0 {
		return m
	}
	size := min(min(rate, 135)*62500/4, 2<<20)
	if rate >= DefaultDownMbps {
		// Below ~32 Mbps an 8 MiB load would occupy more than two
		// seconds. At lower declarations scale the threshold down too.
		floor := min(32.0, .75*float64(rate))
		estimate := launchPilot(ctx, c, url)
		size -= launchPilotBytes / 4
		if estimate <= 0 {
			return m
		}
		if estimate < floor {
			warm := launchPilot(ctx, c, url)
			size -= launchPilotBytes / 4
			if warm <= 0 {
				return m
			}
			estimate = max(estimate, warm)
			if estimate < floor {
				m.Idle = loadedKeeperLatency(ctx, c, url)
				m.retryLimit = max(1, int(.9*estimate))
				return m
			}
		}
	} else if loadedKeeperLatency(ctx, c, url) == 0 {
		return m
	}
	if web != "" && loadedKeeperLatency(ctx, c, web) == 0 {
		web = ""
	}
	m.Idle = loadedKeeperLatency(ctx, c, url)
	if m.Idle <= 0 || ctx.Err() != nil {
		return m
	}
	first := make(chan struct{})
	var start time.Time
	var once sync.Once
	bulk := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: func() { once.Do(func() { start = time.Now(); close(first) }) }})
	probe, cancel := context.WithCancel(ctx)
	defer cancel()
	var main, other [3]time.Duration
	var wg sync.WaitGroup
	// All three probes must get a chance to finish during a fast transfer.
	step := min(m.Idle/3, time.Duration(size)*time.Second*32/(time.Duration(rate)*1e6*6))
	for i := range main {
		for j, target := range []string{url, web} {
			if target == "" {
				continue
			}
			wg.Go(func() {
				select {
				case <-probe.Done():
					return
				case <-first:
				}
				if i > 0 {
					select {
					case <-probe.Done():
						return
					case <-time.After(time.Duration(i) * step):
					}
				}
				sample := loadedKeeperLatency(probe, c, target)
				if j == 0 {
					main[i] = sample
				} else {
					other[i] = sample
				}
			})
		}
	}
	speed, err := bulkConcurrent(bulk, c, url, 4, size)
	end := time.Now()
	cancel()
	wg.Wait()
	if err != nil || ctx.Err() != nil || start.IsZero() || !end.After(start) {
		return m
	}
	m.Goodput = speed
	m.Delivery = float64(32*size) / 1e6 / end.Sub(start).Seconds()
	m.Loaded = loadedMedian(main[0], main[1], main[2])
	m.Web = loadedMedian(other[0], other[1], other[2])
	wins := 0
	for i, d := range main {
		if betterWeb(int(d.Milliseconds()), int(other[i].Milliseconds()), false) {
			wins++
		}
	}
	m.WebWins = wins >= 2
	return m
}

// WarmLaunchRTT excludes initial key establishment. A timeout or a partial
// response invalidates the saved measurement.
func WarmLaunchRTT(ctx context.Context, url string) time.Duration {
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
	defer c.CloseIdleConnections()
	if loadedKeeperLatency(ctx, c, url) == 0 {
		return 0
	}
	return loadedKeeperLatency(ctx, c, url)
}
