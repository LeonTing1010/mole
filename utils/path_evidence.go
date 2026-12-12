package utils

import "time"

// ResetPathEvidence retires observations of the old physical uplink. It does
// not change the selected leg, pacing, resource lifecycle or operator intent.
// Zero failures are not positive evidence about the replacement network.
func (s *State) ResetPathEvidence() {
	s.PathRechecking = true
	s.LastProbeAt = time.Time{}
	s.LastLatencyMs = 0
	s.LastProbeError = ""
	s.LastProbeVerdict = ""
	s.ConsecutiveFails, s.ConsecutiveOK = 0, 0
	s.LastKeepaliveAt = time.Time{}
	s.LastKeepaliveMs = 0
	s.LastKeepaliveError = ""
	s.KeepaliveFails = 0
	s.KeepaliveFailingSince = time.Time{}
	s.ResetDials()
	s.LastDialMs = 0
	s.LastDialError = ""
	s.RealityServerDown = ""
}

// RecordKeepaliveSuccess is called only for a validated delivery in the current
// probe generation. A listener or gateway echo cannot clear PathRechecking.
func (s *State) RecordKeepaliveSuccess(delay int) {
	s.PathRechecking = false
	s.KeepaliveFails = 0
	s.KeepaliveFailingSince = time.Time{}
	s.LastKeepaliveMs = delay
	s.LastKeepaliveError = ""
}
