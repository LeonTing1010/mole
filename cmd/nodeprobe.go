package cmd

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

// A separate, unprivileged engine pins each local forwarder to the NEW node.
// Using the active daemon here could accidentally verify the previous server.
type protocolProbe struct {
	server Server
	paths  map[string][]verificationPath
	cmd    *exec.Cmd
	cancel context.CancelFunc
	done   chan error
	dir    string
	log    *os.File
}

type verificationPath struct {
	nodeEndpoint
	port, tuningPort int
	egress           []core.LegEgressTarget
}

// The qualified engine logs this after its listeners have started.
type verificationStartup struct {
	ready chan struct{}
	tail  []byte
}

func (s *verificationStartup) Write(p []byte) (int, error) {
	const marker = "sing-box started ("
	select {
	case <-s.ready:
		return len(p), nil
	default:
	}
	s.tail = append(s.tail, p...)
	if bytes.Contains(s.tail, []byte(marker)) {
		close(s.ready)
		s.tail = nil
	} else if len(s.tail) >= len(marker) {
		s.tail = s.tail[:copy(s.tail, s.tail[len(s.tail)-len(marker)+1:])]
	}
	return len(p), nil
}

type probeTarget struct {
	group          string
	endpoint       nodeEndpoint
	out            config.OutboundConfig
	keeper, egress bool
}

func newProtocolProbe(parent context.Context, srv Server) (*protocolProbe, error) {
	bin, err := exec.LookPath("sing-box")
	if err != nil {
		return nil, fmt.Errorf("protocol verification requires sing-box: %w", err)
	}
	var targets []probeTarget
	h, r := wantsLegs(srv)
	for _, leg := range []string{"hy2", "reality"} {
		if (leg == "hy2" && !h) || (leg == "reality" && !r) {
			continue
		}
		endpoints, err := srv.endpoints(leg)
		if err != nil {
			return nil, err
		}
		for i, endpoint := range endpoints {
			out, err := config.ParseOutbound(endpoint.uri)
			if err != nil {
				return nil, fmt.Errorf("invalid %s identity", leg)
			}
			tag := fmt.Sprintf("%s-%d", leg, i)
			out.Tag = "verify-" + tag
			targets = append(targets, probeTarget{group: leg, endpoint: endpoint, out: *out, keeper: leg == "reality"})
		}
	}
	return newProbeEngine(parent, srv, bin, targets)
}

func newProbeEngine(parent context.Context, srv Server, bin string, targets []probeTarget) (*protocolProbe, error) {
	// The helper binds its own ports after we release the reservations.
	// Retry a collision in that hand-off with a fresh set of ports.
	var err error
	for range 3 {
		var probe *protocolProbe
		probe, err = startProtocolProbe(parent, srv, bin, targets)
		if !errors.Is(err, syscall.EADDRINUSE) || parent.Err() != nil {
			return probe, err
		}
	}
	return nil, err
}

func startProtocolProbe(parent context.Context, srv Server, bin string, targets []probeTarget) (*protocolProbe, error) {
	ifi, err := utils.DefaultPhysicalInterface()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "mole-verify-")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	p := &protocolProbe{server: srv, paths: map[string][]verificationPath{}, cancel: cancel, done: make(chan error, 1), dir: dir}
	ok := false
	defer func() {
		if !ok {
			p.Close()
		}
	}()
	var inbounds, outbounds, rules []any
	var listeners []io.Closer
	defer func() {
		for _, l := range listeners {
			l.Close()
		}
	}()
	forward := func(tag, outbound, target string, targetPort int) (int, error) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		listeners = append(listeners, l)
		port := l.Addr().(*net.TCPAddr).Port
		inbounds = append(inbounds, map[string]any{"type": "direct", "tag": tag, "listen": "127.0.0.1", "listen_port": port, "override_address": target, "override_port": targetPort})
		rules = append(rules, map[string]any{"inbound": []string{tag}, "action": "route", "outbound": outbound})
		return port, nil
	}
	for i, t := range targets {
		tag := fmt.Sprintf("trial-%d", i)
		outbounds = append(outbounds, t.out)
		path := verificationPath{nodeEndpoint: t.endpoint}
		if t.egress {
			path.egress = core.LegEgressTargets()
			for j := range path.egress {
				target := &path.egress[j]
				port, err := forward(fmt.Sprintf("%s-exit-%d", tag, j), t.out.Tag, target.Host, 443)
				if err != nil {
					return nil, err
				}
				target.Hy2Port, target.RealityPort = port, port
			}
		} else if t.group == "hy2" || t.group == "reality" {
			path.port, err = forward(tag, t.out.Tag, "cloudflare.com", 443)
			if err != nil {
				return nil, err
			}
		}
		if t.keeper {
			path.tuningPort, err = forward("tuning-"+tag, t.out.Tag, "127.0.0.1", core.BrutalKeeperPort)
			if err != nil {
				return nil, err
			}
		}
		p.paths[t.group] = append(p.paths[t.group], path)
	}
	data, err := json.Marshal(map[string]any{"log": map[string]any{"level": "info"}, "inbounds": inbounds, "outbounds": outbounds, "route": map[string]any{"rules": rules, "default_interface": ifi.Name}})
	if err != nil {
		return nil, err
	}
	if err = p.start(ctx, bin, data, listeners); err != nil {
		return nil, err
	}
	ok = true
	return p, nil
}

func (p *protocolProbe) start(ctx context.Context, bin string, data []byte, listeners []io.Closer) error {
	dir := p.dir
	var err error
	path := filepath.Join(dir, "config.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	p.log, err = os.OpenFile(filepath.Join(dir, "engine.log"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	p.cmd = exec.CommandContext(ctx, bin, "run", "-c", path)
	startup := &verificationStartup{ready: make(chan struct{})}
	p.cmd.Stdout = io.MultiWriter(p.log, startup)
	p.cmd.Stderr = p.cmd.Stdout
	for _, l := range listeners {
		l.Close()
	}
	if err = p.cmd.Start(); err != nil {
		p.cmd = nil
		return err
	}
	go func(cmd *exec.Cmd) { p.done <- cmd.Wait() }(p.cmd)
	// The startup message confirms the local listeners are ready. Protocol
	// readiness still requires the authenticated request below.
	startTimer := time.NewTimer(5 * time.Second)
	defer startTimer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-p.done:
		p.cmd = nil
		log, readErr := os.Open(filepath.Join(dir, "engine.log"))
		if readErr != nil {
			return fmt.Errorf("verification engine exited before probing: %v", err)
		}
		defer log.Close()
		data, _ := io.ReadAll(io.LimitReader(log, 4096))
		detail := strings.TrimSpace(string(data))
		if strings.Contains(detail, syscall.EADDRINUSE.Error()) {
			return fmt.Errorf("verification listener: %w", syscall.EADDRINUSE)
		}
		return fmt.Errorf("verification engine exited before probing (%v): %s", err, detail)
	case <-startTimer.C:
		return fmt.Errorf("verification engine did not start within 5s")
	case <-startup.ready:
	}
	return nil
}

func (p *protocolProbe) Close() {
	p.cancel()
	if p.cmd != nil {
		<-p.done
		p.cmd = nil
	}
	if p.log != nil {
		p.log.Close()
	}
	os.RemoveAll(p.dir)
}

func (p *protocolProbe) Probe(parent context.Context, leg string) legReport {
	report := legReport{Verdict: utils.ProbeError, Detail: "no verification endpoint"}
	for _, path := range p.paths[leg] {
		report = p.probePath(parent, leg, path)
		if parent.Err() != nil {
			return legReport{Verdict: utils.ProbeError, Err: parent.Err()}
		}
		if report.ok() {
			break
		}
	}
	return report
}

func (p *protocolProbe) probePath(parent context.Context, leg string, path verificationPath) legReport {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	_, v, err := p.server.probeEndpoint(ctx, leg, path.addr, nodeProbeTimeout)
	if v != utils.ProbeAlive {
		return legReport{Verdict: v, Err: err, Detail: describeProbeError(err)}
	}
	start := time.Now()
	transport := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(path.port)))
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://cloudflare.com/cdn-cgi/trace", nil)
	resp, err := client.Do(req)
	if err != nil {
		return legReport{Verdict: utils.ProbeError, Err: fmt.Errorf("%s authenticated HTTPS request failed", leg), Detail: "authenticated HTTPS request failed"}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || resp.StatusCode != 200 || len(body) == 0 || len(body) > 65536 {
		return legReport{Verdict: utils.ProbeError, Err: fmt.Errorf("invalid HTTPS response (HTTP %d)", resp.StatusCode), Detail: "invalid HTTPS payload"}
	}
	return legReport{Verdict: utils.ProbeAlive, RTT: time.Since(start), Detail: "authenticated HTTPS payload received", tuningPort: path.tuningPort}
}

func describeProbeError(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (p *protocolProbe) Tuning(parent context.Context, port int) nodeTuningReport {
	if port == 0 {
		return nodeTuningReport{Status: "unobserved"}
	}
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/tuning", port), nil)
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nodeTuningReport{Status: "unobserved"}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(data) > 65536 || resp.StatusCode != 200 {
		return nodeTuningReport{Status: "unobserved"}
	}
	return decodeNodeTuning(data)
}
