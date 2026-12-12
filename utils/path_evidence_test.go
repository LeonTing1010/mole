package utils

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestResetPathEvidenceDoesNotDeclareHealth(t *testing.T) {
	now := time.Now()
	s := State{
		Mode: ModeProxy, Server: "node", PID: 5,
		LastProbeAt: now, LastProbeVerdict: ProbeAlive, LastLatencyMs: 20,
		LastProbeError: "old", ConsecutiveOK: 5, ConsecutiveFails: 3,
		LastKeepaliveAt: now, LastKeepaliveMs: 50, LastKeepaliveError: "old",
		KeepaliveFails: 5, KeepaliveFailingSince: now,
		RealityServerDown: "old refusal", BandwidthDownMbps: 400,
		RealityRateMbps: 600, RealityPacingState: "confirmed", LidDestroy: LidDestroyArmed,
	}
	for i := 0; i < DialBadEnter; i++ {
		s.RecordDial(0, errors.New("old dial"))
	}
	s.ResetPathEvidence()
	if s.Health() != HealthChecking || s.Health().Usable() || !s.PathRechecking {
		t.Fatalf("reset manufactured health: %s", s.Health())
	}
	if s.ConsecutiveOK != 0 || s.ConsecutiveFails != 0 || s.KeepaliveFails != 0 ||
		s.LastProbeVerdict != "" || s.LastProbeError != "" || s.LastKeepaliveError != "" ||
		!s.LastProbeAt.IsZero() || !s.LastKeepaliveAt.IsZero() || !s.LastDialAt.IsZero() ||
		!s.KeepaliveFailingSince.IsZero() || s.LastLatencyMs != 0 || s.LastKeepaliveMs != 0 ||
		s.LastDialError != "" || s.LastDialMs != 0 || s.SlowNewFlows || len(s.DialSamples) != 0 ||
		s.RealityServerDown != "" {
		t.Fatalf("old path evidence retained: %+v", s)
	}
	if s.Mode != ModeProxy || s.Server != "node" || s.PID != 5 || s.BandwidthDownMbps != 400 ||
		s.RealityRateMbps != 600 || s.RealityPacingState != "confirmed" || s.LidDestroy != LidDestroyArmed {
		t.Fatal("retiring observations changed live configuration or lifecycle")
	}
	// The status process must see the same pending state after JSON readback.
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var saved State
	if err := json.Unmarshal(data, &saved); err != nil || saved.Health() != HealthChecking {
		t.Fatalf("checking state lost on disk: %s %v", saved.Health(), err)
	}
}

func TestRecheckingNeedsFreshDeliveryButDoesNotHideFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		verdict ProbeVerdict
		fails, warmFails int
		linkBad bool
		want Health
	}{
		{"listener alive", ProbeAlive, 0, 0, false, HealthChecking},
		{"direct probes silent", ProbeSilent, ProbeSilentThreshold, 1, false, HealthChecking},
		{"confirmed refusal", ProbeRefused, 1, 0, false, HealthVPSDown},
		{"no local uplink", ProbeNoLink, 1, 0, false, HealthNoLink},
		{"local link bad", ProbeAlive, 0, 0, true, HealthLocalLink},
		{"new warm failure threshold", ProbeAlive, 0, KeepaliveFailThreshold, false, HealthPathDead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := State{PathRechecking: true, LastProbeVerdict: tc.verdict,
				ConsecutiveFails: tc.fails, KeepaliveFails: tc.warmFails, LinkBad: tc.linkBad}
			if got := s.Health(); got != tc.want || got.Usable() {
				t.Fatalf("health=%s want %s", got, tc.want)
			}
		})
	}
	s := State{PathRechecking: true, LastProbeVerdict: ProbeSilent, ConsecutiveFails: ProbeSilentThreshold}
	s.RecordKeepaliveSuccess(42)
	if s.PathRechecking || s.Health() != HealthDegraded || !s.Health().Usable() || s.LastKeepaliveMs != 42 {
		t.Fatal("fresh authenticated delivery did not restore usable health")
	}
	s.ConsecutiveFails = 0
	if s.Health() != HealthOK {
		t.Fatal("fully recovered path did not become healthy")
	}
}
