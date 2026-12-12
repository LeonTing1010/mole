package core

import (
	"errors"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

func testLinkLookup(gateway, ifname string) func() (string, string, error) {
	return func() (string, string, error) { return gateway, ifname, nil }
}

func TestUplinkChangeRetiresLocalEvidence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &Supervisor{state: &utils.State{}}
	lookup := testLinkLookup("192.168.1.1", "en0")
	old, ok := s.refreshLinkProbeTarget(linkProbeTarget{}, lookup)
	if !ok || !s.recordLinkProbe(old, 10*time.Millisecond, true) {
		t.Fatal("initial target not recorded")
	}
	s.state.LinkBad = true
	s.state.LinkBadSince = time.Now()
	s.state.LinkPHY = "old radio"
	s.invalidateLocalLink()
	if s.state.LinkBad || len(s.state.LinkSamples) != 0 || s.state.LinkGateway != "" ||
		!s.state.LinkLastAt.IsZero() || !s.state.LinkBadSince.IsZero() || s.state.LinkPHY != "" || s.probeGeneration.Load() != 1 {
		t.Fatal("old local evidence survived the uplink change")
	}
	if s.recordLinkProbe(old, time.Second, false) || s.recordLinkPHY(old.generation, "late radio") {
		t.Fatal("late evidence reached the new path")
	}
	// Reconnecting to the same address still requires a fresh window.
	fresh, ok := s.refreshLinkProbeTarget(old, lookup)
	if !ok || fresh.generation == old.generation || !s.recordLinkProbe(fresh, 5*time.Millisecond, true) || len(s.state.LinkSamples) != 1 {
		t.Fatal("same-address reconnect did not create fresh evidence")
	}
}

func TestGatewayRefreshDetectsInterfaceChangeAndPreservesStableWindow(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &Supervisor{state: &utils.State{}}
	old, _ := s.refreshLinkProbeTarget(linkProbeTarget{}, testLinkLookup("192.168.1.1", "en0"))
	s.recordLinkProbe(old, 10*time.Millisecond, true)
	same, ok := s.refreshLinkProbeTarget(old, testLinkLookup("192.168.1.1", "en0"))
	if !ok || same != old || len(s.state.LinkSamples) != 1 || s.probeGeneration.Load() != 0 {
		t.Fatal("stable route reset local evidence")
	}
	fresh, ok := s.refreshLinkProbeTarget(old, testLinkLookup("192.168.1.1", "en5"))
	if !ok || fresh.ifname != "en5" || fresh.generation == old.generation || len(s.state.LinkSamples) != 0 || s.probeGeneration.Load() != 1 {
		t.Fatal("same gateway on another interface retained old evidence")
	}
	if s.recordLinkProbe(old, time.Second, false) {
		t.Fatal("old interface sample accepted")
	}
}

func TestGatewayLookupCannotPublishAcrossUplinkChange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &Supervisor{state: &utils.State{}}
	old, _ := s.refreshLinkProbeTarget(linkProbeTarget{}, testLinkLookup("192.168.1.1", "en0"))
	_, ok := s.refreshLinkProbeTarget(old, func() (string, string, error) {
		s.invalidateLocalLink()
		return "192.168.1.1", "en0", nil
	})
	if ok || s.state.LinkGateway != "" {
		t.Fatal("stale route lookup published after uplink change")
	}
}

func TestGatewayDisappearanceClearsEvidence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &Supervisor{state: &utils.State{}}
	old, _ := s.refreshLinkProbeTarget(linkProbeTarget{}, testLinkLookup("192.168.1.1", "en0"))
	s.recordLinkProbe(old, 10*time.Millisecond, true)
	missing, ok := s.refreshLinkProbeTarget(old, func() (string, string, error) {
		return "", "", errors.New("no route")
	})
	if !ok || missing.gateway != "" || s.state.LinkGateway != "" || len(s.state.LinkSamples) != 0 || s.recordLinkProbe(old, time.Second, false) {
		t.Fatal("disappeared gateway retained valid-looking observations")
	}
}
