package core

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// adaptiveClock lives on the bandwidth scheduler goroutine. Link flaps
// share a budget. A steady path gets at most one comparison per hour.
type adaptiveClock struct {
	at   time.Time
	link uint64
	rung string
}

func (a adaptiveClock) due(now time.Time, link uint64, rung string) bool {
	age := now.Sub(a.at)
	return a.at.IsZero() || age >= time.Hour || age >= tuneRateMinGap && (link != a.link || rung != a.rung)
}

// Compare four independent streams in ABBA order. Stop before the second
// pair if the challenger cannot qualify. Never infer low latency from a
// missing probe or higher throughput from a failed baseline.
func fasterLeg(active, candidate int, sample func(int) (governorSample, error)) bool {
	return pairedWins(active, candidate, sample, beatsLeg)
}

func pairedWins(active, candidate int, sample func(int) (governorSample, error), beats func(governorSample, governorSample) bool) bool {
	var results [4]governorSample
	for i, port := range []int{active, candidate, candidate, active} {
		r, err := sample(port)
		if err != nil || r.loaded <= 0 || r.mbps <= 0 {
			return false
		}
		results[i] = r
		if i == 1 && !beats(results[1], results[0]) {
			return false
		}
	}
	return beats(results[2], results[3])
}

const transportSampleBytes = 512 << 10

// Compare equal payloads. Count one loaded request as a latency penalty,
// so a large download gain can justify a small delay, but a faster path
// with an unresponsive queue never qualifies.
func sampleCost(s governorSample) float64 {
	return float64(4*transportSampleBytes*8)/1e6/s.mbps + s.loaded.Seconds()
}

func beatsLeg(trial, base governorSample) bool {
	return trial.mbps > base.mbps*startupTuneGain && trial.loaded <= time.Duration(utils.DialSlowMs)*time.Millisecond && sampleCost(trial) < sampleCost(base)
}

// Distinguish an elected HY2 path from an emergency failover. The latter
// retains the existing dwell, recovery verification and probation rules.
func (s *Supervisor) electedHy2() bool {
	s.fallbackMu.Lock()
	defer s.fallbackMu.Unlock()
	return s.fallback.on && s.fallback.elected
}

func (s *Supervisor) adaptiveEnabled() bool {
	return s.hasReality && s.verifyLegEgress && utils.ReadLegMode() == utils.LegAdaptive && len(s.schedule.Rungs()) >= 2
}

func (s *Supervisor) adaptiveHealthy() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return adaptiveHealthy(s.state)
}

func adaptiveHealthy(st *utils.State) bool {
	return st.Health() == utils.HealthOK && !freshFlowsFailing(st) && st.KeepaliveFails == 0
}

func sampleTransport(ctx context.Context, port int) (governorSample, error) {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	return measureGovernor(ctx, client, fmt.Sprintf("http://127.0.0.1:%d", port), transportSampleBytes)
}

// An operator enabling comparisons from a pinned UDP path should not have
// to lose that path first. Revalidate it once on entry, including after an
// upgrade. Subsequent elections require the full paired comparison.
func (s *Supervisor) seedAdaptive(ctx context.Context, gen uint64) bool {
	if utils.InitialLeg() != utils.LegHy2 || !s.legDecisionCurrent(gen, false) || !s.adaptiveHealthy() {
		return false
	}
	target := s.ladderTarget()
	if err := s.clash.selectProxy(ctx, Hy2ProbeSelectorTag, target); err != nil {
		return false
	}
	delay, err := s.probeLegFor(gen, false, LegGatePort)
	if err != nil || delay > time.Duration(utils.DialSlowMs)*time.Millisecond {
		return false
	}
	s.legDecisionMu.Lock()
	defer s.legDecisionMu.Unlock()
	if ctx.Err() != nil || !s.legDecisionCurrent(gen, false) || !s.adaptiveEnabled() || utils.InitialLeg() != utils.LegHy2 || s.ladderTarget() != target || !s.adaptiveHealthy() {
		return false
	}
	check, cancel := context.WithTimeout(ctx, automaticSelectorTimeout)
	defer cancel()
	if now, err := s.clash.selection(check, Hy2ProbeSelectorTag); err != nil || now != target {
		return false
	}
	if _, err := s.commitLegDecision(gen, false, target, target); err == nil {
		log.Printf("adaptive: starting on verified %s", target)
		return true
	}
	return false
}

// Only the isolated probe selector changes during a comparison. Recheck the
// actual route and operator intent after every external operation. A health
// handoff may interrupt this work at any time.
func (s *Supervisor) compareTransports(parent context.Context, clock *adaptiveClock, live string, sample func(context.Context, int) (governorSample, error)) bool {
	if !s.adaptiveEnabled() {
		*clock = adaptiveClock{}
		return false
	}
	gen, link := s.probeGeneration.Load(), s.linkGeneration.Load()
	rung := s.ladderTarget()
	onUDP := s.onFallback()
	active, candidate := BrutalKeeperPort, LegGatePort
	from, to := RealityLegTag, rung
	if onUDP {
		if !s.electedHy2() {
			return false
		}
		active, candidate = candidate, active
		from, to = to, from
	}
	now := time.Now()
	if live != from || !clock.due(now, link, rung) || !s.adaptiveHealthy() {
		return false
	}
	lock, err := TryRealityTune()
	if err != nil {
		return false
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(parent, 36*time.Second)
	defer cancel()
	current := func() bool {
		if ctx.Err() != nil || !s.legDecisionCurrent(gen, onUDP) || !s.adaptiveEnabled() || !s.adaptiveHealthy() || s.ladderTarget() != rung {
			return false
		}
		local, stop := context.WithTimeout(ctx, automaticSelectorTimeout)
		defer stop()
		route, err := s.clash.selection(local, ProxySelectorTag)
		if err != nil || route != from {
			return false
		}
		probe, err := s.clash.selection(local, Hy2ProbeSelectorTag)
		return err == nil && probe == rung
	}
	if err := s.clash.selectProxy(ctx, Hy2ProbeSelectorTag, rung); err != nil || !current() {
		return false
	}
	*clock = adaptiveClock{now, link, rung}
	faster := fasterLeg(active, candidate, func(port int) (governorSample, error) {
		if !current() {
			return governorSample{}, errObsoleteLegDecision
		}
		r, err := sample(ctx, port)
		log.Printf("adaptive: keeper %d delivered %.2f Mbps, loaded %v, error=%v", port, r.mbps, r.loaded, err)
		if !current() {
			return governorSample{}, errObsoleteLegDecision
		}
		return r, err
	})
	if !faster {
		return false
	}
	// The keeper alone cannot confirm Internet egress.
	delay, err := s.probeLegFor(gen, onUDP, candidate)
	if err != nil || delay > time.Duration(utils.DialSlowMs)*time.Millisecond || !current() {
		return false
	}
	s.legDecisionMu.Lock()
	defer s.legDecisionMu.Unlock()
	if !current() {
		return false
	}
	if _, err := s.commitLegDecision(gen, onUDP, to, rung); err != nil {
		log.Printf("adaptive: keep %s after selector error: %v", from, err)
		return false
	}
	log.Printf("adaptive: switched %s to %s after two confirmed gains", from, to)
	return true
}
