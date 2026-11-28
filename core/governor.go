package core

import "fmt"

// RateGovernor moves a declared TCP Brutal rate toward what this client can
// actually pull through the tunnel.
//
// TCP Brutal is deliberately not adaptive. It paces at the rate it is told and
// never probes for more, which is exactly what makes it win on long, lossy
// paths: no slow-start climb, and path loss is not mistaken for congestion. The
// price is that a stale declaration is never corrected by the protocol itself.
//
// For a laptop talking to a VPS the bottleneck is usually the side the node
// cannot observe — Wi-Fi, a congested uplink, a tethering quota. The node sees
// 8 multiplexed streams arriving through a tunnel and cannot attribute loss to
// any of them, so the only place a correction can be measured is on the client,
// where the bottleneck sits.
//
// A severe shortfall reduces the declaration immediately; a smaller one
// needs two samples. Increases are handled by the reversible trial in
// sampleCycle, since throughput measured at the current rate cannot establish
// whether a higher declaration will help.
type RateGovernor struct {
	rate    int
	minRate int
	maxRate int

	misses int // consecutive samples falling short of the declaration
	ready  int // consecutive healthy samples eligible for an upward trial
}

const (
	govCollapseRatio = 0.50
	govCollapseScale = 0.25
	// Healthy Brutal payload throughput can be ~82–88% of the declaration.
	govLowRatio  = 0.80
	govLowScale  = 0.85
	govLowStreak = 2
)

// NewRateGovernor seeds the loop at initial and clamps it to [minRate,maxRate].
// A non-positive maxRate means unbounded above.
func NewRateGovernor(initial, minRate, maxRate int) *RateGovernor {
	g := &RateGovernor{rate: initial, minRate: minRate, maxRate: maxRate}
	g.rate = g.clamp(initial)
	return g
}

// Rate is the rate the governor currently wants declared.
func (g *RateGovernor) Rate() int { return g.rate }

// Observe records throughput measured at the current declaration and applies
// any warranted reduction. Positive samples at an acknowledged rate are required.
func (g *RateGovernor) Observe(achievedMbps float64) (int, bool, string) {
	if achievedMbps <= 0 || g.rate <= 0 {
		return g.rate, false, ""
	}
	ratio := achievedMbps / float64(g.rate)

	switch {
	case ratio < govCollapseRatio:
		g.misses = 0
		next := int(float64(g.rate) * govCollapseScale)
		// Floor at 1.5× the measurement, but never above the current
		// declaration — this band means "we are under-delivering", so the new
		// rate has to be a drop.
		if floor := int(achievedMbps * 1.5); floor > next && floor < g.rate {
			next = floor
		}
		return g.move(next,
			fmt.Sprintf("measured %.1f of ↓%d — declaring far above the path", achievedMbps, g.rate))

	case ratio < govLowRatio:
		g.misses++
		if g.misses >= govLowStreak {
			g.misses = 0
			return g.move(int(float64(g.rate)*govLowScale),
				fmt.Sprintf("measured %.1f of ↓%d twice", achievedMbps, g.rate))
		}

	default:
		g.misses = 0
	}
	return g.rate, false, fmt.Sprintf("hold: delivered %.0f%%, low streak %d", ratio*100, g.misses)
}

// Reset drops evidence collected on the previous link or before a failed
// probe. The current rate remains the starting point for the next sample.
func (g *RateGovernor) Reset() {
	g.misses, g.ready = 0, 0
}

func (g *RateGovernor) move(next int, reason string) (int, bool, string) {
	next = g.clamp(next)
	if next == g.rate {
		return g.rate, false, "at rate bound: " + reason
	}
	g.rate = next
	return next, true, reason
}

func (g *RateGovernor) clamp(n int) int {
	if n < g.minRate {
		n = g.minRate
	}
	if g.maxRate > 0 && n > g.maxRate {
		return g.maxRate
	}
	return n
}
