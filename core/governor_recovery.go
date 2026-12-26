package core

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync"
	"time"
)

type governorSample struct {
	mbps   float64
	loaded time.Duration // zero without two valid responses during bulk
}

// Cap the four-stream probe at 16 MiB, or about four seconds of data at
// the declared rate on slow links.
func governorStreamBytes(rate int) int {
	return min(4<<20, max(1, rate)*125000)
}

// Missing responses rank after every valid measurement. With just two
// completions, use the slower one. A lone fast response cannot justify a climb.
func loadedMedian(a, b, c time.Duration) time.Duration {
	samples := []time.Duration{a, b, c}
	slices.Sort(samples)
	if samples[1] == 0 {
		return 0
	}
	if samples[0] == 0 {
		return samples[2]
	}
	return samples[1]
}

// Stagger short requests within the same download. A stuck stream must
// not prevent the other two from starting before the bulk finishes.
func measureGovernor(ctx context.Context, client *http.Client, url string, bytesPerStream int) (governorSample, error) {
	probeCtx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	started := make(chan struct{})
	var once sync.Once
	bulkCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: func() { once.Do(func() { close(started) }) }})
	latency := make(chan time.Duration, 3)
	for i := range 3 {
		go func() {
			select {
			case <-probeCtx.Done():
				latency <- 0
				return
			case <-started:
			}
			if i > 0 {
				select {
				case <-probeCtx.Done():
					latency <- 0
					return
				case <-time.After(time.Duration(i) * 100 * time.Millisecond):
				}
			}
			latency <- loadedKeeperLatency(probeCtx, client, url)
		}()
	}
	// Leave room in the smux pool for three probes and user traffic.
	speed, err := bulkConcurrent(bulkCtx, client, url, 4, bytesPerStream)
	stopProbe()
	return governorSample{speed, loadedMedian(<-latency, <-latency, <-latency)}, err
}

func loadedKeeperLatency(ctx context.Context, client *http.Client, url string) time.Duration {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/bulk?bytes=1", nil)
	if err != nil {
		return 0
	}
	start := time.Now()
	resp, err := fixedMeasurementClient(client).Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 2))
	if err != nil || n != 1 || ctx.Err() != nil {
		return 0
	}
	return time.Since(start)
}

const (
	recoveryStep    = 1.35
	recoveryMinGain = 1.10
)

// sampleCycle reports whether the comparison was complete. It re-declares
// the rate so an external change cannot look like saturation.
// A failed upward trial restores that baseline in the same tick.
func (g *RateGovernor) sampleCycle(phy int, measure func() (governorSample, error), setRate func(int) bool) bool {
	before := g.Rate()
	if !setRate(before) {
		log.Printf("rate governor: hold ↓%d Mbps; baseline rate unconfirmed", before)
		return false
	}
	base, err := measure()
	if err != nil {
		log.Printf("rate governor: hold ↓%d Mbps; baseline probe failed: %v", before, err)
		return false
	}
	next, changed, why := g.Observe(base.mbps)
	log.Printf("rate governor: sample ↓%d Mbps delivered %.1f Mbps, loaded %v, next ↓%d (%s)", before, base.mbps, base.loaded, next, why)
	// A collapse warrants immediate relief, but the reduced rate itself
	// has not been measured. Give it the same single delayed check as an
	// incomplete trial instead of caching it for the lifetime of this link.
	if changed || base.loaded <= 0 || base.mbps <= 0 {
		return false
	}
	if base.mbps < float64(before)*govLowRatio {
		return true
	}
	// Probe once. Wi-Fi transmit speed bounds a tentative jump, never
	// establishes download capacity. Keep the old step without radio data.
	candidate := int(float64(before)*recoveryStep) + 1
	if phy > 0 {
		candidate = min(phy/2, 4*before)
	}
	candidate = g.clamp(candidate)
	if candidate <= before {
		return true
	}
	restore := func() bool {
		ok := setRate(before)
		log.Printf("rate governor: restore ↓%d Mbps, confirmed=%t", before, ok)
		return ok
	}
	if !setRate(candidate) {
		restore()
		return false
	}
	trial, err := measure()
	limit := base.loaded + max(25*time.Millisecond, base.loaded/4)
	keep := err == nil && trial.mbps >= base.mbps*recoveryMinGain && trial.loaded > 0 && trial.loaded <= limit
	log.Printf("rate governor: trial ↓%d Mbps delivered %.1f Mbps, loaded %v (limit %v), baseline %.1f Mbps, keep=%t, error=%v", candidate, trial.mbps, trial.loaded, limit, base.mbps, keep, err)
	if !keep {
		return restore() && err == nil && trial.loaded > 0
	}
	// Keep only as much headroom as a healthy baseline would allow.
	target := min(candidate, int(trial.mbps/govLowRatio))
	if target <= before {
		return restore()
	}
	if target != candidate && !setRate(target) {
		restore()
		return false
	}
	g.move(target, "one measured trial")
	return true
}
