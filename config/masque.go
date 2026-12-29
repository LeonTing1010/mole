package config

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/LeonTing1010/mole/core"
)

const MasqueServerName = "gateway.mole.invalid"

type MasqueCredentials struct {
	Server      string `json:"server"`
	Password    string `json:"password"`
	Certificate string `json:"certificate"`
}

type MasqueEndpointOptions struct {
	Type                   string     `json:"type"`
	Tag                    string     `json:"tag"`
	Server                 string     `json:"server"`
	ServerPort             int        `json:"server_port"`
	Username               string     `json:"username"`
	Password               string     `json:"password"`
	TLS                    *TLSConfig `json:"tls"`
	Version                int        `json:"version"`
	DisableVersionFallback bool       `json:"disable_version_fallback"`
	MTU                    int        `json:"mtu"`
	OnDemand               bool       `json:"on_demand"`
}

// EnableMasque runs last. Only previously proxied TUN decisions may enter
// this selector. The probe routes do not follow it, even during a failure.
func (c *SingboxConfig) EnableMasque(p MasqueCredentials) error {
	return c.enableMasque(p, false)
}

// EnableMasquePrimary upgrades a REALITY-only configuration. Starting with
// the small graph keeps all HY2 listeners, rate controls and probes out.
func (c *SingboxConfig) EnableMasquePrimary(p MasqueCredentials) error {
	return c.enableMasque(p, true)
}

func (c *SingboxConfig) enableMasque(p MasqueCredentials, primary bool) error {
	ip, err := netip.ParseAddr(p.Server)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || p.Password == "" || strings.TrimSpace(p.Certificate) == "" {
		return fmt.Errorf("invalid MASQUE server identity")
	}
	main := slices.IndexFunc(c.Outbounds, func(o OutboundConfig) bool { return o.Tag == core.ProxySelectorTag })
	if len(c.Endpoints) != 0 || c.Route.Final != core.ProxySelectorTag || c.Experimental == nil || c.Experimental.CacheFile == nil || main < 0 {
		return fmt.Errorf("invalid MASQUE routing configuration")
	}
	leg := &c.Outbounds[main]
	if primary {
		if leg.Type != "vless" || leg.TLS == nil || leg.TLS.Reality == nil || !leg.TLS.Reality.Enabled || leg.Server != p.Server ||
			slices.ContainsFunc(c.Outbounds, func(o OutboundConfig) bool {
				return o.Type == "hysteria2" || o.Type == "selector" || o.Tag == core.RealityLegTag
			}) {
			return fmt.Errorf("CONNECT-IP primary requires a matching REALITY-only configuration")
		}
	} else if leg.Type != "selector" {
		return fmt.Errorf("MASQUE requires a dual-transport configuration")
	}
	tun := slices.IndexFunc(c.Inbounds, func(i InboundConfig) bool { return i.Type == "tun" && i.Tag == "tun-in" })
	if tun < 0 {
		return fmt.Errorf("missing TUN for MASQUE")
	}
	c.Endpoints = []MasqueEndpointOptions{p.Endpoint()}
	c.Inbounds[tun].Stack = ""
	c.Inbounds[tun].Address = append(c.Inbounds[tun].Address, "fd78:6d6f:6c65::1/126")
	c.Experimental.CacheFile.Path = core.MasqueCachePath()
	c.enableRelayDNS()
	in, gates := MasqueGates(core.MasqueTargets())
	c.Inbounds = append(c.Inbounds, in...)
	if guard, ok := directIPv6Fallback(c.Route.Rules); ok {
		gates = append(gates, guard)
	}
	if primary {
		leg.Tag = core.RealityLegTag
		c.Outbounds = append(c.Outbounds, OutboundConfig{Type: "selector", Tag: core.ProxySelectorTag, Default: core.RealityLegTag, Outbounds: []string{core.RealityLegTag, core.MasqueEndpoint}})
		c.Route.Rules = append(gates, primaryRules(c.Route.Rules)...)
	} else {
		c.Outbounds = append(c.Outbounds, OutboundConfig{Type: "selector", Tag: core.MasqueSelector, Default: core.ProxySelectorTag, Outbounds: []string{core.ProxySelectorTag, core.MasqueEndpoint}})
		c.Route.Rules = append(gates, masqueRules(c.Route.Rules)...)
	}
	return nil
}

// A proxy-bound FakeIP must resolve inside the selected tunnel. Leave
// direct/block rules in place, including ones that precede explicit proxy
// exceptions. Do not feed the resolver a request from its own transport.
func primaryRules(original []RouteRule) []RouteRule {
	var out []RouteRule
	for _, r := range original {
		if r.Outbound == core.ProxySelectorTag && (r.Action == "" || r.Action == "route") && (len(r.Inbound) == 0 || r.Invert || slices.Contains(r.Inbound, "tun-in")) {
			resolve := r
			resolve.Outbound, resolve.Action, resolve.Server = "", "resolve", "dns-remote"
			out = append(out, resolve)
		}
		out = append(out, r)
	}
	return append(out, RouteRule{Inbound: []string{"tun-in"}, Action: "resolve", Server: "dns-remote"})
}

// This fixed HTTPS forwarder checks the actual primary selector, including
// encrypted DNS, even when the alternate engine failed to start.
func (c *SingboxConfig) AddPrimaryGate() {
	const tag = "primary-exit"
	c.Inbounds = append(c.Inbounds, InboundConfig{Type: "direct", Tag: tag, Network: "tcp", Listen: "127.0.0.1", ListenPort: core.RealityEgressPort, OverrideAddress: "one.one.one.one", OverridePort: 443})
	c.Route.Rules = append([]RouteRule{
		{Inbound: []string{tag}, Action: "resolve", Server: "dns-remote", Strategy: "ipv4_only"},
		{Inbound: []string{tag}, Outbound: core.ProxySelectorTag},
	}, c.Route.Rules...)
}

// Apps using HTTPDNS can bypass AAAA suppression. For an unmapped
// domestic address the physical IPv6 guard would refuse the direct leg
// after TUN already accepted TCP. Reject before sniff to allow IPv4 retry.
// Keep the reset even in a burst, when reject would otherwise start dropping.
func directIPv6Fallback(rules []RouteRule) (RouteRule, bool) {
	parts := []RouteRule{
		{Inbound: []string{"tun-in"}, Network: "tcp", IPVersion: 6, Port: []int{80, 443, 8080}, RuleSet: []string{"geoip-cn"}},
		{DomainRegex: []string{".+"}, Invert: true},
	}
	for _, r := range rules {
		if r.Outbound == "direct" && slices.Equal(r.RuleSet, []string{"geoip-cn"}) && !r.Invert {
			return RouteRule{Type: "logical", Mode: "and", Rules: parts, Action: "reject", NoDrop: true}, true
		}
		// Preserve earlier explicit choices, including VPS host routes,
		// without changing the original rules or resolving any new names.
		if r.Outbound == "" || (len(r.Inbound) != 0 && !slices.Contains(r.Inbound, "tun-in") && !r.Invert) {
			continue
		}
		r.Outbound, r.Action, r.Invert = "", "", !r.Invert
		parts = append(parts, r)
	}
	return RouteRule{}, false
}

func (p MasqueCredentials) Endpoint() MasqueEndpointOptions {
	return MasqueEndpointOptions{
		Type: "masque-client", Tag: core.MasqueEndpoint, Server: p.Server, ServerPort: 8443, Username: "mole", Password: p.Password, Version: 3, DisableVersionFallback: true, MTU: 1280, OnDemand: true,
		TLS: &TLSConfig{Enabled: true, ServerName: MasqueServerName, Certificate: strings.Split(strings.TrimSpace(p.Certificate), "\n")},
	}
}

func MasqueGates(targets [4]core.MasqueTarget) ([]InboundConfig, []RouteRule) {
	var in []InboundConfig
	// Never accept reverse connections initiated by the IP peer.
	gates := []RouteRule{{Inbound: []string{core.MasqueEndpoint}, Action: "reject"}}
	for _, g := range targets {
		in = append(in, InboundConfig{Type: "direct", Tag: g.Tag, Network: g.Network, Listen: "127.0.0.1", ListenPort: g.Port, OverrideAddress: g.Host, OverridePort: g.TargetPort})
		gates = append(gates, RouteRule{Inbound: []string{g.Tag}, Outbound: core.MasqueEndpoint})
	}
	return in, gates
}

// Never synthesize AAAA for an IPv4-only site. Preserve fake A and dispatch
// real AAAA through encrypted DNS. Domestic/direct names keep IPv4 behavior.
func (c *SingboxConfig) enableRelayDNS() {
	c.DNS.Strategy = "prefer_ipv4"
	c.DNS.ReverseMapping = true
	var rules []DNSRule
	for _, rule := range c.DNS.Rules {
		if rule.Server != "" && (len(rule.QueryType) == 0 || slices.Contains(rule.QueryType, "AAAA")) {
			six := rule
			six.QueryType = []string{"AAAA"}
			switch rule.Server {
			case "dns-direct":
				six.Server = ""
				six.Action = "predefined"
			case "dns-fake":
				six.Server = "dns-remote"
			}
			rules = append(rules, six)
		}
		rules = append(rules, rule)
	}
	c.DNS.Rules = rules
}

func masqueRules(original []RouteRule) []RouteRule {
	var out []RouteRule
	// A dual-stack website can keep the low-latency stream path even
	// when the OS prefers its AAAA answer. Respect prior QUIC policy.
	native6 := RouteRule{Type: "logical", Mode: "and", Rules: []RouteRule{
		{IPVersion: 6}, {Port: []int{80, 443}, Invert: true},
	}}
	eligible := RouteRule{Type: "logical", Mode: "or", Rules: []RouteRule{{Network: "udp"}, native6}}
	restrict := func(matches ...RouteRule) {
		parts := append(matches, RouteRule{Inbound: []string{"tun-in"}}, eligible)
		// A FakeIP domain must be resolved before pre-match can forward a packet.
		// The resolver uses the stable proxy, never this unverified selector.
		out = append(out, RouteRule{Type: "logical", Mode: "and", Rules: parts, Action: "resolve", Server: "dns-remote"},
			RouteRule{Type: "logical", Mode: "and", Rules: parts, Outbound: core.MasqueSelector})
	}
	for _, r := range original {
		if r.Outbound == core.ProxySelectorTag && r.Action == "" && len(r.Inbound) == 0 {
			match := r
			match.Outbound = ""
			restrict(match)
		}
		out = append(out, r)
	}
	restrict()
	return out
}
