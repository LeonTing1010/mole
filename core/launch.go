package core

import (
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// Launch is an immutable choice for a single engine start. Limit belongs
// to the operator. Down is the selected aggregate, including any web lane.
type Launch struct {
	Limit, Down int
	HY2, Split  bool
	Source      string
	Proof       utils.StartupProfile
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
	if key == "" || p.Key != key || age < 0 || age >= time.Hour || !s.HasRung(p.Down) || p.Down > limit || p.Goodput <= 0 ||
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
