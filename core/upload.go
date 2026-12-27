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

// Check the same small resource concurrently. A cold connection or a
// single lucky response cannot win the independent bandwidth reservation.
func (s *Supervisor) webDelays(member string) (main, web int) {
	delay := func(tag string) int {
		ms, err := s.clash.TestDelay(tag, s.probeURL, 1800)
		if err != nil {
			return 0
		}
		return ms
	}
	result := make(chan int, 1)
	go func() { result <- delay(s.webTag) }()
	main = delay(member)
	return main, <-result
}

func betterWeb(main, web int, active bool) bool {
	if main <= 0 || web <= 0 || web > utils.DialSlowMs {
		return false
	}
	margin := max(40, main/5)
	if active {
		return web <= main+margin
	}
	return web <= main-margin
}

// Aggregate byte rates classify the primary delay for upload control.
// Downloads and mixed windows may qualify web service but never cut upload.
func (s *Supervisor) pathSample(ctx context.Context, tag string, active bool) (loadKind, int, bool) {
	var ms, web int
	kind := s.trafficWindow(ctx, func() { ms, web = s.webDelays(tag) })
	if !betterWeb(ms, web, active) {
		return kind, ms, false
	}
	if active {
		return kind, ms, true
	}
	next, trial := s.webDelays(tag)
	return kind, ms, betterWeb(next, trial, false)
}
