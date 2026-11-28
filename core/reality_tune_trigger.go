package core

// A steady link needs only the normal health checks. A ready transition or a
// changed radio channel permits one bulk comparison.
type realityTuneTrigger struct {
	network string
	ready   bool
}

func (t *realityTuneTrigger) shouldSample(network string, ready bool) bool {
	newEpisode := ready && (!t.ready || t.network != network)
	t.network, t.ready = network, ready
	return newEpisode
}
