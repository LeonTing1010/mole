package core

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"
)

type governorSample struct {
	mbps   float64
	loaded time.Duration // zero when the short request did not complete during bulk
}

// Cap the eight-stream probe at 32 MiB, or about eight seconds of data at
// the declared rate on slow links.
func governorStreamBytes(rate int) int {
	return min(4<<20, max(1, rate)*125000)
}

// Time a one-byte keeper response on the same leg after bulk starts receiving.
// A late or failed response cannot qualify an upward trial.
func measureGovernor(ctx context.Context, client *http.Client, url string, bytesPerStream int) (governorSample, error) {
	probeCtx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	started := make(chan struct{})
	var once sync.Once
	bulkCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: func() { once.Do(func() { close(started) }) }})
	latency := make(chan time.Duration, 1)
	go func() {
		select {
		case <-probeCtx.Done():
			latency <- 0
			return
		case <-started:
		}
		latency <- loadedKeeperLatency(probeCtx, client, url)
	}()
	speed, err := bulkConcurrent(bulkCtx, client, url, 8, bytesPerStream)
	stopProbe()
	return governorSample{speed, <-latency}, err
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
	// recoveryMaxSteps bounds one sample cycle. The rate was declared from a
	// measurement of an earlier link, and a radio that has since renegotiated
	// 324 Mbps where it once carried 68 is several rungs short: one step per
	// cycle left the tunnel throttled for as many cycles as it took, and cycles
	// are minutes apart. Each step still has to pay for itself, so this is a
	// bound on a climb that keeps working, not a burst.
	recoveryMaxSteps = 6
)

// sampleCycle reports whether the baseline was complete. It re-declares
// the rate so an external change cannot look like saturation.
// A failed upward trial restores that baseline in the same tick.
func (g *RateGovernor) sampleCycle(measure func() (governorSample, error), setRate func(int) bool) bool {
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
	if base.loaded <= 0 || base.mbps <= 0 {
		return false
	}
	if changed {
		return true
	}
	for step := 0; step < recoveryMaxSteps; step++ {
		// A baseline that is not filling the declaration says nothing about
		// whether a higher one would, and a baseline without a loaded sample
		// cannot bound the trial.
		current := g.Rate()
		if base.mbps < float64(current)*govLowRatio {
			return true
		}
		candidate := g.clamp(int(float64(current)*recoveryStep) + 1)
		if candidate <= current {
			return true
		}
		if !setRate(candidate) {
			log.Printf("rate governor: trial ↓%d Mbps unconfirmed", candidate)
			log.Printf("rate governor: restore ↓%d Mbps, confirmed=%t", current, setRate(current))
			return true
		}
		trial, err := measure()
		// Require meaningful throughput gain; allow modest RTT jitter at low
		// latency and at most 25% extra delay on longer paths.
		limit := base.loaded + max(25*time.Millisecond, base.loaded/4)
		keep := err == nil && trial.mbps >= base.mbps*recoveryMinGain && trial.loaded > 0 && trial.loaded <= limit
		log.Printf("rate governor: trial ↓%d Mbps delivered %.1f Mbps, loaded %v (limit %v), baseline %.1f Mbps, keep=%t, error=%v", candidate, trial.mbps, trial.loaded, limit, base.mbps, keep, err)
		if !keep {
			// Even a lost acknowledgement can mean the candidate was applied
			// remotely, so restore the last rate that was actually measured.
			log.Printf("rate governor: restore ↓%d Mbps, confirmed=%t", current, setRate(current))
			return true
		}
		g.move(candidate, "recovery trial")
		base = trial
	}
	return true
}
