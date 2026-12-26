package core

import (
	"context"
	"errors"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

var errObsoleteLegDecision = errors.New("leg decision belongs to an obsolete path or operator intent")

// The caller serializes selector writes with legDecisionMu. Link retirement
// and monitoring may proceed while the control request is in flight.
func (s *Supervisor) commitLegDecision(generation uint64, onFallback bool, target, adaptiveRung string) (time.Duration, error) {
	if err := s.clash.confirmAutomaticProxy(context.Background(), target); err != nil {
		return 0, err
	}
	s.stateMu.Lock()
	if !s.legDecisionCurrentLocked(generation, onFallback) || !onFallback && target != s.ladderTarget() ||
		adaptiveRung != "" && (!s.adaptiveEnabled() || adaptiveRung != s.ladderTarget() || !adaptiveHealthy(s.state)) {
		s.stateMu.Unlock()
		s.reconcileLegSelector(context.Background(), target)
		return 0, errObsoleteLegDecision
	}
	s.fallbackMu.Lock()
	if onFallback {
		s.fallback.leave(time.Now())
	} else {
		s.fallback.enter(time.Now())
		s.fallback.elected = adaptiveRung != ""
	}
	dwell := s.fallback.dwell
	s.fallbackMu.Unlock()
	s.resetKeepaliveCountLocked()
	s.stateMu.Unlock()
	return dwell, nil
}

// Reconcile an acknowledged write whose evidence or operator intent expired.
// If this retry is ambiguous, the bandwidth scheduler still reads live state.
func (s *Supervisor) reconcileLegSelector(ctx context.Context, selected string) {
	want := RealityLegTag
	leg := utils.ReadLeg()
	if !s.hasReality || leg == utils.LegHy2 || leg == utils.LegAuto && s.onFallback() {
		want = s.ladderTarget()
	}
	if selected != want {
		_ = s.clash.selectAutomaticProxy(ctx, want)
	}
}

// Qualification is optimistic: never hold the commit gate across external
// probes. The final check is repeated under legDecisionMu for selector writes.
func (s *Supervisor) legDecisionCurrent(generation uint64, onFallback bool) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.legDecisionCurrentLocked(generation, onFallback)
}

func (s *Supervisor) legDecisionCurrentLocked(generation uint64, onFallback bool) bool {
	select {
	case <-s.stopCh:
		return false
	default:
	}
	return generation == s.probeGeneration.Load() && !s.state.LinkBad &&
		utils.ReadLeg() == utils.LegAuto && s.onFallback() == onFallback
}

func (s *Supervisor) probeLegFor(generation uint64, onFallback bool, port int) (time.Duration, error) {
	if !s.legDecisionCurrent(generation, onFallback) {
		return 0, errObsoleteLegDecision
	}
	delay, err := s.probeLeg(port)
	if !s.legDecisionCurrent(generation, onFallback) {
		return 0, errObsoleteLegDecision
	}
	return delay, err
}

func (s *Supervisor) waitLegProbeFor(generation uint64, onFallback bool) error {
	if !s.legDecisionCurrent(generation, onFallback) {
		return errObsoleteLegDecision
	}
	if err := s.waitLegProbe(); err != nil {
		return err
	}
	if !s.legDecisionCurrent(generation, onFallback) {
		return errObsoleteLegDecision
	}
	return nil
}

func (s *Supervisor) verifyRecoveryFor(generation uint64) error {
	return verifyLegRecovery(func() (time.Duration, error) {
		return s.probeLegFor(generation, true, BrutalKeeperPort)
	}, func() error { return s.waitLegProbeFor(generation, true) })
}

// A failure on an obsolete link must not postpone recovery on the new one.
func (s *Supervisor) extendFallbackFor(generation uint64) (time.Duration, bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if !s.legDecisionCurrentLocked(generation, true) {
		return 0, false
	}
	s.fallbackMu.Lock()
	defer s.fallbackMu.Unlock()
	s.fallback.extend(time.Now())
	return s.fallback.dwell, true
}
