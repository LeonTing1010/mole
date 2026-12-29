package core

import (
	"context"
	"math"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Goodput includes request time. Delivery starts at the first response
// byte and is used to qualify the rate, never to claim a speedup.
type LaunchSample struct {
	Idle, Loaded, Web time.Duration
	Delivery, Goodput float64
	Pilot, Parallel   float64 // preflight only, never saved as throughput evidence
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

// Prefer the closest rung to 90% of the observed rate, leaving at least
// 5% headroom. Forcing a floor at exactly 90% can discard a whole rung
// because of measurement noise. The minimum available rung is 1 Mbps.
func (s BandwidthSchedule) retryRung(limit int, delivery float64) int {
	if delivery <= 0 || limit <= 1 {
		return 0
	}
	var best int
	target := .90 * delivery
	for _, d := range s.Rungs() {
		if d >= limit || float64(d) > .95*delivery && d > 1 {
			break
		}
		if best == 0 || math.Abs(float64(d)-target) < math.Abs(float64(best)-target) {
			best = d
		}
	}
	return best
}

// With no queue signal, allow one repeat when a single round trip could
// explain the shortfall. Use the entire payload budget to bound the extra
// time conservatively, even if a pilot used part of it.
func (m LaunchSample) closeToTarget(rate int) bool {
	r := float64(rate)
	if m.Delivery < .70*r || !m.responsive(m.Loaded) {
		return false
	}
	megabits := min(r/2, float64(8<<20)*8/1e6)
	return megabits*(1/m.Delivery-1/r) <= m.Idle.Seconds()
}

func (s BandwidthSchedule) SafeStart(limit int) int {
	return s.atMost(min(limit, DefaultDownMbps))
}

func (m LaunchSample) responsive(wait time.Duration) bool {
	maxWait := time.Duration(utils.DialSlowMs) * time.Millisecond
	return m.Idle > 0 && m.Idle <= maxWait && wait > 0 && wait <= maxWait && wait <= m.Idle+max(50*time.Millisecond, m.Idle/2)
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
	if !adequate && x.closeToTarget(limit) {
		y := trial(limit, false)
		if y.Delivery >= .85*float64(limit) && y.responsive(y.Loaded) {
			return limit, false, true
		}
		if y.Delivery > 0 {
			return max(1, s.retryRung(limit, min(x.Delivery, y.Delivery))), false, false
		}
		if y.retryLimit > 0 {
			safe = s.atMost(min(safe, y.retryLimit))
		}
		return safe, false, false
	}
	lower := s.retryRung(limit, x.Delivery)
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
		// Both transfers finished without building a queue. Size an
		// unproved fallback from the smaller end-to-end rate, including
		// request latency. Never cache this untested third declaration.
		delivered := min(x.Goodput, y.Goodput, x.Delivery, y.Delivery)
		if delivered > 0 && x.responsive(x.Loaded) && y.responsive(y.Loaded) {
			return max(1, s.retryRung(lower, delivered)), false, false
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

func launchPilot(ctx context.Context, c *http.Client, url string, streams, size int) float64 {
	var first time.Time
	var once sync.Once
	trace := &httptrace.ClientTrace{GotFirstResponseByte: func() { once.Do(func() { first = time.Now() }) }}
	_, err := bulkConcurrent(httptrace.WithClientTrace(ctx, trace), c, url, streams, size)
	if err != nil || ctx.Err() != nil || first.IsZero() {
		return 0
	}
	elapsed := time.Since(first)
	if elapsed <= 0 {
		return 0
	}
	return float64(streams*size*8) / 1e6 / elapsed.Seconds()
}

func launchProbeStep(idle time.Duration, size, rate int) time.Duration {
	window := time.Duration(size) * time.Second * 32 / (time.Duration(rate) * 1e6)
	// Keep an RTT plus a little scheduling slack for the final response.
	// If the transfer spans only one RTT, release all probes together.
	room := max(0, window-idle-idle/10)
	return min(idle/3, window/6, room/2)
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
		for range 2 {
			pilot := launchPilot(ctx, c, url, 1, launchPilotBytes)
			size -= launchPilotBytes / 4
			if pilot <= 0 {
				return m
			}
			m.Pilot = max(m.Pilot, pilot)
			if m.Pilot >= floor {
				break
			}
		}
		if m.Pilot < floor {
			// A stalled response can cost a whole RTT even on a fast path.
			// Before allowing a low declaration to validate itself, try the
			// actual four-stream shape. Charge the extra 128 KiB to this
			// trial. A short body or timeout cannot set a rate.
			const perStream = launchPilotBytes / 2
			m.Parallel = launchPilot(ctx, c, url, 4, perStream)
			size -= perStream
			if m.Parallel <= 0 {
				return m
			}
			if estimate := max(m.Pilot, m.Parallel); estimate < floor {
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
	step := launchProbeStep(m.Idle, size, rate)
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
