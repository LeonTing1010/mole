package core

import (
	"errors"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

var errObsoleteLegDecision = errors.New("leg decision belongs to an obsolete path or operator intent")

// Qualification is optimistic: never hold the commit gate across external
// probes. The final check is repeated under legDecisionMu for selector writes.
func (s *Supervisor) legDecisionCurrent(generation uint64, onFallback bool) bool {
	select {
	case <-s.stopCh:
		return false
	default:
	}
	return generation == s.probeGeneration.Load() &&
		utils.ReadLeg() == utils.LegAuto && s.onFallback() == onFallback &&
		!s.linkBad() && generation == s.probeGeneration.Load()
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
	s.legDecisionMu.Lock()
	defer s.legDecisionMu.Unlock()
	if !s.legDecisionCurrent(generation, true) {
		return 0, false
	}
	s.fallbackMu.Lock()
	defer s.fallbackMu.Unlock()
	s.fallback.extend(time.Now())
	return s.fallback.dwell, true
}
