package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

func masqueFixture(t *testing.T) (Server, config.MasqueCredentials, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	s := Server{IP: "192.0.2.10", IPv6: "2001:db8::10", DeployID: strings.Repeat("a", 32), InstanceID: "instance", Verification: &nodeVerification{Status: "ready"}}
	dir := filepath.Join(utils.MoleDir(), "deployments", s.DeployID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(deploymentRecord{ID: s.DeployID, InstanceID: s.InstanceID, Stage: "ready"})
	if err := os.WriteFile(filepath.Join(dir, "receipt.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "node")
	if out, err := exec.Command("python3", "-IB", "../deploy/masque.py", "prepare", source, s.IP, s.IPv6).CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %s %v", out, err)
	}
	var c config.MasqueCredentials
	b, err := os.ReadFile(filepath.Join(source, "client.json"))
	if err != nil || json.Unmarshal(b, &c) != nil {
		t.Fatal("enrollment format")
	}
	return s, c, source
}

// Why: a new VPS may reuse the previous address. A local feature flag
// alone cannot authorize using the old deployment's credential.
func TestMasqueEnrollment(t *testing.T) {
	s, c, _ := masqueFixture(t)
	p, err := newMasqueProfile(s, c)
	if err != nil {
		t.Fatal(err)
	}
	if p.enabled() {
		t.Fatal("enabled ahead of qualification")
	}
	if err := p.save(); err != nil {
		t.Fatal(err)
	}
	if err := p.save(); err == nil {
		t.Fatal("replaced existing credential")
	}
	if err := p.enable(); err != nil {
		t.Fatal(err)
	}
	read, err := readMasqueProfile(s)
	if err != nil || !read.enabled() || read.Credentials != c {
		t.Fatal("cannot load registration", err)
	}
	for _, mutate := range []func(*Server){
		func(s *Server) { s.InstanceID = "another" },
		func(s *Server) { s.IPv6 = "2001:db8::12" },
		func(s *Server) { s.IP = "192.0.2.11" },
		func(s *Server) { s.Verification = nil },
		func(s *Server) { s.DeployID = "../untrusted" },
	} {
		next := s
		mutate(&next)
		if _, err := readMasqueProfile(next); err == nil {
			t.Error("reused identity")
		}
	}
	if err := read.disable(); err != nil || p.enabled() {
		t.Fatal("disable failed")
	}
	if err := os.Chmod(p.path(), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readMasqueProfile(s); err == nil {
		t.Fatal("world-readable secret accepted")
	}
}

// Why: reject a missing pin, stray key, wrong address or short token before
// sending a password. Error messages must not include either secret.
func TestMasqueCredentials(t *testing.T) {
	s, c, _ := masqueFixture(t)
	for _, mutate := range []func(*config.MasqueCredentials){
		func(c *config.MasqueCredentials) { c.Certificate += "PRIVATE KEY" },
		func(c *config.MasqueCredentials) { c.Certificate = "missing" },
		func(c *config.MasqueCredentials) { c.Server = "192.0.2.9" },
		func(c *config.MasqueCredentials) { c.Password = "short" },
	} {
		next := c
		mutate(&next)
		_, err := newMasqueProfile(s, next)
		if err == nil || strings.Contains(err.Error(), c.Password) || strings.Contains(err.Error(), c.Certificate) {
			t.Fatal("invalid input or secret in diagnostic")
		}
	}
}

// Why: a good measured profile on the stable engine is not evidence for
// a different executable, even with the same addresses and network.
func TestMasqueStartupKey(t *testing.T) {
	s, c, _ := masqueFixture(t)
	p, err := newMasqueProfile(s, c)
	if err != nil {
		t.Fatal(err)
	}
	paths := startupPaths{hy2: nodeEndpoint{uri: "hy2"}, reality: nodeEndpoint{uri: "reality"}}
	a := paths.launchKey("i", "n", 120)
	paths.masque = p
	if b := paths.launchKey("i", "n", 120); a == "" || a == b {
		t.Fatal("engine shared launch key")
	}
	var plan *core.MasquePlan = paths.masque.plan()
	if plan.IPv4.String() != s.IP || plan.IPv6.String() != s.IPv6 {
		t.Fatal("wrong gate")
	}
}

// Why: sing-box check cannot prove that the cross-family override, QUIC
// datagram ceiling and userspace IP stack actually preserve the packet.
// The test server rejects all TCP, and has no path except a local UDP echo.
func TestMasqueLocalConnectIP(t *testing.T) {
	bin, err := core.QualifiedMasqueEngine()
	if os.IsNotExist(err) {
		t.Skip("optional engine unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	s, c, source := masqueFixture(t)
	p, err := newMasqueProfile(s, c)
	if err != nil {
		t.Fatal(err)
	}
	echo, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		packet := make([]byte, 1500)
		for {
			n, from, err := echo.ReadFromUDP(packet)
			if err != nil {
				return
			}
			if (n == 1252 || n == 1232) && strings.HasPrefix(string(packet[:n]), "mole-ip-1") {
				_, _ = echo.WriteToUDP(packet[:n], from)
			}
		}
	}()
	sock, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	ep := c.Endpoint()
	ep.Server = "127.0.0.1"
	ep.ServerPort = sock.LocalAddr().(*net.UDPAddr).Port
	raw, err := os.ReadFile(filepath.Join(source, "server.json"))
	var srv map[string]any
	if err != nil || json.Unmarshal(raw, &srv) != nil {
		t.Fatal("server fixture")
	}
	listen := srv["endpoints"].([]any)[0].(map[string]any)
	listen["listen"], listen["listen_port"] = ep.Server, ep.ServerPort
	route := srv["route"].(map[string]any)
	probe := route["rules"].([]any)[0].(map[string]any)
	probe["override_port"] = echo.LocalAddr().(*net.UDPAddr).Port
	route["rules"] = []any{probe, map[string]string{"action": "reject"}}
	srv["log"] = map[string]string{"level": "info"}
	data, err := json.Marshal(srv)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	proc := &protocolProbe{cancel: cancel, dir: t.TempDir(), done: make(chan error, 1)}
	defer proc.Close()
	if err = proc.start(ctx, bin, data, []io.Closer{sock}); err != nil {
		t.Fatal(err)
	}
	proof, err := p.probe(ctx, bin, "", ep)
	if err != nil || proof.UDP4 == 0 || proof.UDP6 == 0 || proof.IPv4 != 0 || proof.IPv6 != 0 || proof.Ready() {
		t.Fatalf("isolated relay failed: %+v %v", proof, err)
	}
	fake := checkMasqueRouting(t, bin, c, ep, "")
	checkMasqueRouting(t, bin, c, ep, fake)
}

// Exercise the real selector and resolver, with synthetic listeners standing
// in for the TUN. An unselected route always terminates locally at block.
func checkMasqueRouting(t *testing.T, bin string, c config.MasqueCredentials, ep config.MasqueEndpointOptions, fake string) string {
	t.Helper()
	api, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	dns, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	incoming, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer incoming.Close()
	cfg := config.SingboxConfig{
		Log:          config.LogConfig{Level: "info"},
		Inbounds:     []config.InboundConfig{{Type: "tun", Tag: "tun-in"}},
		Outbounds:    []config.OutboundConfig{{Type: "block", Tag: "blocked"}, {Type: "selector", Tag: "proxy", Default: "blocked", Outbounds: []string{"blocked"}}},
		Experimental: &config.ExperimentalConfig{ClashAPI: &config.ClashAPIConfig{ExternalController: api.Addr().String()}, CacheFile: &config.CacheFileConfig{Enabled: true, StoreFakeIP: true}},
		DNS:          config.DNSConfig{Final: "dns-remote", Rules: []config.DNSRule{{DomainSuffix: []string{"direct.invalid"}, Server: "dns-direct"}, {QueryType: []string{"A", "AAAA"}, Server: "dns-fake"}}},
		Route: config.RouteConfig{Final: "proxy", Rules: []config.RouteRule{
			{Inbound: []string{"dns-in"}, Action: "hijack-dns"},
			{Action: "sniff"}, {Protocol: "quic", Action: "reject"},
			{DomainSuffix: []string{"relay.invalid"}, Outbound: "proxy"},
			{IPCIDR: []string{"0.0.0.0/0"}, Outbound: "proxy"},
		}},
	}
	if err = cfg.EnableMasque(c); err != nil {
		t.Fatal(err)
	}
	cfg.Endpoints[0] = ep
	target := "2001:db8::7"
	size := 1232
	if fake != "" {
		target = fake
		size = 1252
	}
	cfg.Inbounds = []config.InboundConfig{
		{Type: "direct", Tag: "dns-in", Network: "udp", Listen: "127.0.0.1", ListenPort: dns.LocalAddr().(*net.UDPAddr).Port},
		{Type: "direct", Tag: "tun-in", Network: "udp", Listen: "127.0.0.1", ListenPort: incoming.LocalAddr().(*net.UDPAddr).Port, OverrideAddress: target, OverridePort: 18443},
	}
	// Remove the four dedicated probe routes, retaining the reverse-direction reject.
	cfg.Route.Rules = append(cfg.Route.Rules[:1], cfg.Route.Rules[5:]...)
	data, err := json.Marshal(cfg)
	var body map[string]any
	if err != nil || json.Unmarshal(data, &body) != nil {
		t.Fatal("bad config")
	}
	body["dns"].(map[string]any)["servers"] = []any{
		map[string]any{"type": "fakeip", "tag": "dns-fake", "inet4_range": "198.18.0.0/15"},
		map[string]any{"type": "hosts", "tag": "dns-remote", "predefined": map[string]any{"relay.invalid": []string{"192.0.2.7", "2001:db8::7"}}},
		map[string]any{"type": "hosts", "tag": "dns-direct", "predefined": map[string]any{"direct.invalid": []string{"192.0.2.8", "2001:db8::8"}}},
	}
	data, err = json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	proc := &protocolProbe{cancel: cancel, dir: t.TempDir(), done: make(chan error, 1)}
	defer proc.Close()
	if err = proc.start(ctx, bin, data, []io.Closer{api, dns, incoming}); err != nil {
		t.Fatal(err)
	}
	clash := core.NewClashClient(api.Addr().String())
	assertSelection := func(want string) {
		got, e := clash.Selection(core.MasqueSelector)
		if e != nil || got != want {
			t.Fatal("selector readback", got, e)
		}
	}
	assertSelection(core.ProxySelectorTag)
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp4", dns.LocalAddr().String())
	}}
	v4, err := resolver.LookupNetIP(ctx, "ip4", "relay.invalid.")
	if err != nil || len(v4) != 1 || !netip.MustParsePrefix("198.18.0.0/15").Contains(v4[0]) || fake != "" && v4[0].String() != fake {
		t.Fatalf("fake A or persistence: %v %v", v4, err)
	}
	v6, err := resolver.LookupNetIP(ctx, "ip6", "relay.invalid.")
	if err != nil || len(v6) != 1 || v6[0].String() != "2001:db8::7" {
		t.Fatalf("relay AAAA: %v %v", v6, err)
	}
	direct, err := resolver.LookupNetIP(ctx, "ip4", "direct.invalid.")
	if err != nil || len(direct) != 1 || direct[0].String() != "192.0.2.8" {
		t.Fatal("direct A", direct, err)
	}
	var dnsErr *net.DNSError
	if d, err := resolver.LookupNetIP(ctx, "ip6", "direct.invalid."); len(d) != 0 || !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
		t.Fatal("unexpected direct AAAA", d, err)
	}
	if err = clash.SelectProxy(core.MasqueSelector, core.MasqueEndpoint); err != nil {
		t.Fatal(err)
	}
	assertSelection(core.MasqueEndpoint)
	conn, err := net.DialTimeout("udp4", incoming.LocalAddr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	packet := make([]byte, size)
	copy(packet, "mole-ip-1")
	if _, err = conn.Write(packet); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1500)
	if n, err := conn.Read(buf); err != nil || !bytes.Equal(packet, buf[:n]) {
		t.Fatalf("UDP route %s %d %v", target, n, err)
	}
	if err = clash.FollowPrimary(); err != nil {
		t.Fatal(err)
	}
	assertSelection(core.ProxySelectorTag)
	if err = proc.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	err = <-proc.done
	proc.cmd = nil
	if err != nil {
		t.Fatal(err)
	}
	return v4[0].String()
}

// Why: the registered engine is only for an adaptive start on its node.
// With a pin, even the stable preflight
// contract and database name must be restored.
func TestMasqueStartupAndPin(t *testing.T) {
	bin, err := core.QualifiedMasqueEngine()
	if os.IsNotExist(err) {
		t.Skip("optional engine unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	geo, err := os.ReadFile(filepath.Join(utils.MoleDir(), "geoip-cn.srs"))
	if os.IsNotExist(err) {
		t.Skip("geo rules unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	s, c, _ := masqueFixture(t)
	if err = os.MkdirAll(filepath.Dir(core.MasqueEnginePath()), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Link(bin, core.MasqueEnginePath()); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(utils.MoleDir(), "geoip-cn.srs"), geo, 0600); err != nil {
		t.Fatal(err)
	}
	srv := testDualNode()
	srv.IP, srv.IPv6, srv.DeployID, srv.InstanceID, srv.Verification = s.IP, s.IPv6, s.DeployID, s.InstanceID, s.Verification
	srv.DownMbps, srv.PeakDownMbps = 150, 600
	identity, err := newServerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	srv.TLSCertPEM, srv.SNI = identity.CertPEM, identity.SNI
	profile, err := newMasqueProfile(srv, c)
	if err != nil {
		t.Fatal(err)
	}
	if err = profile.save(); err != nil {
		t.Fatal(err)
	}
	if err = profile.enable(); err != nil {
		t.Fatal(err)
	}
	if err = utils.WriteCeilingSetting(utils.CeilingSetting{Down: 200, Tune: true}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{utils.LegAdaptive, utils.LegReality, utils.LegHy2} {
		if err = utils.WriteLeg(mode); err != nil {
			t.Fatal(err)
		}
		paths := startupPaths{hy2: nodeEndpoint{uri: srv.URI()}, reality: nodeEndpoint{uri: srv.StandbyURI()}}
		paths.loadMasque(srv)
		hybrid := mode == utils.LegAdaptive
		if (paths.masque != nil) != hybrid {
			t.Fatalf("mode %s chose wrong engine", mode)
		}
		if hybrid {
			paths.launch = &core.Launch{Limit: 200, Down: 200, HY2: true}
		}
		called := false
		check := func(string) error { called = true; return nil }
		path := utils.SingboxConfigPath()
		if err = saveStartupConfig(paths, path, check, srv.IP, srv.IPv6); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		var cfg config.SingboxConfig
		if err != nil || json.Unmarshal(raw, &cfg) != nil {
			t.Fatal("staged config")
		}
		if called == hybrid || (len(cfg.Endpoints) == 1) != hybrid || (cfg.Experimental.CacheFile.Path == core.MasqueCachePath()) != hybrid {
			t.Fatal("crossed startup engine or cache", mode)
		}
		if hybrid {
			if _, e := exec.LookPath("sing-box"); e != nil {
				t.Log("standard recovery engine unavailable")
				continue
			}
			paths.launch.Proof.Key = "trial-only"
			recovered, replan, err := paths.masquePlan(srv, path, "").Recovery()
			if err != nil || recovered == nil || replan == nil || recovered.Proof.Key != "" || recovered.Split || recovered.Down != srv.Schedule().SafeStart(200) {
				t.Fatal("unsafe standard recovery", err)
			}
			raw, e := os.ReadFile(path)
			var stable config.SingboxConfig
			if e != nil || json.Unmarshal(raw, &stable) != nil || len(stable.Endpoints) != 0 || stable.Experimental.CacheFile.Path == core.MasqueCachePath() {
				t.Fatal("hybrid config remained after recovery")
			}
		}

	}
}
