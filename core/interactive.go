package core

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/LeonTing1010/mole/utils"
)

// The scheduler publishes immutable snapshots. Failover and transport
// comparisons can then qualify the same member that carries new flows.
type webProfile struct {
	link       uint64
	seed, down int
	upload     uploadControl
}

func (s *Supervisor) rateTag(setting utils.CeilingSetting, down int) string {
	p := s.web.Load()
	if p != nil && p.link == s.linkGeneration.Load() && p.seed == setting.Down && setting.Tune &&
		s.electedHy2() && s.adaptiveEnabled() && utils.InteractiveEnabled() {
		if r := InteractiveRate(down, s.schedule.RungUp(down), p.upload.limited); r.Tag != "" {
			return r.Tag
		}
	}
	return BandwidthRungTag(down)
}

// Probe outside the decision lock. Lost web egress rejoins the main path.
// Discard evidence across rung, link, preference and health changes.
func (s *Supervisor) webTarget(ctx context.Context, now time.Time, setting utils.CeilingSetting, backoff int, member string) string {
	if s.webTag == "" {
		return member
	}
	down := BandwidthRungMbps(member)
	link, gen := s.linkGeneration.Load(), s.probeGeneration.Load()
	valid := func() bool {
		return ctx.Err() == nil && link == s.linkGeneration.Load() && gen == s.probeGeneration.Load() &&
			s.adaptiveEnabled() && s.electedHy2() && s.adaptiveHealthy() && utils.ReadCeilingSetting() == setting && utils.InteractiveEnabled()
	}
	drop := func() string { s.web.Store(nil); return member }
	if backoff != 0 || !setting.Tune || down == 0 || down > setting.Down ||
		InteractiveRate(down, s.schedule.RungUp(down), false).Tag == "" || !valid() {
		return drop()
	}
	delay, err := s.clash.TestDelay(s.webTag, s.probeURL, 1800)
	if err != nil || delay <= 0 || delay > utils.DialSlowMs || !valid() {
		return drop()
	}
	next := webProfile{link: link, seed: setting.Down, down: down}
	if prev := s.web.Load(); prev != nil && prev.link == link && prev.seed == setting.Down {
		next.upload.limited, next.upload.changed = prev.upload.limited, prev.upload.changed
		if prev.down == down {
			next.upload = prev.upload
			tag := s.rateTag(setting, down)
			if now.Sub(next.upload.last) >= 45*time.Second && s.clash.selected(ctx, ProxySelectorTag, tag) {
				kind, ms := s.uploadSample(ctx, tag)
				if !valid() || !s.clash.selected(ctx, ProxySelectorTag, tag) {
					return drop()
				}
				next.upload.record(now, kind, ms)
				if next.upload.limited != prev.upload.limited {
					log.Printf("HY2 upload pressure: limited=%t, idle=%d ms, sample=%d ms", next.upload.limited, next.upload.baseline, ms)
				}
			}
		}
	}
	s.web.Store(&next)
	return s.rateTag(setting, down)
}

func (c *ClashClient) selected(parent context.Context, sel, member string) bool {
	ctx, cancel := context.WithTimeout(parent, automaticSelectorTimeout)
	defer cancel()
	got, err := c.selection(ctx, sel)
	return err == nil && got == member
}

func (c *ClashClient) setWeb(parent context.Context, member string) error {
	ctx, cancel := context.WithTimeout(parent, automaticSelectorTimeout)
	defer cancel()
	if c.selected(ctx, WebSelector, member) {
		return nil
	}
	if err := c.selectProxy(ctx, WebSelector, member); err != nil {
		return err
	}
	if !c.selected(ctx, WebSelector, member) {
		return fmt.Errorf("interactive selector did not confirm %s", member)
	}
	return nil
}

// Return the web selector to proxy before lifting the bulk reservation.
// Enable it only after the live member is confirmed. A broken secondary
// control path must never veto an emergency change to the primary.
func (s *Supervisor) setMain(ctx context.Context, member string, change bool) error {
	c := s.clash
	split := InteractiveUp(member) > 0
	if s.webTag != "" && !split {
		if err := c.setWeb(ctx, ProxySelectorTag); err != nil {
			log.Printf("interactive: follow primary: %v", err)
		}
	}
	if change {
		if err := c.confirmAutomaticProxy(ctx, member); err != nil {
			return err
		}
	}
	if !split {
		return nil
	}
	// An ABBA winner is committed before the resting down rung is
	// published. Validate its budget against the current policy, not the
	// previous rung, and leave the final decision to the caller's guard.
	valid := func() bool {
		set := utils.ReadCeilingSetting()
		down := BandwidthRungMbps(member)
		return s.webTag != "" && down <= set.Down && s.schedule.HasRung(down) && s.rateTag(set, down) == member &&
			s.adaptiveHealthy() && c.selected(ctx, ProxySelectorTag, member)
	}
	if !valid() {
		_ = c.setWeb(context.Background(), ProxySelectorTag)
		return errObsoleteLegDecision
	}
	err := c.setWeb(ctx, s.webTag)
	if err == nil && valid() {
		return nil
	}
	_ = c.setWeb(context.Background(), ProxySelectorTag)
	if err != nil {
		return err
	}
	return errObsoleteLegDecision
}
