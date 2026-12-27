package core

import (
	"context"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

type loadKind int

const (
	unknownLoad loadKind = iota
	idleLink
	uploading
)

func classifyTraffic(up, down uint64) loadKind {
	const quiet = 64 << 10
	if up < quiet && down < quiet-up {
		return idleLink
	}
	if up >= 256<<10 && down <= up/4 {
		return uploading
	}
	return unknownLoad
}

// Only the scheduler touches this history. Two similar seconds must
// bracket the probe. A gap, mixed load or failure breaks a streak.
type uploadControl struct {
	baseline, streak       int
	quietAt, last, changed time.Time
	limited                bool
}

func (u *uploadControl) record(now time.Time, kind loadKind, ms int) {
	if now.Sub(u.last) > 90*time.Second {
		u.streak = 0
	}
	if now.Sub(u.last) < 45*time.Second {
		return
	}
	u.last = now
	if ms <= 0 {
		kind = unknownLoad
	}
	if kind == idleLink && ms <= utils.DialSlowMs {
		u.baseline, u.quietAt = ms, now
		if u.limited && now.Sub(u.changed) >= 15*time.Minute {
			u.limited, u.changed = false, now
		}
	}
	if kind != uploading || u.baseline == 0 || now.Sub(u.quietAt) > 15*time.Minute || now.Sub(u.changed) < 5*time.Minute {
		u.streak = 0
		return
	}
	bad := ms >= u.baseline+max(150, u.baseline)
	good := ms <= u.baseline+max(50, u.baseline/2)
	if (!u.limited && !bad) || (u.limited && !good) {
		u.streak = 0
		return
	}
	u.streak++
	if (!u.limited && u.streak >= 2) || (u.limited && u.streak >= 3) {
		u.limited = !u.limited
		u.streak = 0
		u.changed = now
	}
}

// Observe a small request on the busy member, never generate upload
// traffic or retain hostnames. Avoid bulk comparisons on a degraded link.
func (s *Supervisor) uploadSample(ctx context.Context, member string) (loadKind, int) {
	if !s.bulkReady() {
		return unknownLoad, 0
	}
	var delay int
	kind := s.trafficWindow(ctx, func() {
		ms, err := s.clash.TestDelay(member, s.probeURL, 1800)
		if err == nil {
			delay = ms
		}
	})
	if !s.bulkReady() {
		return unknownLoad, 0
	}
	return kind, delay
}
