package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Owned by the bandwidth scheduler. Keep the standby budget across link
// recoveries, which otherwise each request an immediate TCP capacity test.
type backgroundBudget struct {
	transport     adaptiveClock
	tcpAt, rungAt time.Time
	tryUp         bool
	noRungProbe   bool // engine started without the private HY2 selector
}

func (b backgroundBudget) tcpDue(now time.Time, standby bool) bool {
	return !standby || now.Sub(b.tcpAt) >= time.Hour
}

func (s *Supervisor) bulkReady() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.bulkReadyLocked()
}

func (s *Supervisor) bulkReadyLocked() bool {
	st := s.state
	return adaptiveHealthy(st) && !time.Now().Before(s.bulkAfter) &&
		(st.LinkGateway == "" || len(st.LinkSamples) == utils.LinkWindow &&
			st.LinkLoss() <= utils.LinkOKLoss && st.LinkMedianMs() < utils.LinkOKMedianMs &&
			time.Since(st.LinkLastAt) < 3*linkProbeEvery)
}

// Two consecutive quiet seconds in sing-box's aggregate traffic stream.
// Do not inspect destination names. Missing telemetry postpones only bulk
// work; health probes, failsafe handoffs and rate refreshes run independently.
func (s *Supervisor) backgroundIdle(parent context.Context) bool {
	if !s.bulkReady() {
		return false
	}
	return s.trafficWindow(parent, nil) == idleLink && s.bulkReady()
}

func (s *Supervisor) trafficWindow(parent context.Context, between func()) loadKind {
	ctx, cancel := context.WithTimeout(parent, 3500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.clash.base+"/traffic", nil)
	if err != nil {
		return unknownLoad
	}
	resp, err := s.clash.http.Do(req)
	if err != nil {
		return unknownLoad
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return unknownLoad
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 1024))
	first := unknownLoad
	for i := range 2 {
		var rate struct{ Up, Down *uint64 }
		if dec.Decode(&rate) != nil || rate.Up == nil || rate.Down == nil || ctx.Err() != nil {
			return unknownLoad
		}
		kind := classifyTraffic(*rate.Up, *rate.Down)
		if i == 0 {
			first = kind
			if first == unknownLoad || (between == nil && first != idleLink) {
				return unknownLoad
			}
			if between != nil {
				between()
			}
		} else if first != kind {
			return unknownLoad
		}
	}
	return first
}
