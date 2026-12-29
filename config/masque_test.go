package config

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

// Why: the gate must exercise its own endpoint even while regular traffic
// still uses the existing two legs. No generic SOCKS listener is permitted.
func TestMasqueIsIndependentAndFailClosed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := BuildWithStandby(testHy2URI, testRealityURI)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(cfg)
	if err := cfg.EnableMasque(MasqueCredentials{}); err == nil {
		t.Fatal("missing TLS identity accepted")
	}
	if got, _ := json.Marshal(cfg); string(got) != string(before) {
		t.Fatal("partial change on invalid input")
	}
	n := len(cfg.Outbounds)
	if err := cfg.EnableMasque(MasqueCredentials{Server: "192.0.2.20", Password: "disposable-test-secret", Certificate: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Endpoints) != 1 || cfg.Endpoints[0].Type != "masque-client" || cfg.Endpoints[0].Version != 3 || !cfg.Endpoints[0].DisableVersionFallback || cfg.Endpoints[0].TLS.Insecure || len(cfg.Endpoints[0].TLS.Certificate) == 0 {
		t.Fatal("missing authenticated H3 endpoint")
	}
	if cfg.Experimental.CacheFile.Path != core.MasqueCachePath() {
		t.Fatal("legacy cache touched")
	}
	if cfg.Inbounds[0].Stack != "" || len(cfg.Inbounds[0].Address) != 2 {
		t.Fatal("dual stack TUN missing")
	}
	if len(cfg.Outbounds) != n+1 {
		t.Fatal("existing transport ladder rebuilt")
	}
	sel := cfg.Outbounds[n]
	if sel.Tag != core.MasqueSelector || sel.Default != "proxy" || !slices.Equal(sel.Outbounds, []string{"proxy", core.MasqueEndpoint}) {
		t.Fatal("selector starts unverified")
	}
	for _, o := range cfg.Outbounds[:n] {
		if slices.Contains(o.Outbounds, core.MasqueEndpoint) {
			t.Fatal("endpoint changed a legacy selector")
		}
	}
	for _, g := range core.MasqueTargets() {
		in := slices.IndexFunc(cfg.Inbounds, func(i InboundConfig) bool { return i.Tag == g.Tag })
		if in < 0 {
			t.Fatal("missing", g.Tag)
		}
		i := cfg.Inbounds[in]
		if i.Type != "direct" || i.Listen != "127.0.0.1" || i.ListenPort != g.Port || i.OverrideAddress != g.Host || i.OverridePort != g.TargetPort || i.Network != g.Network {
			t.Fatal("unbounded listener", g.Tag)
		}
		if !slices.ContainsFunc(cfg.Route.Rules, func(r RouteRule) bool {
			return slices.Equal(r.Inbound, []string{g.Tag}) && r.Outbound == core.MasqueEndpoint
		}) {
			t.Fatal("gate can follow primary")
		}
	}
	if err := cfg.EnableMasque(MasqueCredentials{Server: "192.0.2.20", Password: "disposable-test-secret", Certificate: "fixture"}); err == nil {
		t.Fatal("duplicate")
	}
}

// Why: a blanket UDP rule would bypass hot deny/direct decisions, capture
// the keeper, and fail FakeIP pre-match. Refine each proxy result in situ.
func TestMasqueRouteOrder(t *testing.T) {
	rules := []RouteRule{{Action: "sniff"}, {Protocol: "dns", Action: "hijack-dns"}, {Protocol: "quic", Action: "reject"}, {RuleSet: []string{"deny"}, Outbound: "block"}, {RuleSet: []string{"direct"}, Outbound: "direct"}, {Inbound: []string{"health"}, Outbound: "proxy"}, {RuleSet: []string{"overseas"}, Outbound: "proxy"}, {RuleSet: []string{"after"}, Outbound: "direct"}}
	got := masqueRules(rules)
	if !reflect.DeepEqual(got[:6], rules[:6]) {
		t.Fatal("priority changed")
	}
	if got[6].Action != "resolve" || got[6].Server != "dns-remote" || got[7].Outbound != core.MasqueSelector || !reflect.DeepEqual(got[8:10], rules[6:]) {
		t.Fatalf("refinement: %+v", got[6:])
	}
	if got[6].Rules[0].Outbound != "" || !slices.Equal(got[6].Rules[0].RuleSet, []string{"overseas"}) {
		t.Fatal("lost original match")
	}
	if got[len(got)-1].Outbound != core.MasqueSelector {
		t.Fatal("final UDP decision missing")
	}
}

// Why: incompatible DNS rule actions, MTU or endpoint option names must
// fail before taking over DNS. This runs check only, never the real TUN.
func TestMasqueProductionConfigChecks(t *testing.T) {
	engine, err := core.QualifiedMasqueEngine()
	if os.IsNotExist(err) {
		t.Skip("optional MASQUE engine unavailable")
	} else if err != nil {
		t.Fatal(err)
	}
	geo, err := os.ReadFile(filepath.Join(utils.MoleDir(), "geoip-cn.srs"))
	if os.IsNotExist(err) {
		t.Skip("geo rules unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	if err = os.WriteFile(filepath.Join(utils.MoleDir(), "geoip-cn.srs"), geo, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(core.MasqueEnginePath()), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Link(engine, core.MasqueEnginePath()); err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewTLSServer(nil)
	defer origin.Close()
	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw}))
	c, err := BuildWithStandby("hysteria2://fixture@192.0.2.20:443?sni=masque.invalid&downmbps=200&pinnedcert="+base64.RawURLEncoding.EncodeToString([]byte(cert)), testRealityURI)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.SetInitialRoute(utils.LegAdaptive, 200, "web-test", &core.Launch{Down: 200, Limit: 200, HY2: true}); err != nil {
		t.Fatal(err)
	}
	if err = c.EnableMasque(MasqueCredentials{Server: "192.0.2.20", Password: "temporary", Certificate: cert}); err != nil {
		t.Fatal(err)
	}
	if err = Validate(c); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fixture.json")
	if err = SaveChecked(c, path, core.PreflightMasque); err != nil {
		t.Fatal(err)
	}
}

// Why: serving AAAA must not add a TCP round trip to HTTPS. The same
// node's stream transport can reach both address families.
func TestMasqueWebUsesStreamTransport(t *testing.T) {
	for _, x := range []struct {
		version int
		network string
		port    int
		relay   bool
	}{
		{6, "tcp", 443, false}, {6, "tcp", 80, false}, {6, "tcp", 5222, true},
		{4, "tcp", 5222, false}, {4, "udp", 5222, true}, {6, "udp", 443, true},
	} {
		var match func(RouteRule) bool
		match = func(r RouteRule) bool {
			var yes bool
			switch r.Mode {
			case "or":
				yes = slices.ContainsFunc(r.Rules, match)
			case "and":
				yes = !slices.ContainsFunc(r.Rules, func(child RouteRule) bool { return !match(child) })
			default:
				yes = (r.Network == "" || r.Network == x.network) && (r.IPVersion == 0 || r.IPVersion == x.version) && (len(r.Port) == 0 || slices.Contains(r.Port, x.port))
			}
			return yes != r.Invert
		}
		rules := masqueRules(nil)
		if got := match(rules[len(rules)-1]); got != x.relay {
			t.Error(x, "got", got)
		}
	}
}

// Why: accepting an application's HTTPDNS connection and then hitting the
// physical IPv6 guard makes a failed connect look like an upload failure.
// Only the implicit domestic direct path can be refused before TCP sniff.
func TestMasqueDirectIPv6Fallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := BuildWithStandby(testHy2URI, testRealityURI, "2001:db8:1::1")
	if err != nil {
		t.Fatal(err)
	}
	proxy := RouteRule{IPCIDR: []string{"2001:db8:2::/64"}, Outbound: "proxy"}
	deny := RouteRule{Network: "tcp", Port: []int{8080}, Outbound: "block"}
	cfg.Route.Rules = append([]RouteRule{proxy, deny}, cfg.Route.Rules...)
	before := slices.Clone(cfg.Route.Rules)
	if err = cfg.EnableMasque(MasqueCredentials{Server: "192.0.2.20", Password: "synthetic", Certificate: "fixture"}); err != nil {
		t.Fatal(err)
	}
	idx := slices.IndexFunc(cfg.Route.Rules, func(r RouteRule) bool { return r.Action == "sniff" })
	if idx < 1 {
		t.Fatal("sniff missing")
	}
	var guard RouteRule
	for _, r := range cfg.Route.Rules[:idx] {
		if r.Action == "reject" && r.Type == "logical" {
			guard = r
			break
		}
	}
	if guard.Mode != "and" || guard.Outbound != "" || len(guard.Rules) < 3 {
		t.Fatal("missing refusal of unresolvable direct IPv6 before sniff")
	}
	data, _ := json.Marshal(guard)
	var wire struct {
		NoDrop bool `json:"no_drop"`
		Rules  []struct {
			DomainRegex []string `json:"domain_regex"`
		}
	}
	if err := json.Unmarshal(data, &wire); err != nil || !wire.NoDrop {
		t.Fatal("a retry burst could become silent drops")
	}
	if !slices.Equal(wire.Rules[1].DomainRegex, []string{".+"}) || !guard.Rules[1].Invert {
		t.Fatal("reverse DNS names must retain policy")
	}
	if !reflect.DeepEqual(guard.Rules[0], RouteRule{Inbound: []string{"tun-in"}, Network: "tcp", IPVersion: 6, RuleSet: []string{"geoip-cn"}, Port: []int{80, 443, 8080}}) {
		t.Fatal("wrong scope", guard.Rules[0])
	}
	for _, rule := range []RouteRule{proxy, deny} {
		rule.Outbound = ""
		rule.Invert = true
		if !slices.ContainsFunc(guard.Rules, func(r RouteRule) bool { return reflect.DeepEqual(r, rule) }) {
			t.Fatal("earlier policy must win", rule)
		}
	}
	if !slices.ContainsFunc(guard.Rules, func(r RouteRule) bool { return r.Invert && slices.Contains(r.IPCIDR, "2001:db8:1::1/128") }) {
		t.Fatal("VPS address lost")
	}
	rest := masqueRules(before)
	if !reflect.DeepEqual(cfg.Route.Rules[len(cfg.Route.Rules)-len(rest):], rest) {
		t.Fatal("existing decisions changed")
	}
}

// Why: family and regex predicates must not be lost on a domain reload.
func TestScopedRulesStayInline(t *testing.T) {
	var rules []RouteRule
	if err := json.Unmarshal([]byte(`[{"domain_regex":["example"],"domain_suffix":["example.test"],"outbound":"direct"},{"ip_version":6,"domain_suffix":["example.test"],"outbound":"proxy"}]`), &rules); err != nil {
		t.Fatal(err)
	}
	if _, order, inline := SplitHotRules(rules); len(order) != 0 || len(inline) != 2 {
		t.Fatal("lost regex or family restriction")
	}
}

// Why: a HY2 outage must not stop ordinary web, remote DNS, or UDP from
// following the same verified path. Preserve direct and blocked decisions.
func TestMasquePrimaryRoute(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cred := MasqueCredentials{Server: "198.51.100.10", Password: "disposable", Certificate: "fixture"}
	cfg, err := Build(testRealityURI)
	if err != nil {
		t.Fatal(err)
	}
	old := slices.Clone(cfg.Route.Rules)
	if err = cfg.EnableMasquePrimary(cred); err != nil {
		t.Fatal(err)
	}
	if cfg.Route.Final != "proxy" || len(cfg.Endpoints) != 1 || len(cfg.Outbounds) != 4 || len(cfg.Inbounds[0].Address) != 2 {
		t.Fatal("missing primary or unexpected extra transport")
	}
	var main, backup bool
	for _, o := range cfg.Outbounds {
		switch o.Tag {
		case "proxy":
			main = o.Type == "selector" && o.Default == core.RealityLegTag && slices.Equal(o.Outbounds, []string{core.RealityLegTag, core.MasqueEndpoint})
		case core.RealityLegTag:
			backup = o.Type == "vless" && o.TLS != nil && o.TLS.Reality != nil
		case "block", "direct":
		default:
			t.Fatal("unexpected outbound", o.Tag)
		}
	}
	if !main || !backup {
		t.Fatal("unverified selector or no fallback")
	}
	if !slices.ContainsFunc(cfg.DNS.Servers, func(d DNSServer) bool { return d.Tag == "dns-remote" && d.Detour == "proxy" && d.Type == "tls" }) {
		t.Fatal("resolver not on main selector")
	}
	var kept []RouteRule
	for _, r := range cfg.Route.Rules {
		if r.Outbound == core.MasqueSelector {
			t.Fatal("hybrid selector retained")
		}
		if r.Action == "resolve" {
			if r.Server != "dns-remote" {
				t.Fatal("local resolution for proxied name")
			}
			continue
		}
		if len(kept) > 0 || r.Action == "sniff" {
			kept = append(kept, r)
		}
	}
	if !reflect.DeepEqual(kept, old) {
		t.Fatal("changed routing precedence")
	}
	if !slices.ContainsFunc(cfg.Route.Rules, func(r RouteRule) bool { return r.Action == "reject" && r.NoDrop }) {
		t.Fatal("lost domestic v6 pre-sniff reset")
	}
	hybrid, err := BuildWithStandby(testHy2URI, testRealityURI)
	if err != nil {
		t.Fatal(err)
	}
	if hybrid.EnableMasquePrimary(cred) == nil {
		t.Fatal("accepted HY2 graph")
	}
}
