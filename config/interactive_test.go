package config

import (
	"github.com/LeonTing1010/mole/core"
	"reflect"
	"slices"
	"testing"
)

// Why: A web match may refine a proxy route but must never promote a direct,
// denied or keeper flow to a different route. (Safety / routing, P0)
func TestInteractivePreservesDecisions(t *testing.T) {
	origin := []RouteRule{{Protocol: "dns", Action: "hijack-dns"}, {DomainSuffix: []string{"example.org"}, Outbound: "block"}, {RuleSet: []string{"direct"}, Outbound: "direct"}, {RuleSet: []string{"proxy"}, Outbound: "proxy"}, {IPCIDR: []string{"192.0.2.0/24"}, Outbound: "proxy"}, {Inbound: []string{"probe"}, Outbound: "proxy"}}
	base := OutboundConfig{Type: "hysteria2", Tag: "proxy-bw-200", UpMbps: 26, DownMbps: 200, Server: "192.0.2.1", Password: "fixture", TLS: &TLSConfig{Enabled: true}}
	cfg := SingboxConfig{Route: RouteConfig{Rules: origin, Final: "proxy"}, Outbounds: []OutboundConfig{
		{Type: "selector", Tag: "proxy", Outbounds: []string{base.Tag, core.RealityLegTag}, Default: core.RealityLegTag}, base,
		{Type: "selector", Tag: core.Hy2ProbeSelectorTag, Outbounds: []string{base.Tag}},
		{Type: "selector", Tag: core.StartupTuneSelector, Outbounds: []string{base.Tag}},
	}}
	cfg.EnableInteractive("web-test")
	if len(cfg.Route.Rules) != 9 || cfg.Route.Final != "proxy" {
		t.Fatal("unexpected route count")
	}
	for i, n := range []int{0, 1, 2, 4, 6, 7} {
		if !reflect.DeepEqual(cfg.Route.Rules[n], origin[i]) {
			t.Fatal(i)
		}
	}
	for j, n := range []int{3, 5} {
		w := cfg.Route.Rules[n]
		match := origin[j+3]
		match.Outbound = ""
		if w.Type != "logical" || w.Mode != "and" || w.Outbound != core.WebSelector || len(w.Rules) != 2 || !reflect.DeepEqual(w.Rules[0], match) || !slices.Contains(w.Rules[1].DomainSuffix, "chatgpt.com") {
			t.Fatal(w)
		}
	}
	out := map[string]OutboundConfig{}
	for _, o := range cfg.Outbounds {
		out[o.Tag] = o
	}
	if out[core.WebSelector].Default != "proxy" || out["web-test"].UpMbps != 3 || out["web-test"].DownMbps != 20 || out["web-test"].TLS != base.TLS {
		t.Fatal("web path")
	}
	if o := out["proxy-bw-200-u13-shared"]; o.DownMbps != 200 || o.UpMbps != 13 {
		t.Fatal("upload-only setting lost downlink")
	}
	for _, tag := range []string{"proxy-bw-200-u26", "proxy-bw-200-u13"} {
		member := out[tag]
		if member.DownMbps != 180 || member.UpMbps != core.InteractiveUp(tag)-3 || member.TLS != base.TLS || member.Password != base.Password {
			t.Fatal(tag)
		}
		for _, sel := range []string{"proxy", core.Hy2ProbeSelectorTag, core.StartupTuneSelector} {
			if !slices.Contains(out[sel].Outbounds, tag) {
				t.Fatal(sel, tag)
			}
		}
	}
}
