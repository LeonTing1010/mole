package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

func testDualNode() Server {
	return Server{
		Name: "isolated", IP: "127.0.0.1", IPv6: "::1", Port: 24443, RealityPort: 24444,
		Password: "fixture", UUID: "00000000-0000-4000-8000-000000000000",
		RealityPubKey: "Wf_lciGfDbiQIzAbeUEiQfBnnDTxVPCP7tGPd1byPkY", RealityShortID: "aabbccdd",
		RealityMultiplex: true,
	}
}

func TestIPv6OnlyTCPReachable(t *testing.T) {
	srv := testDualNode()
	srv.Proto = protoReality
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	srv.RealityPort = uint16(l.Addr().(*net.TCPAddr).Port)
	paths, err := selectStartupPaths(context.Background(), srv, srv.probeEndpoint)
	if err != nil || paths.reality.addr != l.Addr().String() || paths.hy2.addr != "" {
		t.Fatalf("selected TCP path %v, expected %v: %v", paths.reality.addr, l.Addr(), err)
	}
	srv.IP = ""
	paths, err = selectStartupPaths(context.Background(), srv, srv.probeEndpoint)
	if err != nil || paths.reality.addr != l.Addr().String() {
		t.Fatalf("IPv6-only node: selected %v: %v", paths.reality.addr, err)
	}
}

func TestStartupAddressFamilyMatrix(t *testing.T) {
	for _, tc := range []struct {
		name, hy2, reality string
	}{{"dual-stack", "both", "both"}, {"v4-only", "4", "4"}, {"v6-only", "6", "6"}, {"udp6-tcp4", "6", "4"}, {"udp4-tcp6", "4", "6"}, {"udp-dark", "", "6"}, {"tcp-dark", "6", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testDualNode()
			host := func(family string) string {
				if family == "6" {
					return srv.IPv6
				}
				return srv.IP
			}
			probe := func(_ context.Context, leg, addr string, _ time.Duration) (time.Duration, utils.ProbeVerdict, error) {
				family, port := tc.hy2, srv.Port
				if leg == "reality" {
					family, port = tc.reality, srv.RealityPort
				}
				for _, f := range []string{"4", "6"} {
					if (family == f || family == "both") && addr == net.JoinHostPort(host(f), strconv.Itoa(int(port))) {
						return 10 * time.Millisecond, utils.ProbeAlive, nil
					}
				}
				return 0, utils.ProbeSilent, nil
			}
			paths, err := selectStartupPaths(context.Background(), srv, probe)
			if err != nil {
				t.Fatal(err)
			}
			if paths.hy2.addr != net.JoinHostPort(host(tc.hy2), "24443") || paths.reality.addr != net.JoinHostPort(host(tc.reality), "24444") {
				t.Fatalf("unexpected addresses: %v / %v", paths.hy2.addr, paths.reality.addr)
			}
		})
	}
}

func testStartupHome(t *testing.T) bool {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	bin, err := exec.LookPath("sing-box")
	rulePath := filepath.Join(utils.MoleDir(), "geoip-cn.srs")
	fixture := []byte(`{"version":3,"rules":[{"ip_cidr":["192.0.2.0/24"]}]}`)
	if err != nil {
		if err := os.WriteFile(rulePath, fixture, 0600); err != nil {
			t.Fatal(err)
		}
		return false
	}
	source := filepath.Join(utils.MoleDir(), "geoip.json")
	if err := os.WriteFile(source, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, "rule-set", "compile", "--output", rulePath, source).CombinedOutput(); err != nil {
		t.Fatalf("compile local fixture: %v: %s", err, out)
	}
	return true
}

func TestNativeAsymmetricTCPAndUDP(t *testing.T) {
	// Opposite families are deliberately silent at each protocol's port.
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var packet [2048]byte
		for {
			_, peer, err := udp.ReadFrom(packet[:])
			if err != nil {
				return
			}
			_, _ = udp.WriteTo([]byte("loopback UDP response"), peer)
		}
	}()
	defer func() { udp.Close(); <-done }()

	srv := testDualNode()
	srv.Port = uint16(udp.LocalAddr().(*net.UDPAddr).Port)
	srv.RealityPort = uint16(tcp.Addr().(*net.TCPAddr).Port)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	paths, err := selectStartupPaths(ctx, srv, srv.probeEndpoint)
	if err != nil || paths.hy2.addr != udp.LocalAddr().String() || paths.reality.addr != tcp.Addr().String() {
		t.Fatalf("asymmetric paths %s and %s: %v", paths.hy2.addr, paths.reality.addr, err)
	}
}

func TestAllNodeOutboundsMoveTogetherAndPreserveDistinctPorts(t *testing.T) {
	hasEngine := testStartupHome(t)
	srv := testDualNode()
	paths, err := selectStartupPaths(context.Background(), srv, func(_ context.Context, leg, addr string, _ time.Duration) (time.Duration, utils.ProbeVerdict, error) {
		host, _, _ := net.SplitHostPort(addr)
		if (leg == "hy2" && host == srv.IPv6) || (leg == "reality" && host == srv.IP) {
			return time.Millisecond, utils.ProbeAlive, nil
		}
		return 0, utils.ProbeSilent, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(utils.MoleDir(), "config.json")
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	check := core.PreflightEngine
	if !hasEngine {
		t.Log("sing-box unavailable for native check")
		check = func(string) error { return nil }
	}
	if err := saveStartupConfig(paths, path, check); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("published config mode %v", info.Mode())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.SingboxConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	n := map[string]int{}
	for _, out := range cfg.Outbounds {
		addr := net.JoinHostPort(out.Server, strconv.Itoa(out.ServerPort))
		switch out.Type {
		case "hysteria2":
			if addr != paths.hy2.addr {
				t.Fatalf("%s: %s != %s", out.Tag, addr, paths.hy2.addr)
			}
		case "vless":
			if addr != paths.reality.addr {
				t.Fatalf("%s: %s != %s", out.Tag, addr, paths.reality.addr)
			}
		}
		n[out.Type]++
	}
	if n["hysteria2"] < 2 || n["vless"] < 2 {
		t.Fatalf("ladder and REALITY helper coverage incomplete: %v", n)
	}
}

func TestFailedConfigDoesNotPublishNewPaths(t *testing.T) {
	testStartupHome(t)
	srv := testDualNode()
	path := filepath.Join(utils.MoleDir(), "config.json")
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := selectStartupPaths(context.Background(), srv, func(context.Context, string, string, time.Duration) (time.Duration, utils.ProbeVerdict, error) {
		return 0, utils.ProbeSilent, nil
	})
	if err == nil {
		t.Fatal("neither family answered")
	}
	failed := errors.New("engine rejected")
	err = saveStartupConfig(startupPaths{hy2: nodeEndpoint{uri: srv.URI()}}, path, func(staged string) error {
		info, err := os.Stat(staged)
		if err != nil {
			return err
		}
		if info.Mode().Perm() != 0600 {
			t.Errorf("staged config mode %v", info.Mode())
		}
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("preflight rejection lost: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "previous" {
		t.Fatalf("old config changed: %q, %v", data, err)
	}
	if paths, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".sing-box-*")); len(paths) != 0 {
		t.Fatalf("staging files leaked: %v", paths)
	}
}

func TestCancelledPathSelectionDiscardsLateSuccess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	go func() {
		<-started
		cancel()
		close(release)
	}()
	srv := testDualNode()
	paths, err := selectStartupPaths(ctx, srv, func(context.Context, string, string, time.Duration) (time.Duration, utils.ProbeVerdict, error) {
		once.Do(func() { close(started) })
		<-release
		return time.Millisecond, utils.ProbeAlive, nil
	})
	if !errors.Is(err, context.Canceled) || paths != (startupPaths{}) {
		t.Fatalf("obsolete result accepted: %v", err)
	}
}

func TestVerificationEnginePinsEveryDiagnosticEndpoint(t *testing.T) {
	if _, err := exec.LookPath("sing-box"); err != nil {
		t.Skip("sing-box unavailable")
	}
	if _, err := utils.DefaultPhysicalInterface(); err != nil {
		t.Skipf("no physical interface for verification helper: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := newProtocolProbe(ctx, testDualNode())
	if err != nil {
		t.Fatal(err)
	}
	dir, pid := p.dir, p.cmd.Process.Pid
	defer func() {
		p.Close()
		if _, err := os.Stat(dir); !os.IsNotExist(err) || utils.IsAlive(pid) {
			t.Errorf("verification helper survived cleanup: %v", err)
		}
	}()
	path := filepath.Join(dir, "config.json")
	if err := core.PreflightEngine(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.SingboxConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Outbounds) != 4 {
		t.Fatalf("verification has %d outbounds", len(cfg.Outbounds))
	}
	for _, leg := range []string{"hy2", "reality"} {
		for i, endpoint := range p.paths[leg] {
			prefix := "verify-" + leg + "-" + strconv.Itoa(i)
			found := false
			for _, out := range cfg.Outbounds {
				if out.Tag == prefix {
					found = net.JoinHostPort(out.Server, strconv.Itoa(out.ServerPort)) == endpoint.addr
				}
			}
			if !found {
				t.Fatalf("diagnostic %s not pinned to %s", prefix, endpoint.addr)
			}
		}
	}
}

func TestVerifierRetriesBindCollision(t *testing.T) {
	if _, err := utils.DefaultPhysicalInterface(); err != nil {
		t.Skipf("no physical interface for verification helper: %v", err)
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	marker := filepath.Join(dir, "attempts")
	t.Setenv("MOLE_COLLISION_MARKER", marker)
	const script = `#!/bin/sh
if [ ! -e "$MOLE_COLLISION_MARKER" ]; then
  echo collision > "$MOLE_COLLISION_MARKER"
  echo "FATAL listen tcp 127.0.0.1:12345: bind: address already in use" >&2
  exit 1
fi
echo success >> "$MOLE_COLLISION_MARKER"
echo "sing-box started (0.01s)"
exec /bin/sleep 10
`
	if err := os.WriteFile(filepath.Join(dir, "sing-box"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	p, err := newProtocolProbe(context.Background(), testDualNode())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	attempts, err := os.ReadFile(marker)
	if err != nil || string(attempts) != "collision\nsuccess\n" {
		t.Fatalf("attempts %q: %v", attempts, err)
	}
}

func TestPreferredPathCancelsAndJoinsSlowerCandidate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started, finished := make(chan struct{}), make(chan struct{})
	got, ok := firstReachable(ctx, []int{4, 6}, func(ctx context.Context, family int) bool {
		if family == 4 {
			<-started
			return true
		}
		close(started)
		<-ctx.Done()
		close(finished)
		return false
	})
	if !ok || got != 4 || ctx.Err() != nil {
		t.Fatal("preferred success waited for the other family's deadline")
	}
	select {
	case <-finished:
	default:
		t.Fatal("canceled probe survived selection")
	}
}

func TestStartupProbesBothProtocolsTogether(t *testing.T) {
	srv := testDualNode()
	srv.IPv6 = ""
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	hy2, reality := make(chan struct{}), make(chan struct{})
	_, err := selectStartupPaths(ctx, srv, func(ctx context.Context, leg, addr string, _ time.Duration) (time.Duration, utils.ProbeVerdict, error) {
		ready, other := hy2, reality
		if leg == "reality" {
			ready, other = reality, hy2
		}
		select {
		case <-ready:
			t.Error("retried after cancellation")
		default:
			close(ready)
		}
		select {
		case <-other:
		case <-ctx.Done():
		}
		return time.Millisecond, utils.ProbeAlive, nil
	})
	if err != nil {
		t.Fatalf("protocol probes did not overlap: %v", err)
	}
}

func BenchmarkStartupPaths(b *testing.B) {
	for _, silent := range []bool{false, true} {
		name := "both-answer"
		if silent {
			name = "silent-secondary"
		}
		b.Run(name, func(b *testing.B) {
			srv := testDualNode()
			probe := func(ctx context.Context, leg, addr string, timeout time.Duration) (time.Duration, utils.ProbeVerdict, error) {
				host, _, _ := net.SplitHostPort(addr)
				if silent && host == srv.IPv6 {
					select {
					case <-ctx.Done():
					case <-time.After(timeout):
					}
					return 0, utils.ProbeSilent, nil
				}
				time.Sleep(40 * time.Millisecond)
				return 40 * time.Millisecond, utils.ProbeAlive, nil
			}
			for b.Loop() {
				paths, err := selectStartupPaths(context.Background(), srv, probe)
				if err != nil || paths.hy2.addr != "127.0.0.1:24443" || paths.reality.addr != "127.0.0.1:24444" {
					b.Fatal("wrong path", err)
				}
			}
		})
	}
}
