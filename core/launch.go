package core

import (
	"time"

	"github.com/LeonTing1010/mole/utils"
)

const LaunchLifetime = time.Hour

// Launch holds the choice for one engine start. Down is the aggregate
// including any web lane. Limit is the separate operator ceiling.
type Launch struct {
	Measured      time.Time
	Began         time.Time
	link          uint64
	emergency     bool // active HY2 must retain the TCP return test across restarts
	Limit, Down   int
	RequestedDown int // startup policy, retained across same-link failovers
	HY2, Split    bool
	Source        string
	Proof         utils.StartupProfile
}

// A saved preference may outlive its original server or bandwidth ladder.
func (s BandwidthSchedule) RequestedStart(limit int) int {
	if n := utils.ReadStartupRate(); n > 0 && n <= limit && s.HasRung(n) {
		return n
	}
	return 0
}

// NativeMember leaves upload congestion control to QUIC. Use separate
// tags so a manual ceiling can always select the unmodified ladder.
func NativeMember(down int, split bool) string {
	tag := BandwidthRungTag(down) + "-native"
	if split {
		return tag + "-web"
	}
	return tag
}

// Reuse requires the same path and policy, recent complete evidence and a
// fresh, warm exchange on the actual selected member. A hit never renews age.
func (s BandwidthSchedule) ReuseLaunch(p utils.StartupProfile, key string, limit int, web bool, warm func(int, bool) time.Duration) bool {
	age := time.Since(p.Measured)
	if key == "" || p.Key != key || age < 0 || age >= LaunchLifetime || !s.HasRung(p.Down) || p.Down > limit || p.Goodput <= 0 ||
		p.Idle <= 0 || p.Idle > time.Duration(utils.DialSlowMs)*time.Millisecond {
		return false
	}
	rate, delay := p.Down, p.Loaded
	if p.Split {
		if !web || !p.WebWins || p.Down != limit || p.Down < 4*WebDown {
			return false
		}
		rate -= WebDown
		delay = p.Web
	}
	if !(LaunchSample{Idle: p.Idle}).responsive(delay) || p.Delivery < .85*float64(rate) {
		return false
	}
	rtt := warm(p.Down, p.Split)
	delta := max(rtt-p.Idle, p.Idle-rtt)
	return rtt > 0 && rtt <= time.Duration(utils.DialSlowMs)*time.Millisecond && delta <= max(25*time.Millisecond, p.Idle/4)
}
