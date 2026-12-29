package config

import (
	"fmt"
	"slices"

	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

// SetInitialRoute runs before TUN takeover. The scheduler and the private
// health gate must start from the same budget, even with a warm cache.
func (cfg *SingboxConfig) SetInitialRoute(mode string, limit int, web string, plan *core.Launch) error {
	target := core.BandwidthRungTag(limit)
	if plan == nil && mode == utils.LegHy2 {
		for _, o := range cfg.Outbounds {
			if o.Tag == core.Hy2ProbeSelectorTag && !slices.Contains(o.Outbounds, target) {
				target = o.Default
			}
		}
	}
	if plan != nil {
		if plan.Down <= 0 || plan.Down > limit || plan.Limit != limit || mode != utils.LegAdaptive || plan.Split && (!plan.HY2 || web == "" || plan.Down < 4*core.WebDown) {
			return fmt.Errorf("invalid startup path")
		}
		var extra []OutboundConfig
		for i := range cfg.Outbounds {
			o := &cfg.Outbounds[i]
			if o.Type != "hysteria2" || o.DownMbps > plan.Down || o.Tag != core.BandwidthRungTag(o.DownMbps) {
				continue
			}
			native := *o
			native.Tag = core.NativeMember(o.DownMbps, false)
			native.UpMbps = 0
			extra = append(extra, native)
			if plan.Split && o.DownMbps == plan.Down {
				native.Tag = core.NativeMember(o.DownMbps, true)
				native.DownMbps -= core.WebDown
				extra = append(extra, native)
			}
		}
		if len(extra) == 0 {
			return fmt.Errorf("no eligible startup members")
		}
		// Limit the active session to the native recovery ladder. Do not
		// expose a separate mutable tuning listener or legacy upload profiles.
		if web != "" {
			lane := extra[0]
			lane.Tag, lane.DownMbps = web, core.WebDown
			cfg.enableWebRoute(lane)
		}
		cfg.Outbounds = append(cfg.Outbounds, extra...)
		for i := range cfg.Outbounds {
			sel := &cfg.Outbounds[i]
			if sel.Type == "selector" && (sel.Tag == core.ProxySelectorTag || sel.Tag == core.Hy2ProbeSelectorTag) {
				for _, o := range extra {
					sel.Outbounds = append(sel.Outbounds, o.Tag)
				}
			}
		}
		target = core.NativeMember(plan.Down, plan.Split)
	}
	var main, probe, webSet bool
	for i := range cfg.Outbounds {
		s := &cfg.Outbounds[i]
		if s.Type != "selector" {
			continue
		}
		switch s.Tag {
		case core.ProxySelectorTag:
			main = slices.Contains(s.Outbounds, target)
			if main && (mode == utils.LegHy2 || !slices.Contains(s.Outbounds, core.RealityLegTag) || plan != nil && plan.HY2) {
				s.Default = target
			}
		case core.Hy2ProbeSelectorTag:
			probe = slices.Contains(s.Outbounds, target)
			if probe {
				s.Default = target
			}
		case core.WebSelector:
			if plan != nil && plan.Split && slices.Contains(s.Outbounds, web) {
				s.Default = web
				webSet = true
			}
		}
	}
	if plan != nil && (!main || !probe || plan.Split && !webSet) {
		return fmt.Errorf("startup member missing from selector")
	}
	return nil
}
