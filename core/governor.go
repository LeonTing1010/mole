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
// Tuning compares a confirmed baseline with a single trial. A severely
// over-declared rate is lowered without trying an even higher one.
type RateGovernor struct {
	rate    int
	minRate int
	maxRate int
}

const (
	govCollapseRatio = 0.50
	govCollapseScale = 0.25
	// Leave a margin for normal TCP Brutal payload overhead.
	govLowRatio = 0.80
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

	if ratio >= govCollapseRatio {
		return g.rate, false, fmt.Sprintf("hold: delivered %.0f%%", ratio*100)
	}
	next := max(int(float64(g.rate)*govCollapseScale), int(achievedMbps*1.5))
	return g.move(next, fmt.Sprintf("measured %.1f of ↓%d — declaring far above the path", achievedMbps, g.rate))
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
