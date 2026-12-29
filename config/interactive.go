package config

import (
	"slices"

	"github.com/LeonTing1010/mole/core"
)

// EnableInteractive runs after the private probe selectors are built.
// The per-start web tag keeps sing-box's persisted selection from restoring
// an unverified session after a restart. Default to following the live leg.
func (cfg *SingboxConfig) EnableInteractive(webTag string) {
	if webTag == "" || cfg.Route.Final != core.ProxySelectorTag {
		return
	}
	var web OutboundConfig
	var extra []OutboundConfig
	for _, o := range cfg.Outbounds {
		if o.Type != "hysteria2" || core.BandwidthRungMbps(o.Tag) == 0 || core.InteractiveUp(o.Tag) != 0 {
			continue
		}
		for _, r := range []core.BulkRate{
			core.InteractiveRate(o.DownMbps, o.UpMbps, false),
			core.InteractiveRate(o.DownMbps, o.UpMbps, true),
			core.SharedUploadRate(o.DownMbps, o.UpMbps),
		} {
			if r.Tag == "" {
				continue
			}
			web = o
			bulk := o
			bulk.Tag, bulk.DownMbps, bulk.UpMbps = r.Tag, r.Down, r.Up
			extra = append(extra, bulk)
			for i := range cfg.Outbounds {
				sel := &cfg.Outbounds[i]
				if sel.Type == "selector" && slices.Contains(sel.Outbounds, o.Tag) {
					sel.Outbounds = append(sel.Outbounds, bulk.Tag)
				}
			}
		}
	}
	if len(extra) == 0 {
		return
	}
	web.Tag, web.DownMbps, web.UpMbps = webTag, core.WebDown, core.WebUp
	cfg.Outbounds = append(cfg.Outbounds, extra...)
	cfg.enableWebRoute(web)
}

// Both startup and legacy sessions refine the existing decisions in place.
func (cfg *SingboxConfig) enableWebRoute(web OutboundConfig) {
	webTag := web.Tag
	cfg.Outbounds = append(cfg.Outbounds, web, OutboundConfig{Type: "selector", Tag: core.WebSelector, Default: core.ProxySelectorTag, Outbounds: []string{core.ProxySelectorTag, webTag}})

	// Refine each original decision in place. A bare rule at the head would
	// outrank explicit direct/block matches and ignore hot reloads.
	sites := RouteRule{Network: "tcp", Port: []int{80, 443}, DomainSuffix: []string{
		"chatgpt.com", "openai.com", "oaistatic.com", "claude.ai", "anthropic.com",
		"www.google.com", "www.bing.com", "duckduckgo.com",
	}}
	var rules []RouteRule
	for _, rule := range cfg.Route.Rules {
		if rule.Outbound == core.ProxySelectorTag && rule.Action == "" && len(rule.Inbound) == 0 {
			match := rule
			match.Outbound = ""
			rules = append(rules, RouteRule{Type: "logical", Mode: "and", Rules: []RouteRule{match, sites}, Outbound: core.WebSelector})
		}
		rules = append(rules, rule)
	}
	sites.Outbound = core.WebSelector
	cfg.Route.Rules = append(rules, sites)
}
