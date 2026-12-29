package core

import (
	"context"
	"log"
	"slices"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// The scheduler publishes a confirmed resting point to the failover probes.
// Never rewrite the operator's ceiling or the pinned-HY2 startup cache.
type adaptiveRung struct {
	link       uint64
	seed, down int
}

func (s *Supervisor) tunedDown(setting utils.CeilingSetting) int {
	if p := s.launchPlan(setting); p != nil {
		return p.Down
	}
	if prev := s.launch.Load(); prev != nil && s.startupPolicy(setting) {
		return s.schedule.SafeStart(min(setting.Down, prev.Down))
	}
	if r := s.rung.Load(); r != nil && setting.Tune && r.seed == setting.Down && r.link == s.linkGeneration.Load() && s.adaptiveEnabled() {
		return r.down
	}
	return setting.Down
}

// Prefer a shorter combined wait. A substantial queue reduction can buy
// back up to 10% of payload speed; never promote a slow or missing response.
func beatsRung(trial, base governorSample) bool {
	if trial.loaded <= 0 || trial.loaded > time.Duration(utils.DialSlowMs)*time.Millisecond ||
		sampleCost(trial) >= sampleCost(base) {
		return false
	}
	faster := trial.mbps >= base.mbps*recoveryMinGain && trial.loaded <= base.loaded+max(25*time.Millisecond, base.loaded/4)
	responsive := trial.mbps >= base.mbps*.90 && base.loaded-trial.loaded >= max(50*time.Millisecond, base.loaded/4)
	return faster || responsive
}

// Reserve at most one automatic comparison per tick, even on rejection.
// Transport selection has priority; an emergency fallback is never tuned.
func (s *Supervisor) adaptiveTick(ctx context.Context, b *backgroundBudget, live string, sample func(context.Context, int) (governorSample, error)) (reserved, changed bool) {
	if !s.adaptiveEnabled() || s.startupPolicy(utils.ReadCeilingSetting()) {
		b.transport = adaptiveClock{}
		return false, false
	}
	elected := s.electedHy2()
	if s.onFallback() && !elected {
		return false, false
	}
	now := time.Now()
	link := s.linkGeneration.Load()
	if b.transport.due(now, link, s.ladderTarget()) {
		if !s.backgroundIdle(ctx) {
			return true, false
		}
		return true, s.compareTransports(ctx, &b.transport, live, sample)
	}
	setting := utils.ReadCeilingSetting()
	if b.noRungProbe || !elected || !setting.Tune || now.Sub(b.rungAt) < 30*time.Minute || !s.schedule.HasRung(setting.Down) {
		return false, false
	}
	down := s.tunedDown(setting)
	rungs := s.schedule.Rungs()
	i, ok := slices.BinarySearch(rungs, down)
	if !ok || live != s.rateTag(setting, down) || i == 0 && down == setting.Down {
		return false, false
	}
	// Alternate neighbours within the ceiling. After a descent try recovery first.
	j := i - 1
	if i == 0 || b.tryUp && down < setting.Down {
		j = i + 1
	}
	if !s.backgroundIdle(ctx) {
		return true, false
	}
	lock, err := TryRealityTune()
	if err != nil {
		return true, false
	}
	defer lock.Close()
	b.rungAt, b.tryUp = now, j < i
	return true, s.compareRungs(ctx, setting, link, down, rungs[j], sample)
}

func (s *Supervisor) compareRungs(parent context.Context, setting utils.CeilingSetting, link uint64, down, candidate int, sample func(context.Context, int) (governorSample, error)) bool {
	ctx, cancel := context.WithTimeout(parent, 36*time.Second)
	defer cancel()
	gen := s.probeGeneration.Load()
	from, to := s.rateTag(setting, down), s.rateTag(setting, candidate)
	currentLocked := func() bool {
		return ctx.Err() == nil && link == s.linkGeneration.Load() && s.legDecisionCurrentLocked(gen, true) &&
			s.electedHy2() && s.adaptiveEnabled() && s.bulkReadyLocked() && utils.ReadCeilingSetting() == setting && s.tunedDown(setting) == down &&
			s.rateTag(setting, down) == from && s.rateTag(setting, candidate) == to
	}
	current := func() bool {
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		return currentLocked()
	}
	selected := func(selector, want string) bool {
		local, stop := context.WithTimeout(ctx, automaticSelectorTimeout)
		defer stop()
		got, err := s.clash.selection(local, selector)
		return err == nil && got == want
	}
	won := pairedWins(down, candidate, func(rung int) (governorSample, error) {
		tag := s.rateTag(setting, rung)
		if !current() || !selected(ProxySelectorTag, from) || s.clash.selectProxy(ctx, StartupTuneSelector, tag) != nil ||
			!selected(StartupTuneSelector, tag) || !current() {
			return governorSample{}, errObsoleteLegDecision
		}
		result, err := sample(ctx, StartupTunePort)
		log.Printf("adaptive: HY2 %d delivered %.2f Mbps, loaded %v, error=%v", rung, result.mbps, result.loaded, err)
		if !current() || !selected(StartupTuneSelector, tag) || !selected(ProxySelectorTag, from) {
			return governorSample{}, errObsoleteLegDecision
		}
		return result, err
	}, beatsRung)
	if !won || !current() {
		return false
	}
	// Verify public egress through this exact outbound before committing.
	delay, err := s.clash.TestDelay(to, s.probeURL, s.probeTimeMs)
	if err != nil || delay <= 0 || delay > utils.DialSlowMs {
		return false
	}
	s.legDecisionMu.Lock()
	defer s.legDecisionMu.Unlock()
	if !selected(ProxySelectorTag, from) || !current() {
		return false
	}
	if err := s.setMain(ctx, to, true); err != nil {
		log.Printf("adaptive: keep %s after rung selector error: %v", from, err)
		return false
	}
	confirmed := selected(ProxySelectorTag, to)
	s.stateMu.Lock()
	if !confirmed || !currentLocked() {
		s.stateMu.Unlock()
		s.reconcileLegSelector(context.Background(), to)
		return false
	}
	s.rung.Store(&adaptiveRung{link, setting.Down, candidate})
	s.resetKeepaliveCountLocked()
	s.stateMu.Unlock()
	log.Printf("adaptive: HY2 %d → %d Mbps after two confirmed comparisons", down, candidate)
	return true
}
