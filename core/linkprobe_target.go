package core

import (
	"log"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Local gateway observations belong to a physical-link generation, not a
// transport leg. Changing the transport alone must not erase local evidence.
type linkProbeTarget struct {
	generation      uint64
	gateway, ifname string
}

func (s *Supervisor) invalidateLocalLinkLocked() {
	s.linkGeneration.Add(1)
	// An in-flight tunnel or throughput probe also belongs to the old path.
	s.probeGeneration.Add(1)
	s.state.ResetPathEvidence()
	// Retire idle monitor connections and previously accumulated flood sightings.
	s.tunnelClient().CloseIdleConnections()
	_ = TakeFloodSightings()
	s.state.ResetLink()
	s.state.LinkGateway = ""
	s.state.LinkLastAt = time.Time{}
	s.state.LinkPHY = ""
	s.noteHealthLocked()
}

func (s *Supervisor) invalidateLocalLink() {
	s.legDecisionMu.Lock()
	defer s.legDecisionMu.Unlock()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.invalidateLocalLinkLocked()
	_ = utils.WriteState(s.stateSnapshotLocked())
}

// Read the route outside stateMu, then publish only if no uplink change
// occurred while reading it. Interface changes count even at the same IP.
func (s *Supervisor) refreshLinkProbeTarget(previous linkProbeTarget, lookup func() (string, string, error)) (linkProbeTarget, bool) {
	generation := s.linkGeneration.Load()
	gateway, ifname, err := lookup()
	if err != nil || gateway == "" || ifname == "" {
		gateway, ifname = "", ""
	}
	s.legDecisionMu.Lock()
	defer s.legDecisionMu.Unlock()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if generation != s.linkGeneration.Load() {
		return previous, false
	}
	if previous.generation == generation && previous.gateway != "" &&
		(previous.gateway != gateway || previous.ifname != ifname) {
		// A route-only change (or disappearing gateway) can happen without a
		// different interface address, so the uplink watcher might miss it.
		s.invalidateLocalLinkLocked()
		generation = s.linkGeneration.Load()
	}
	next := linkProbeTarget{generation, gateway, ifname}
	if next != previous {
		s.state.LinkGateway = gateway
		_ = utils.WriteState(s.stateSnapshotLocked())
		if gateway != "" {
			log.Printf("link probe: echoing gateway %s via %s", gateway, ifname)
		}
	}
	return next, true
}

func (s *Supervisor) recordLinkProbe(target linkProbeTarget, rtt time.Duration, ok bool) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if target.generation != s.linkGeneration.Load() || target.gateway == "" || target.gateway != s.state.LinkGateway {
		return false
	}
	wasBad := s.state.LinkBad
	s.state.RecordLink(int(rtt/time.Millisecond), ok)
	nowBad := s.state.LinkBad
	loss, med := s.state.LinkLoss(), s.state.LinkMedianMs()
	s.noteHealthLocked()
	_ = utils.WriteState(s.stateSnapshotLocked())
	switch {
	case nowBad && !wasBad:
		log.Printf("link: LOCAL LINK BAD — gateway %s lost %d/%d echoes, median %dms; local link and not path failure", target.gateway, loss, utils.LinkWindow, med)
		go s.logWiFiPHY(target.generation)
	case wasBad && !nowBad:
		log.Printf("link: local link clean again — gateway %s lost %d/%d echoes, median %dms", target.gateway, loss, utils.LinkWindow, med)
	}
	return true
}

func (s *Supervisor) recordLinkPHY(generation uint64, phy string) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if generation != s.linkGeneration.Load() || phy == "" {
		return false
	}
	s.state.LinkPHY = phy
	return true
}
